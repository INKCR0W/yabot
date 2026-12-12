package sender

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/VictoriaMetrics/metrics"
	"github.com/go-telegram/bot"

	"github.com/INKCR0W/yabot/internal/platform/telegram"
)

func gateRuntimeDeps(t *testing.T) Deps {
	t.Helper()
	b, err := bot.New("123456:test-token", bot.WithSkipGetMe())
	if err != nil {
		t.Fatal(err)
	}
	return Deps{
		Bot: b, Workers: 1, CapInteractive: 1, CapBackground: 1,
		MessageRPS: 100, MessageBurst: 10, MessageWorkers: 1,
		ClassWeights: [4]int{8, 4, 2, 1}, ChatQueue: 32,
	}
}

// testEstimate returns the pause part of the wait WouldMiss compares with the deadline.
func testEstimate(s *Sender, class Class, chatID int64) time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	method := methodOther
	if class == Deadline {
		method = methodJoinRequest
	}
	return s.pauseWait(time.Now(), chatID, method)
}

func queuedDepth(s *Sender, class Class) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.others.queue.depth(class) + s.messages.queue.depth(class)
}

func gateRuntimeStart(t *testing.T, deps Deps) *Sender {
	t.Helper()
	s, err := New(deps)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	return s
}

func gateRuntimeStop(t *testing.T, s *Sender) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	if err := s.Stop(ctx); err != nil {
		t.Error(err)
	}
}

func gateRuntimeRequest(class Class, chatID int64, method string, deadline time.Time) (Request, <-chan Result) {
	done := make(chan Result, 2)
	return Request{
		Class: class, ChatID: chatID, Method: method, Deadline: deadline,
		Do: func(context.Context, *bot.Bot) error { return nil }, Done: func(r Result) { done <- r },
	}, done
}

func gateRuntimeEnqueue(t *testing.T, s *Sender, r Request) {
	t.Helper()
	if err := s.Enqueue(r); err != nil {
		t.Fatal(err)
	}
}

func gateRuntimeResult(t *testing.T, done <-chan Result) Result {
	t.Helper()
	select {
	case r := <-done:
		return r
	default:
		t.Fatal("request did not complete")
		return Result{}
	}
}

func gateRuntimePending(t *testing.T, done <-chan Result) {
	t.Helper()
	select {
	case r := <-done:
		t.Fatalf("request completed early: %+v", r)
	default:
	}
}

func gateRuntimeExpired(t *testing.T, done <-chan Result, attempts int) {
	t.Helper()
	if r := gateRuntimeResult(t, done); r.Dropped != Expired || r.Outcome.Class != telegram.Retry || r.Attempts != attempts || r.Ambiguous {
		t.Fatalf("result = %+v, want unambiguous expiry after %d attempts", r, attempts)
	}
}

func TestSenderGateRuntimeConfig(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*Deps)
		field  string
	}{
		{"bot", func(d *Deps) { d.Bot = nil }, "Bot"},
		{"workers", func(d *Deps) { d.Workers = 0 }, "Workers"},
		{"negative deadline reserve", func(d *Deps) { d.ReservedDeadline = -1 }, "reserved worker"},
		{"negative decision reserve", func(d *Deps) { d.ReservedDecision = -1 }, "reserved worker"},
		{"deadline reserve leaves no shared workers", func(d *Deps) { d.ReservedDeadline = 1 }, "reservations"},
		{"decision reserve leaves no shared workers", func(d *Deps) { d.ReservedDecision = 1 }, "reservations"},
		{"overflowing reserves", func(d *Deps) { d.ReservedDeadline, d.ReservedDecision = math.MaxInt, math.MaxInt }, "reservations"},
		{"interactive cap missing", func(d *Deps) { d.CapInteractive = 0 }, "CapInteractive"},
		{"background cap missing", func(d *Deps) { d.CapBackground = 0 }, "CapBackground"},
		{"interactive cap exceeds shared workers", func(d *Deps) { d.CapInteractive = 2 }, "CapInteractive"},
		{"background cap exceeds shared workers", func(d *Deps) { d.CapBackground = 2 }, "CapBackground"},
		{"zero message rate", func(d *Deps) { d.MessageRPS = 0 }, "MessageRPS"},
		{"negative message rate", func(d *Deps) { d.MessageRPS = -1 }, "MessageRPS"},
		{"infinite message rate", func(d *Deps) { d.MessageRPS = math.Inf(1) }, "MessageRPS"},
		{"NaN message rate", func(d *Deps) { d.MessageRPS = math.NaN() }, "MessageRPS"},
		{"message burst", func(d *Deps) { d.MessageBurst = 0 }, "MessageBurst"},
		{"deadline weight", func(d *Deps) { d.ClassWeights[0] = 0 }, "deadline"},
		{"decision weight", func(d *Deps) { d.ClassWeights[1] = -1 }, "decision"},
		{"interactive weight", func(d *Deps) { d.ClassWeights[2] = 0 }, "interactive"},
		{"background weight", func(d *Deps) { d.ClassWeights[3] = -1 }, "background"},
		{"chat queue", func(d *Deps) { d.ChatQueue = 0 }, "ChatQueue"},
		{"retries", func(d *Deps) { d.MaxRetries = -1 }, "MaxRetries"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := gateRuntimeDeps(t)
			tc.change(&d)
			if s, err := New(d); s != nil || err == nil || !strings.Contains(err.Error(), tc.field) {
				t.Fatalf("New returned (%v, %v), want an error identifying %s", s, err, tc.field)
			}
		})
	}
}

func TestSenderGateRuntimeEnqueueErrors(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := gateRuntimeDeps(t)
		d.ChatQueue = 1
		d.Metrics = metrics.NewSet()
		s, err := New(d)
		if err != nil {
			t.Fatal(err)
		}
		rejected, rejectedDone := gateRuntimeRequest(Background, 1, "getChat", time.Time{})
		check := func(r Request, want error) {
			t.Helper()
			if err := s.Enqueue(r); !errors.Is(err, want) {
				t.Fatalf("Enqueue error = %v, want %v", err, want)
			}
		}
		checkDrops := func(want ...string) {
			t.Helper()
			var body bytes.Buffer
			d.Metrics.WritePrometheus(&body)
			var got []string
			for line := range strings.SplitSeq(body.String(), "\n") {
				if strings.HasPrefix(line, "yabot_sender_dropped_total{") {
					got = append(got, line)
				}
			}
			slices.Sort(got)
			if !slices.Equal(got, want) {
				t.Errorf("drop metrics = %q, want %q", got, want)
			}
		}
		const backgroundBusy = `yabot_sender_dropped_total{class="background",reason="busy"} 1`
		const deadlineBusy = `yabot_sender_dropped_total{class="deadline",reason="busy"} 1`
		const deadlineMiss = `yabot_sender_dropped_total{class="deadline",reason="would_miss"} 1`
		check(rejected, ErrClosed)
		invalid := rejected
		invalid.Method = ""
		check(invalid, ErrInvalidRequest)
		checkDrops()
		if err := s.Start(t.Context()); err != nil {
			t.Fatal(err)
		}
		defer gateRuntimeStop(t, s)
		for _, change := range []func(*Request){
			func(r *Request) { r.Class = 0 },
			func(r *Request) { r.Class = Background + 1 },
			func(r *Request) { r.Do = nil },
			func(r *Request) { r.Done = nil },
			func(r *Request) { r.Method = "" },
			func(r *Request) { r.Class = Deadline },
			func(r *Request) { r.Class = Interactive },
		} {
			r := rejected
			change(&r)
			check(r, ErrInvalidRequest)
		}
		checkDrops()
		blocked, blockedDone := gateRuntimeRequest(Background, 99, "getChat", time.Time{})
		release := make(chan struct{})
		blocked.Do = func(ctx context.Context, _ *bot.Bot) error {
			select {
			case <-release:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		gateRuntimeEnqueue(t, s, blocked)
		synctest.Wait()
		queued, queuedDone := gateRuntimeRequest(Background, 1, "getChat", time.Time{})
		gateRuntimeEnqueue(t, s, queued)
		check(rejected, ErrBusy)
		checkDrops(backgroundBusy)
		gateRuntimePending(t, queuedDone)
		fullDeadline, fullDeadlineDone := gateRuntimeRequest(Deadline, 1, "answerChatJoinRequestQuery", time.Now().Add(time.Second))
		gateRuntimeEnqueue(t, s, fullDeadline)
		miss := rejected
		miss.Class, miss.Method, miss.Deadline = fullDeadline.Class, fullDeadline.Method, time.Now()
		if !s.WouldMiss(miss.Class, miss.ChatID, miss.Method, miss.Deadline) {
			t.Fatal("WouldMiss returned false for an expired deadline")
		}
		checkDrops(backgroundBusy)
		check(miss, ErrWouldMiss)
		checkDrops(backgroundBusy, deadlineMiss)
		miss.Deadline = fullDeadline.Deadline
		check(miss, ErrBusy)
		checkDrops(backgroundBusy, deadlineBusy, deadlineMiss)
		DroppedResult(Busy, ErrBusy)
		DroppedResult(Expired, ErrWouldMiss)
		checkDrops(backgroundBusy, deadlineBusy, deadlineMiss)
		close(release)
		synctest.Wait()
		for _, done := range []<-chan Result{blockedDone, queuedDone, fullDeadlineDone} {
			if r := gateRuntimeResult(t, done); r.Outcome.Class != telegram.OK {
				t.Fatalf("accepted result = %+v", r)
			}
		}
		gateRuntimeStop(t, s)
		check(rejected, ErrClosed)
		check(invalid, ErrInvalidRequest)
		checkDrops(backgroundBusy, deadlineBusy, deadlineMiss)
		gateRuntimePending(t, rejectedDone)
	})
}

func TestSenderRuntimeLifecycle(t *testing.T) {
	for _, action := range []string{"canceled start", "stop before start"} {
		t.Run(action, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, err := New(gateRuntimeDeps(t))
				if err != nil {
					t.Fatal(err)
				}
				defer gateRuntimeStop(t, s)
				r, done := gateRuntimeRequest(Background, 1, "getChat", time.Time{})
				if action == "stop before start" {
					gateRuntimeStop(t, s)
					if err := s.Start(t.Context()); err == nil {
						t.Error("Start succeeded after Stop")
					}
					if err := s.Enqueue(r); !errors.Is(err, ErrClosed) {
						t.Errorf("Enqueue after Stop = %v, want ErrClosed", err)
					}
					gateRuntimePending(t, done)
					return
				}
				ctx, cancel := context.WithCancel(t.Context())
				cancel()
				if err := s.Start(ctx); !errors.Is(err, context.Canceled) {
					t.Fatalf("Start with canceled context = %v, want context.Canceled", err)
				}
				if err := s.Enqueue(r); !errors.Is(err, ErrClosed) {
					t.Errorf("Enqueue after failed Start = %v, want ErrClosed", err)
				}
				if err := s.Start(t.Context()); err != nil {
					t.Fatalf("Start after cancellation = %v", err)
				}
				if err := s.Start(t.Context()); err == nil {
					t.Error("repeated Start succeeded")
				}
				gateRuntimeEnqueue(t, s, r)
				synctest.Wait()
				if got := gateRuntimeResult(t, done); got.Outcome.Class != telegram.OK || got.Attempts != 1 {
					t.Errorf("request after successful Start = %+v, want one successful attempt", got)
				}
				gateRuntimePending(t, done)
			})
		})
	}
}

func TestSenderRuntimePredictionInputs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := gateRuntimeStart(t, gateRuntimeDeps(t))
		defer gateRuntimeStop(t, s)
		for _, class := range []Class{0, Background + 1} {
			if s.WouldMiss(class, 1, "getChat", time.Now()) {
				t.Errorf("invalid class %d produced a prediction", class)
			}
		}
		r, done := gateRuntimeRequest(Background, 0, "getChat", time.Time{})
		r.Do = func(context.Context, *bot.Bot) error { return &bot.TooManyRequestsError{RetryAfter: 2} }
		gateRuntimeEnqueue(t, s, r)
		synctest.Wait()
		gateRuntimeResult(t, done)
		if s.WouldMiss(Decision, 1, "getChat", time.Time{}) {
			t.Error("request without a deadline would miss")
		}
		if got := testEstimate(s, Decision, 1); got != 2*time.Second {
			t.Errorf("Decision estimate during other-method pause = %v, want 2s", got)
		}
		if !s.WouldMiss(Decision, 1, "getChat", time.Now().Add(time.Second)) {
			t.Error("Decision estimate excluded its method pause")
		}
		if got := testEstimate(s, Deadline, 1); got != 0 {
			t.Errorf("Deadline estimate during other-method pause = %v, want 0", got)
		}
	})
}

func TestSenderRuntimeConcurrentWeightsAndPrediction(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := gateRuntimeStart(t, gateRuntimeDeps(t))
		defer gateRuntimeStop(t, s)
		until := time.Now().Add(time.Second)
		var callers sync.WaitGroup
		for range 3 {
			callers.Go(func() {
				for j := range 50 {
					s.SetChatWeight(int64(j+1), .25, until)
				}
			})
		}
		for chat := int64(1); chat <= 50; chat++ {
			if s.WouldMiss(Deadline, chat, "sendChatJoinRequestWebApp", until) {
				t.Errorf("WouldMiss for idle chat %d = true, want false", chat)
			}
		}
		callers.Wait()
	})
}

func TestSenderGateRuntimePrediction(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := gateRuntimeDeps(t)
		s := gateRuntimeStart(t, d)
		defer gateRuntimeStop(t, s)
		now := time.Now()
		const method = "answerChatJoinRequestQuery"
		if got := testEstimate(s, Deadline, 4); got != 0 {
			t.Fatalf("idle wait = %v, want 0", got)
		}
		trigger, triggerDone := gateRuntimeRequest(Decision, 0, method, time.Time{})
		trigger.Do = func(context.Context, *bot.Bot) error { return &bot.TooManyRequestsError{RetryAfter: 2} }
		gateRuntimeEnqueue(t, s, trigger)
		synctest.Wait()
		if r := gateRuntimeResult(t, triggerDone); r.Outcome.RetryAfter != 2*time.Second {
			t.Fatalf("trigger result = %+v", r)
		}
		if got := testEstimate(s, Deadline, 4); got != 2*time.Second {
			t.Fatalf("paused wait = %v, want 2s", got)
		}
		// No Deadline call has returned, so the backlog adds nothing and only the 2-second pause decides.
		for _, tc := range []struct {
			delay time.Duration
			miss  bool
		}{
			{time.Second, true},
			{2 * time.Second, true},
			{2*time.Second + time.Nanosecond, false},
		} {
			r, done := gateRuntimeRequest(Deadline, 4, method, now.Add(tc.delay))
			synctest.Wait()
			s.mu.Lock()
			loops, tokens, depth := s.loops, s.messageBucket, s.others.queue.depth(Deadline)
			s.mu.Unlock()
			for range 5 {
				if got := s.WouldMiss(r.Class, r.ChatID, r.Method, r.Deadline); got != tc.miss {
					t.Fatalf("WouldMiss at %v = %t, want %t", tc.delay, got, tc.miss)
				}
			}
			synctest.Wait()
			s.mu.Lock()
			afterLoops, afterTokens, afterDepth := s.loops, s.messageBucket, s.others.queue.depth(Deadline)
			s.mu.Unlock()
			if afterLoops != loops || afterTokens != tokens || afterDepth != depth {
				t.Fatal("WouldMiss changed sender state")
			}
			err := s.Enqueue(r)
			if tc.miss && !errors.Is(err, ErrWouldMiss) || !tc.miss && err != nil {
				t.Fatalf("Enqueue at %v returned %v with WouldMiss=%t", tc.delay, err, tc.miss)
			}
			gateRuntimePending(t, done)
		}
		r, done := gateRuntimeRequest(Deadline, 5, "getChat", now.Add(time.Second))
		gateRuntimeEnqueue(t, s, r)
		synctest.Wait()
		if r := gateRuntimeResult(t, done); r.Outcome.Class != telegram.OK {
			t.Fatalf("request using another method class = %+v", r)
		}
	})
}

func TestSenderGateRuntimeExpiredDoneReentry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := gateRuntimeStart(t, gateRuntimeDeps(t))
		defer gateRuntimeStop(t, s)
		first, firstDone := gateRuntimeRequest(Background, 7, "sendMessage", time.Time{})
		gateRuntimeEnqueue(t, s, first)
		synctest.Wait()
		gateRuntimeResult(t, firstDone)
		reentered, reenteredDone := gateRuntimeRequest(Decision, 9, "getChat", time.Time{})
		expired, _ := gateRuntimeRequest(Background, 7, "sendMessage", time.Now().Add(100*time.Millisecond))
		attempted := make(chan struct{}, 1)
		expired.Do = func(context.Context, *bot.Bot) error { attempted <- struct{}{}; return nil }
		done := make(chan Result, 2)
		admission := make(chan error, 1)
		expired.Done = func(r Result) {
			admission <- s.Enqueue(reentered)
			done <- r
		}
		gateRuntimeEnqueue(t, s, expired)
		synctest.Wait()
		gateRuntimePending(t, done)
		time.Sleep(100 * time.Millisecond)
		synctest.Wait()
		gateRuntimeExpired(t, done, 0)
		if err := <-admission; err != nil {
			t.Fatalf("Enqueue from Done returned %v", err)
		}
		if r := gateRuntimeResult(t, reenteredDone); r.Outcome.Class != telegram.OK {
			t.Fatalf("reentered result = %+v", r)
		}
		if len(attempted) != 0 {
			t.Fatal("expired request attempted Do")
		}
	})
}

func TestSenderGateRuntimeChatPause(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := gateRuntimeDeps(t)
		d.Metrics = metrics.NewSet()
		s := gateRuntimeStart(t, d)
		defer gateRuntimeStop(t, s)
		began := time.Now()
		release := make(chan struct{})
		trigger, triggerDone := gateRuntimeRequest(Background, 4, "getChat", time.Time{})
		trigger.Do = func(ctx context.Context, _ *bot.Bot) error {
			select {
			case <-release:
				return &bot.TooManyRequestsError{RetryAfter: 2}
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		gateRuntimeEnqueue(t, s, trigger)
		synctest.Wait()
		long, longDone := gateRuntimeRequest(Background, 4, "approveChatJoinRequest", time.Time{})
		short, shortDone := gateRuntimeRequest(Background, 4, "approveChatJoinRequest", began.Add(2*time.Second))
		other, otherDone := gateRuntimeRequest(Background, 5, "getChat", time.Time{})
		gateRuntimeEnqueue(t, s, long)
		gateRuntimeEnqueue(t, s, short)
		gateRuntimeEnqueue(t, s, other)
		synctest.Wait()
		close(release)
		synctest.Wait()
		if r := gateRuntimeResult(t, triggerDone); r.Attempts != 1 || r.Dropped != 0 || r.Ambiguous || r.Outcome.RetryAfter != 2*time.Second {
			t.Fatalf("429 trigger result = %+v", r)
		}
		gateRuntimeExpired(t, shortDone, 0)
		gateRuntimePending(t, longDone)
		if r := gateRuntimeResult(t, otherDone); r.Outcome.Class != telegram.OK {
			t.Fatalf("unaffected chat result = %+v", r)
		}
		pausedChats := d.Metrics.GetOrCreateGauge(`yabot_sender_gate_paused{scope="chat"}`, nil)
		if got := pausedChats.Get(); got != 1 {
			t.Errorf("paused chats = %v, want 1", got)
		}
		late, _ := gateRuntimeRequest(Interactive, 4, "getChat", began.Add(2*time.Second))
		lateDone := make(chan Result, 2)
		late.Done = func(r Result) {
			lateDone <- r
			runtime.Goexit()
		}
		enqueued := make(chan error, 1)
		callerExited := make(chan struct{})
		go func() {
			defer close(callerExited)
			enqueued <- s.Enqueue(late)
		}()
		<-callerExited
		select {
		case err := <-enqueued:
			if err != nil {
				t.Fatal(err)
			}
		default:
			t.Fatal("Done exited the Enqueue caller's goroutine")
		}
		synctest.Wait()
		gateRuntimeExpired(t, lateDone, 0)
		time.Sleep(2*time.Second - time.Nanosecond)
		synctest.Wait()
		gateRuntimePending(t, longDone)
		time.Sleep(time.Nanosecond)
		synctest.Wait()
		if r := gateRuntimeResult(t, longDone); r.Outcome.Class != telegram.OK {
			t.Fatalf("recovered chat result = %+v", r)
		}
		if got := pausedChats.Get(); got != 0 {
			t.Errorf("paused chats after recovery = %v, want 0", got)
		}
	})
}

func TestSenderRuntimePausedChatDoesNotDelayOtherJoinRequests(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := gateRuntimeStart(t, gateRuntimeDeps(t))
		defer gateRuntimeStop(t, s)
		trigger, done := gateRuntimeRequest(Decision, 1, "getChat", time.Time{})
		trigger.Do = func(context.Context, *bot.Bot) error { return &bot.TooManyRequestsError{RetryAfter: 1} }
		gateRuntimeEnqueue(t, s, trigger)
		synctest.Wait()
		gateRuntimeResult(t, done)
		queued, queuedDone := gateRuntimeRequest(Deadline, 1, "approveChatJoinRequest", time.Now().Add(5*time.Second))
		gateRuntimeEnqueue(t, s, queued)
		synctest.Wait()
		gateRuntimePending(t, queuedDone)
		if got := testEstimate(s, Deadline, 2); got != 0 {
			t.Errorf("unpaused chat predicted wait = %v, want 0", got)
		}
		time.Sleep(time.Second)
		synctest.Wait()
		if got := gateRuntimeResult(t, queuedDone); got.Outcome.Class != telegram.OK || got.Attempts != 1 || got.Dropped != 0 {
			t.Errorf("paused chat result = %+v, want success after recovery", got)
		}
	})
}

func TestSenderLongChatRateLimits(t *testing.T) {
	for _, tc := range []struct {
		name      string
		chats     int
		otherWait time.Duration
	}{
		{"one chat", 1, 0},
		{"three chats", 3, 30 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				deps := gateRuntimeDeps(t)
				deps.Workers = tc.chats
				s := gateRuntimeStart(t, deps)
				defer gateRuntimeStop(t, s)
				const method = "approveChatJoinRequest"
				const retryAfterSeconds = 3590
				const retryAfter = retryAfterSeconds * time.Second
				start := time.Now()
				release := make(chan struct{})
				var results []<-chan Result
				for i := range tc.chats {
					r, done := gateRuntimeRequest(Decision, -int64(i+1), method, time.Time{})
					r.Do = func(context.Context, *bot.Bot) error {
						<-release
						return &bot.TooManyRequestsError{RetryAfter: retryAfterSeconds}
					}
					gateRuntimeEnqueue(t, s, r)
					results = append(results, done)
				}
				synctest.Wait()
				close(release)
				synctest.Wait()
				for _, done := range results {
					if got := gateRuntimeResult(t, done); got.Outcome.RetryAfter != retryAfter {
						t.Fatalf("trigger result = %+v, want retry_after %v", got, retryAfter)
					}
				}
				if err := s.HealthCheck(); err != nil {
					t.Errorf("HealthCheck() = %v, want nil", err)
				}
				other, done := gateRuntimeRequest(Deadline, -4, method, start.Add(tc.otherWait+time.Second))
				if err := s.Enqueue(other); err != nil {
					t.Fatalf("other chat Deadline request rejected: %v", err)
				}
				if got := workerRuntimeReceive(t, done); got.Outcome.Class != telegram.OK || got.Attempts != 1 || time.Since(start) != tc.otherWait {
					t.Fatalf("other chat result = %+v after %v, want success after %v", got, time.Since(start), tc.otherWait)
				}
				for i := range tc.chats {
					own, _ := gateRuntimeRequest(Deadline, -int64(i+1), method, start.Add(retryAfter))
					if err := s.Enqueue(own); !errors.Is(err, ErrWouldMiss) {
						t.Errorf("chat %d admission = %v, want ErrWouldMiss", own.ChatID, err)
					}
				}
			})
		})
	}
}

func TestSenderLongChatRetriesAcrossMethodPauses(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		deps := gateRuntimeDeps(t)
		deps.MaxRetries = 4
		deps.Metrics = metrics.NewSet()
		s := gateRuntimeStart(t, deps)
		defer gateRuntimeStop(t, s)
		busy := deps.Metrics.GetOrCreateGauge(`yabot_sender_workers_busy{class="decision"}`, nil)
		const method = "approveChatJoinRequest"
		const retryAfter = 3590 * time.Second
		const pause = 30 * time.Second
		const batchSize = 3
		start := time.Now()
		var calls [2 * batchSize][]time.Duration
		var results [len(calls)]<-chan Result
		for batch := range 2 {
			for offset := range batchSize {
				i := batch*batchSize + offset
				r, done := gateRuntimeRequest(Decision, -int64(i+1), method, time.Time{})
				results[i] = done
				r.Do = func(context.Context, *bot.Bot) error {
					calls[i] = append(calls[i], time.Since(start))
					if len(calls[i]) == 1 {
						return &bot.TooManyRequestsError{RetryAfter: int(retryAfter / time.Second)}
					}
					return nil
				}
				gateRuntimeEnqueue(t, s, r)
			}
			if batch > 0 {
				<-time.After(pause)
			}
			synctest.Wait()
			requireSenderHealthy(t, s)
			if got := busy.Get(); got != 0 {
				t.Fatalf("busy Decision workers at %v = %v, want 0", time.Since(start), got)
			}
			for i, done := range results[:(batch+1)*batchSize] {
				gateRuntimePending(t, done)
				if len(calls[i]) != 1 {
					t.Fatalf("request %d calls at %v = %v, want one attempt", i, time.Since(start), calls[i])
				}
			}
		}
		probe, done := gateRuntimeRequest(Decision, -7, method, time.Time{})
		gateRuntimeEnqueue(t, s, probe)
		if got := workerRuntimeReceive(t, done); got.Outcome.Class != telegram.OK || got.Attempts != 1 || time.Since(start) != 2*pause {
			t.Fatalf("probe result = %+v at %v, want success at %v", got, time.Since(start), 2*pause)
		}
		<-time.After(time.Until(start.Add(pause + retryAfter)))
		synctest.Wait()
		gateRuntimeStop(t, s)
		for i, done := range results {
			first := time.Duration(i/batchSize) * pause
			if want := []time.Duration{first, first + retryAfter}; !slices.Equal(calls[i], want) {
				t.Errorf("request %d calls = %v, want %v", i, calls[i], want)
			}
			if got := len(done); got != 1 {
				t.Fatalf("request %d completions = %d, want 1", i, got)
			}
			if got := gateRuntimeResult(t, done); got.Outcome.Class != telegram.OK || got.Attempts != 2 || got.Dropped != 0 {
				t.Errorf("request %d result = %+v, want success on the second attempt", i, got)
			}
		}
	})
}

func TestSenderGateRuntimeMethodPause(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := gateRuntimeStart(t, gateRuntimeDeps(t))
		defer gateRuntimeStop(t, s)
		for chatID, seconds := range []int{3, 5} {
			trigger, done := gateRuntimeRequest(Decision, int64(chatID+1), "sendMessage", time.Time{})
			trigger.Do = func(context.Context, *bot.Bot) error { return &bot.TooManyRequestsError{RetryAfter: seconds} }
			gateRuntimeEnqueue(t, s, trigger)
			synctest.Wait()
			if r := gateRuntimeResult(t, done); r.Outcome.RetryAfter != time.Duration(seconds)*time.Second {
				t.Fatalf("trigger %d result = %+v", chatID, r)
			}
		}
		release := make(chan struct{})
		trigger, done := gateRuntimeRequest(Decision, 3, "sendMessage", time.Time{})
		trigger.Do = func(ctx context.Context, _ *bot.Bot) error {
			select {
			case <-release:
				return &bot.TooManyRequestsError{RetryAfter: 4}
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		gateRuntimeEnqueue(t, s, trigger)
		// The blocker holds the only worker for other requests until the 429 has paused chat 3.
		unblock := make(chan struct{})
		blocker, blockerDone := gateRuntimeRequest(Decision, 8, "getChat", time.Time{})
		blocker.Do = func(context.Context, *bot.Bot) error { <-unblock; return nil }
		gateRuntimeEnqueue(t, s, blocker)
		synctest.Wait()
		chatOnly, chatOnlyDone := gateRuntimeRequest(Background, 3, "getChat", time.Now().Add(time.Second))
		gateRuntimeEnqueue(t, s, chatOnly)
		close(release)
		synctest.Wait()
		if got := gateRuntimeResult(t, done); got.Outcome.RetryAfter != 4*time.Second {
			t.Fatalf("escalating 429 = %+v, want 4s RetryAfter", got)
		}
		gateRuntimeExpired(t, chatOnlyDone, 0)
		close(unblock)
		synctest.Wait()
		gateRuntimeResult(t, blockerDone)
		blocked, blockedDone := gateRuntimeRequest(Background, 9, "editMessageText", time.Time{})
		other, otherDone := gateRuntimeRequest(Decision, 9, "getChat", time.Time{})
		gateRuntimeEnqueue(t, s, blocked)
		gateRuntimeEnqueue(t, s, other)
		synctest.Wait()
		gateRuntimePending(t, blockedDone)
		if r := gateRuntimeResult(t, otherDone); r.Outcome.Class != telegram.OK {
			t.Fatalf("unpaused method class result = %+v", r)
		}
		time.Sleep(5*time.Second - time.Nanosecond)
		synctest.Wait()
		gateRuntimePending(t, blockedDone)
		time.Sleep(time.Nanosecond)
		synctest.Wait()
		if r := gateRuntimeResult(t, blockedDone); r.Outcome.Class != telegram.OK {
			t.Fatalf("recovered method class result = %+v", r)
		}
	})
}

func TestSenderGateRuntimeSuccessesPreventMethodPause(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := gateRuntimeStart(t, gateRuntimeDeps(t))
		defer gateRuntimeStop(t, s)
		for chatID := int64(10); chatID < 13; chatID++ {
			ok, done := gateRuntimeRequest(Decision, chatID, "sendMessage", time.Time{})
			gateRuntimeEnqueue(t, s, ok)
			synctest.Wait()
			gateRuntimeResult(t, done)
		}
		for chatID := int64(1); chatID <= 3; chatID++ {
			trigger, done := gateRuntimeRequest(Decision, chatID, "sendMessage", time.Time{})
			trigger.Do = func(context.Context, *bot.Bot) error { return &bot.TooManyRequestsError{RetryAfter: 3} }
			gateRuntimeEnqueue(t, s, trigger)
			synctest.Wait()
			gateRuntimeResult(t, done)
		}
		other, done := gateRuntimeRequest(Decision, 9, "sendMessage", time.Time{})
		gateRuntimeEnqueue(t, s, other)
		synctest.Wait()
		if r := gateRuntimeResult(t, done); r.Outcome.Class != telegram.OK {
			t.Fatalf("request in another chat = %+v, want OK without a method pause", r)
		}
	})
}

func TestSenderGateRuntimeFailedAttemptsPreventMethodPause(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := gateRuntimeStart(t, gateRuntimeDeps(t))
		defer gateRuntimeStop(t, s)
		for chatID, err := range []error{
			context.DeadlineExceeded,
			&net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED},
			nil,
		} {
			r, done := gateRuntimeRequest(Decision, int64(chatID+10), "sendMessage", time.Time{})
			r.NoRetry = true
			r.Do = func(context.Context, *bot.Bot) error { return err }
			gateRuntimeEnqueue(t, s, r)
			synctest.Wait()
			gateRuntimeResult(t, done)
		}
		for chatID := int64(1); chatID <= 3; chatID++ {
			trigger, done := gateRuntimeRequest(Decision, chatID, "sendMessage", time.Time{})
			trigger.Do = func(context.Context, *bot.Bot) error { return &bot.TooManyRequestsError{RetryAfter: 3} }
			gateRuntimeEnqueue(t, s, trigger)
			synctest.Wait()
			gateRuntimeResult(t, done)
		}
		other, done := gateRuntimeRequest(Decision, 9, "sendMessage", time.Time{})
		gateRuntimeEnqueue(t, s, other)
		synctest.Wait()
		if r := gateRuntimeResult(t, done); r.Outcome.Class != telegram.OK {
			t.Fatalf("request in another chat = %+v, want OK without a method pause", r)
		}
	})
}

func TestSenderGateRuntime429CountedOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := gateRuntimeStart(t, gateRuntimeDeps(t))
		defer gateRuntimeStop(t, s)
		for chatID := int64(10); chatID < 12; chatID++ {
			ok, done := gateRuntimeRequest(Decision, chatID, "sendMessage", time.Time{})
			gateRuntimeEnqueue(t, s, ok)
			synctest.Wait()
			gateRuntimeResult(t, done)
		}
		for chatID := int64(1); chatID <= 3; chatID++ {
			trigger, done := gateRuntimeRequest(Decision, chatID, "sendMessage", time.Time{})
			trigger.Do = func(context.Context, *bot.Bot) error { return &bot.TooManyRequestsError{RetryAfter: 3} }
			gateRuntimeEnqueue(t, s, trigger)
			synctest.Wait()
			gateRuntimeResult(t, done)
		}
		other, done := gateRuntimeRequest(Decision, 9, "sendMessage", time.Time{})
		gateRuntimeEnqueue(t, s, other)
		synctest.Wait()
		gateRuntimePending(t, done)
		time.Sleep(3 * time.Second)
		synctest.Wait()
		gateRuntimeResult(t, done)
	})
}

func gateRuntimeExpectMethodPause(t *testing.T, s *Sender) {
	t.Helper()
	for chatID := int64(1); chatID <= 3; chatID++ {
		trigger, done := gateRuntimeRequest(Decision, chatID, "sendMessage", time.Time{})
		trigger.Do = func(context.Context, *bot.Bot) error { return &bot.TooManyRequestsError{RetryAfter: 2} }
		gateRuntimeEnqueue(t, s, trigger)
		synctest.Wait()
		gateRuntimeResult(t, done)
	}
	other, done := gateRuntimeRequest(Decision, 9, "sendMessage", time.Time{})
	gateRuntimeEnqueue(t, s, other)
	synctest.Wait()
	gateRuntimePending(t, done)
	time.Sleep(2 * time.Second)
	synctest.Wait()
	if r := gateRuntimeResult(t, done); r.Outcome.Class != telegram.OK {
		t.Fatalf("request after the method pause = %+v, want OK", r)
	}
}

func TestSenderGateRuntimeQueuedExpiriesDoNotDiluteMethodPause(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := gateRuntimeStart(t, gateRuntimeDeps(t))
		defer gateRuntimeStop(t, s)
		release := make(chan struct{})
		// The blocker holds the only message worker.
		blocker, blocked := gateRuntimeRequest(Decision, 99, "sendMessage", time.Time{})
		blocker.Do = func(context.Context, *bot.Bot) error { <-release; return nil }
		gateRuntimeEnqueue(t, s, blocker)
		synctest.Wait()
		var expired []<-chan Result
		for chatID := int64(20); chatID < 23; chatID++ {
			r, done := gateRuntimeRequest(Decision, chatID, "sendMessage", time.Now().Add(100*time.Millisecond))
			r.Do = func(context.Context, *bot.Bot) error {
				t.Error("expired request was sent")
				return nil
			}
			gateRuntimeEnqueue(t, s, r)
			expired = append(expired, done)
		}
		time.Sleep(200 * time.Millisecond)
		close(release)
		synctest.Wait()
		gateRuntimeResult(t, blocked)
		for _, done := range expired {
			gateRuntimeExpired(t, done, 0)
		}
		gateRuntimeExpectMethodPause(t, s)
	})
}

func TestSenderGateRuntimeInFlightRequestsDoNotDiluteMethodPause(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := gateRuntimeDeps(t)
		d.MessageWorkers = 8
		s := gateRuntimeStart(t, d)
		defer gateRuntimeStop(t, s)
		release := make(chan struct{})
		var inFlight []<-chan Result
		for chatID := int64(20); chatID < 23; chatID++ {
			r, done := gateRuntimeRequest(Decision, chatID, "sendMessage", time.Time{})
			r.Do = func(ctx context.Context, _ *bot.Bot) error {
				select {
				case <-release:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			gateRuntimeEnqueue(t, s, r)
			inFlight = append(inFlight, done)
		}
		synctest.Wait()
		for _, done := range inFlight {
			gateRuntimePending(t, done)
		}
		gateRuntimeExpectMethodPause(t, s)
		close(release)
		synctest.Wait()
		for _, done := range inFlight {
			gateRuntimeResult(t, done)
		}
	})
}

func TestSenderGateRuntimeZeroRetryAfterCountsAs429(t *testing.T) {
	for _, tc := range []struct {
		name string
		wrap func(error) error
	}{
		{"raw", func(err error) error { return err }},
		{"sanitized", func(err error) error { return telegram.SafeError(err, "123456:test-token") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := gateRuntimeStart(t, gateRuntimeDeps(t))
				defer gateRuntimeStop(t, s)
				for chatID, seconds := range []int{0, 2, 2} {
					trigger, done := gateRuntimeRequest(Decision, int64(chatID+1), "sendMessage", time.Time{})
					trigger.Do = func(context.Context, *bot.Bot) error {
						return tc.wrap(&bot.TooManyRequestsError{
							Message:    fmt.Sprintf("too many requests, Too Many Requests: retry after %d", seconds),
							RetryAfter: seconds,
						})
					}
					gateRuntimeEnqueue(t, s, trigger)
					synctest.Wait()
					if r := gateRuntimeResult(t, done); r.Ambiguous {
						t.Fatalf("429 with retry_after %d = %+v, want unambiguous", seconds, r)
					}
				}
				other, done := gateRuntimeRequest(Decision, 9, "sendMessage", time.Time{})
				gateRuntimeEnqueue(t, s, other)
				synctest.Wait()
				gateRuntimePending(t, done)
				time.Sleep(2 * time.Second)
				synctest.Wait()
				gateRuntimeResult(t, done)
			})
		})
	}
}

func TestSenderGateRuntimeZeroRetryAfterRetriesBeforeDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := gateRuntimeDeps(t)
		d.MaxRetries = 2
		s := gateRuntimeStart(t, d)
		defer gateRuntimeStop(t, s)
		start := time.Now()
		r, done := gateRuntimeRequest(Deadline, 6, "sendChatJoinRequestWebApp", start.Add(500*time.Millisecond))
		r.Do = func(context.Context, *bot.Bot) error {
			if time.Since(start) < 100*time.Millisecond {
				return &bot.TooManyRequestsError{RetryAfter: 0}
			}
			return nil
		}
		gateRuntimeEnqueue(t, s, r)
		time.Sleep(500 * time.Millisecond)
		synctest.Wait()
		if got := gateRuntimeResult(t, done); got.Outcome.Class != telegram.OK || got.Attempts != 2 || got.Ambiguous {
			t.Fatalf("result = %+v, want OK on the second attempt and unambiguous", got)
		}
	})
}

func TestSenderGateRuntimeMethodPauseExpiry(t *testing.T) {
	for _, tc := range []struct {
		name             string
		queueBeforePause bool
	}{
		{name: "queued", queueBeforePause: true},
		{name: "admission", queueBeforePause: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := gateRuntimeStart(t, gateRuntimeDeps(t))
				defer gateRuntimeStop(t, s)
				release := make(chan struct{})
				trigger, triggerDone := gateRuntimeRequest(Decision, 0, "approveChatJoinRequest", time.Time{})
				trigger.Do = func(ctx context.Context, _ *bot.Bot) error {
					select {
					case <-release:
						return &bot.TooManyRequestsError{RetryAfter: 5}
					case <-ctx.Done():
						return ctx.Err()
					}
				}
				gateRuntimeEnqueue(t, s, trigger)
				synctest.Wait()
				now := time.Now()
				short, shortDone := gateRuntimeRequest(Interactive, 9, "answerChatJoinRequestQuery", now.Add(time.Second))
				long, longDone := gateRuntimeRequest(Interactive, 10, "answerChatJoinRequestQuery", now.Add(6*time.Second))
				unaffected, unaffectedDone := gateRuntimeRequest(Interactive, 11, "getChat", now.Add(time.Second))
				if tc.queueBeforePause {
					gateRuntimeEnqueue(t, s, short)
					gateRuntimeEnqueue(t, s, long)
					gateRuntimeEnqueue(t, s, unaffected)
					synctest.Wait()
					gateRuntimePending(t, shortDone)
				}
				close(release)
				synctest.Wait()
				if r := gateRuntimeResult(t, triggerDone); r.Outcome.RetryAfter != 5*time.Second {
					t.Fatalf("429 trigger result = %+v", r)
				}
				if !tc.queueBeforePause {
					gateRuntimeEnqueue(t, s, short)
					gateRuntimeEnqueue(t, s, long)
					gateRuntimeEnqueue(t, s, unaffected)
					synctest.Wait()
				}
				gateRuntimeExpired(t, shortDone, 0)
				if !tc.queueBeforePause {
					s.mu.Lock()
					pending := len(s.expireChats)
					s.mu.Unlock()
					if pending != 0 {
						t.Errorf("%d expired admissions retained after their callbacks", pending)
					}
				}
				gateRuntimePending(t, longDone)
				if got := gateRuntimeResult(t, unaffectedDone); got.Outcome.Class != telegram.OK || got.Attempts != 1 {
					t.Errorf("other method during pause = %+v, want one successful attempt", got)
				}
				time.Sleep(5 * time.Second)
				synctest.Wait()
				if got := gateRuntimeResult(t, longDone); got.Outcome.Class != telegram.OK || got.Attempts != 1 {
					t.Errorf("request with time remaining after recovery = %+v, want one successful attempt", got)
				}
			})
		})
	}
}

func TestSenderGateRuntimeGlobalPause(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := gateRuntimeDeps(t)
		d.MessageRPS, d.MessageBurst = 1, 3
		s := gateRuntimeStart(t, d)
		defer gateRuntimeStop(t, s)
		began := time.Now()
		trigger, triggerDone := gateRuntimeRequest(Background, 0, "getChat", time.Time{})
		trigger.Do = func(context.Context, *bot.Bot) error { return &bot.TooManyRequestsError{RetryAfter: 31} }
		gateRuntimeEnqueue(t, s, trigger)
		synctest.Wait()
		gateRuntimeResult(t, triggerDone)
		s.mu.Lock()
		pausedBucket := s.messageBucket
		s.mu.Unlock()
		time.Sleep(5 * time.Second)
		var results []<-chan Result
		for i, method := range []string{"approveChatJoinRequest", "getChat", "sendMessage"} {
			r, done := gateRuntimeRequest(Decision, int64(i+10), method, time.Time{})
			gateRuntimeEnqueue(t, s, r)
			results = append(results, done)
		}
		synctest.Wait()
		time.Sleep(26*time.Second - time.Nanosecond)
		synctest.Wait()
		for _, done := range results {
			gateRuntimePending(t, done)
		}
		s.mu.Lock()
		actualBucket := s.messageBucket
		tokens, _ := s.messageBucket.balance(time.Now())
		s.mu.Unlock()
		if actualBucket != pausedBucket || tokens != d.MessageBurst {
			t.Fatalf("message bucket changed during pause: before %+v, after %+v, available %d", pausedBucket, actualBucket, tokens)
		}
		time.Sleep(time.Nanosecond)
		synctest.Wait()
		for _, done := range results {
			if r := gateRuntimeResult(t, done); r.Outcome.Class != telegram.OK || r.Attempts != 1 {
				t.Fatalf("first burst after pause: %+v", r)
			}
		}
		if elapsed := time.Since(began); elapsed != 31*time.Second {
			t.Fatalf("first burst elapsed = %v, want 31s", elapsed)
		}
	})
}

// Admin writes run on the message scheduler, yet their 429s still pause only the other method class.
func TestSenderGateRuntimeAdminWritePauseScope(t *testing.T) {
	for _, tc := range []struct {
		trigger string
		paused  []string
		free    []string
	}{
		{"banChatMember", []string{"getChat", "unbanChatMember"}, []string{"sendMessage", "approveChatJoinRequest"}},
		{"sendMessage", []string{"editMessageText"}, []string{"banChatMember", "getChat", "approveChatJoinRequest"}},
	} {
		t.Run(tc.trigger, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := gateRuntimeStart(t, gateRuntimeDeps(t))
				defer gateRuntimeStop(t, s)
				trigger, triggerDone := gateRuntimeRequest(Decision, 0, tc.trigger, time.Time{})
				trigger.Do = func(context.Context, *bot.Bot) error { return &bot.TooManyRequestsError{RetryAfter: 5} }
				trigger.NoRetry = true
				gateRuntimeEnqueue(t, s, trigger)
				synctest.Wait()
				gateRuntimeResult(t, triggerDone)
				var paused, free []<-chan Result
				for i, method := range tc.paused {
					r, done := gateRuntimeRequest(Decision, int64(i+10), method, time.Time{})
					gateRuntimeEnqueue(t, s, r)
					paused = append(paused, done)
				}
				for i, method := range tc.free {
					r, done := gateRuntimeRequest(Decision, int64(i+20), method, time.Time{})
					gateRuntimeEnqueue(t, s, r)
					free = append(free, done)
				}
				time.Sleep(time.Second)
				synctest.Wait()
				for i, done := range free {
					if r := gateRuntimeResult(t, done); r.Outcome.Class != telegram.OK {
						t.Errorf("%s during the pause = %+v, want it sent", tc.free[i], r)
					}
				}
				for _, done := range paused {
					gateRuntimePending(t, done)
				}
				time.Sleep(5 * time.Second)
				synctest.Wait()
				for i, done := range paused {
					if r := gateRuntimeResult(t, done); r.Outcome.Class != telegram.OK {
						t.Errorf("%s after the pause = %+v, want it sent", tc.paused[i], r)
					}
				}
			})
		})
	}
}

// Queue depth and busy workers add the message scheduler to the other one.
func TestSenderGateRuntimeMetricsIncludeMessages(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := gateRuntimeDeps(t)
		d.Metrics = metrics.NewSet()
		s := gateRuntimeStart(t, d)
		defer gateRuntimeStop(t, s)
		release := make(chan struct{})
		defer close(release)
		hold := func(ctx context.Context, _ *bot.Bot) error {
			select {
			case <-release:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		// Each scheduler has one worker: one request of each kind runs and one of each waits.
		for _, method := range []string{"getChat", "sendMessage"} {
			running, _ := gateRuntimeRequest(Decision, 1, method, time.Time{})
			running.Do = hold
			gateRuntimeEnqueue(t, s, running)
			synctest.Wait()
			queued, _ := gateRuntimeRequest(Decision, 2, method, time.Time{})
			gateRuntimeEnqueue(t, s, queued)
		}
		synctest.Wait()
		var body bytes.Buffer
		d.Metrics.WritePrometheus(&body)
		for _, line := range []string{`yabot_sender_queue_depth{class="decision"} 2`, `yabot_sender_workers_busy{class="decision"} 2`} {
			if !strings.Contains("\n"+body.String(), "\n"+line+"\n") {
				t.Errorf("missing metric %q in %s", line, body.String())
			}
		}
	})
}

func TestSenderGateRuntimeMetrics(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := gateRuntimeDeps(t)
		d.MaxRetries = 1
		d.Metrics = metrics.NewSet()
		var logs bytes.Buffer
		d.Log = slog.New(slog.NewJSONHandler(&logs, nil))
		s := gateRuntimeStart(t, d)
		defer gateRuntimeStop(t, s)
		release := make(chan struct{})
		request, done := gateRuntimeRequest(Decision, 0, "getChat", time.Time{})
		var calls int
		request.Do = func(ctx context.Context, _ *bot.Bot) error {
			calls++
			if calls > 1 {
				return nil
			}
			select {
			case <-release:
				return &bot.TooManyRequestsError{RetryAfter: 31}
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		gateRuntimeEnqueue(t, s, request)
		synctest.Wait()
		short, shortDone := gateRuntimeRequest(Deadline, 8, "answerChatJoinRequestQuery", time.Now().Add(20*time.Second))
		gateRuntimeEnqueue(t, s, short)
		synctest.Wait()
		scrape := func(want ...string) string {
			t.Helper()
			var body bytes.Buffer
			d.Metrics.WritePrometheus(&body)
			exposition := body.String()
			for _, line := range want {
				if !strings.Contains("\n"+exposition, "\n"+line+"\n") {
					t.Errorf("missing metric %q in %s", line, exposition)
				}
			}
			return exposition
		}
		scrape(`yabot_sender_queue_depth{class="deadline"} 1`, `yabot_sender_workers_busy{class="decision"} 1`)
		time.Sleep(time.Second)
		close(release)
		synctest.Wait()
		gateRuntimeExpired(t, shortDone, 0)
		gateRuntimePending(t, done)
		scrape(
			`yabot_sender_queue_depth{class="deadline"} 0`, `yabot_sender_workers_busy{class="decision"} 0`,
			`yabot_sender_dropped_total{class="deadline",reason="expired"} 1`,
			`yabot_sender_requests_total{method="getChat",class="decision",outcome="retry"} 1`,
			`yabot_sender_gate_paused{scope="class"} 1`, `yabot_sender_gate_paused{scope="global"} 1`,
		)
		unknown, unknownDone := gateRuntimeRequest(Background, 9, "unrecognized\"method\n", time.Time{})
		gateRuntimeEnqueue(t, s, unknown)
		time.Sleep(31 * time.Second)
		synctest.Wait()
		gateRuntimeResult(t, done)
		gateRuntimeResult(t, unknownDone)
		exposition := scrape(
			`yabot_sender_requests_total{method="getChat",class="decision",outcome="ok"} 1`,
			`yabot_sender_requests_total{method="other",class="background",outcome="ok"} 1`,
			`yabot_sender_gate_paused{scope="class"} 0`, `yabot_sender_gate_paused{scope="global"} 0`,
			`yabot_sender_queue_depth{class="decision"} 0`, `yabot_sender_queue_depth{class="background"} 0`,
			`yabot_sender_workers_busy{class="decision"} 0`, `yabot_sender_workers_busy{class="background"} 0`,
			`yabot_sender_latency_seconds_count{class="decision"} 1`, `yabot_sender_latency_seconds_sum{class="decision"} 32`,
		)
		if strings.Contains(exposition, "unrecognized") || strings.Contains(exposition, `yabot_sender_latency_seconds_count{class="deadline"}`) {
			t.Fatalf("unexpected method label or latency for a dropped request in %s", exposition)
		}
		logLines := logs.String()
		entered := `"level":"WARN","msg":"sender entered global pause"`
		left := `"level":"INFO","msg":"sender left global pause"`
		if strings.Count(logLines, entered) != 1 || strings.Count(logLines, left) != 1 || strings.Index(logLines, entered) > strings.Index(logLines, left) {
			t.Fatalf("global pause transition logs: %s", logLines)
		}
	})
}

func TestSenderGateRuntimePauseExtension(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := gateRuntimeDeps(t)
		d.Workers = 2
		s := gateRuntimeStart(t, d)
		defer gateRuntimeStop(t, s)
		began := time.Now()
		releases := []chan struct{}{make(chan struct{}), make(chan struct{})}
		var results []<-chan Result
		for i, seconds := range []int{31, 35} {
			trigger, done := gateRuntimeRequest(Decision, 0, "getChat", time.Time{})
			trigger.Do = func(ctx context.Context, _ *bot.Bot) error {
				select {
				case <-releases[i]:
					return &bot.TooManyRequestsError{RetryAfter: seconds}
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			gateRuntimeEnqueue(t, s, trigger)
			results = append(results, done)
		}
		synctest.Wait()
		close(releases[0])
		synctest.Wait()
		gateRuntimeResult(t, results[0])
		short, shortDone := gateRuntimeRequest(Interactive, 8, "sendMessage", began.Add(33*time.Second))
		gateRuntimeEnqueue(t, s, short)
		synctest.Wait()
		gateRuntimePending(t, shortDone)
		close(releases[1])
		synctest.Wait()
		gateRuntimeResult(t, results[1])
		gateRuntimeExpired(t, shortDone, 0)
	})
}

func TestSenderGateRuntimeDeadline429(t *testing.T) {
	for _, tc := range []struct {
		name       string
		class      Class
		method     string
		remaining  time.Duration
		retryAfter int
		noRetry    bool
	}{
		{name: "default", class: Deadline, method: "approveChatJoinRequest", remaining: time.Second, retryAfter: 2},
		{name: "no retry", class: Deadline, method: "approveChatJoinRequest", remaining: time.Second, retryAfter: 2, noRetry: true},
		{name: "interactive no retry", class: Interactive, method: "leaveChat", remaining: 5 * time.Second, retryAfter: 6, noRetry: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				d := gateRuntimeDeps(t)
				d.MaxRetries = 2
				s := gateRuntimeStart(t, d)
				defer gateRuntimeStop(t, s)
				r, done := gateRuntimeRequest(tc.class, 6, tc.method, time.Now().Add(tc.remaining))
				r.NoRetry = tc.noRetry
				r.Do = func(context.Context, *bot.Bot) error { return &bot.TooManyRequestsError{RetryAfter: tc.retryAfter} }
				gateRuntimeEnqueue(t, s, r)
				synctest.Wait()
				gateRuntimeExpired(t, done, 1)
			})
		})
	}
}

func TestSenderGateRuntimeDeadline429Escalation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := gateRuntimeDeps(t)
		d.MaxRetries = 1
		s := gateRuntimeStart(t, d)
		defer gateRuntimeStop(t, s)
		for i, tc := range []struct {
			retryAfterSeconds int
			remaining         time.Duration
		}{
			{8, 500 * time.Millisecond},
			{1, 500 * time.Millisecond},
			{1, 2 * time.Second},
		} {
			r, done := gateRuntimeRequest(Deadline, int64(i+1), "approveChatJoinRequest", time.Now().Add(tc.remaining))
			r.Do = func(context.Context, *bot.Bot) error {
				return &bot.TooManyRequestsError{RetryAfter: tc.retryAfterSeconds}
			}
			gateRuntimeEnqueue(t, s, r)
			synctest.Wait()
			gateRuntimeExpired(t, done, 1)
		}
	})
}

func TestSenderGateRuntimeRefundBeforeAttempt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := gateRuntimeDeps(t)
		d.MessageRPS, d.MessageBurst = 0.1, 1
		s := gateRuntimeStart(t, d)
		defer gateRuntimeStop(t, s)
		began := time.Now()
		r, done := gateRuntimeRequest(Background, -7, "sendMessage", time.Time{})
		calledAt := make(chan time.Time, 1)
		r.Do = func(context.Context, *bot.Bot) error {
			calledAt <- time.Now()
			return nil
		}
		s.mu.Lock()
		s.onDispatch = func(now time.Time, entry *item) {
			s.onDispatch = nil
			s.record429(now, entry.request.ChatID, entry.method, time.Second)
		}
		s.mu.Unlock()
		gateRuntimeEnqueue(t, s, r)
		synctest.Wait()
		gateRuntimePending(t, done)
		s.mu.Lock()
		messageAvailable := s.messageBucket.has(time.Now())
		chatAvailable := s.chatBuckets.has(time.Now(), r.ChatID, classifyMethod(r.Method))
		s.mu.Unlock()
		if !messageAvailable || !chatAvailable {
			t.Errorf("tokens available during pause: message=%t, chat=%t; want both", messageAvailable, chatAvailable)
		}
		time.Sleep(time.Second)
		synctest.Wait()
		if r := gateRuntimeResult(t, done); r.Outcome.Class != telegram.OK || r.Attempts != 1 {
			t.Fatalf("request after recovery = %+v", r)
		}
		select {
		case at := <-calledAt:
			if elapsed := at.Sub(began); elapsed != time.Second {
				t.Fatalf("Do started after %v, want 1s", elapsed)
			}
		default:
			t.Fatal("Do was not called")
		}
	})
}

func TestSenderGateRuntimeRefundsMessageToken(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := gateRuntimeDeps(t)
		d.MessageRPS, d.MessageBurst = 0.1, 1
		s := gateRuntimeStart(t, d)
		defer gateRuntimeStop(t, s)
		paused, pausedDone := gateRuntimeRequest(Background, -7, "sendMessage", time.Time{})
		other, otherDone := gateRuntimeRequest(Background, -8, "sendMessage", time.Time{})
		s.mu.Lock()
		s.onDispatch = func(now time.Time, entry *item) {
			s.onDispatch = nil
			s.record429(now, entry.request.ChatID, entry.method, time.Second)
		}
		s.mu.Unlock()
		gateRuntimeEnqueue(t, s, paused)
		gateRuntimeEnqueue(t, s, other)
		synctest.Wait()
		gateRuntimePending(t, pausedDone)
		if r := gateRuntimeResult(t, otherDone); r.Outcome.Class != telegram.OK || r.Attempts != 1 {
			t.Fatalf("other chat result = %+v, want it sent at once with the returned token", r)
		}
	})
}

func TestSenderGateRuntime429Requeues(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := gateRuntimeDeps(t)
		d.MaxRetries, d.MessageRPS, d.MessageBurst = 1, 1, 1
		s := gateRuntimeStart(t, d)
		defer gateRuntimeStop(t, s)
		release := make(chan struct{})
		first, firstDone := gateRuntimeRequest(Decision, 4, "sendMessage", time.Time{})
		var attempts int
		first.Do = func(ctx context.Context, _ *bot.Bot) error {
			attempts++
			if attempts > 1 {
				return nil
			}
			select {
			case <-release:
				return &bot.TooManyRequestsError{RetryAfter: 2}
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		gateRuntimeEnqueue(t, s, first)
		synctest.Wait()
		second, secondDone := gateRuntimeRequest(Decision, 4, "sendMessage", time.Time{})
		gateRuntimeEnqueue(t, s, second)
		synctest.Wait()
		if got := queuedDepth(s, Decision); got != 1 {
			t.Errorf("Decision backlog before the 429 = %v, want one untouched request", got)
		}
		gateRuntimePending(t, secondDone)
		close(release)
		synctest.Wait()
		if got := queuedDepth(s, Decision); got != 2 {
			t.Errorf("Decision backlog during the 429 pause = %v, want 2 requests", got)
		}
		time.Sleep(2*time.Second - time.Nanosecond)
		synctest.Wait()
		gateRuntimePending(t, firstDone)
		gateRuntimePending(t, secondDone)
		time.Sleep(time.Nanosecond)
		synctest.Wait()
		if r := gateRuntimeResult(t, firstDone); r.Outcome.Class != telegram.OK || r.Attempts != 2 || r.Ambiguous {
			t.Fatalf("retried head = %+v", r)
		}
		gateRuntimePending(t, secondDone)
		time.Sleep(time.Second)
		synctest.Wait()
		if r := gateRuntimeResult(t, secondDone); r.Outcome.Class != telegram.OK || r.Attempts != 1 {
			t.Fatalf("request behind retried head = %+v", r)
		}
	})
}

func TestSenderGateRuntimeNoSpin(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := gateRuntimeDeps(t)
		d.MessageRPS, d.MessageBurst = 0.1, 5
		s := gateRuntimeStart(t, d)
		defer gateRuntimeStop(t, s)
		now := time.Now()
		first, firstDone := gateRuntimeRequest(Background, -7, "sendMessage", time.Time{})
		gateRuntimeEnqueue(t, s, first)
		synctest.Wait()
		gateRuntimeResult(t, firstDone)
		s.mu.Lock()
		loops := s.loops
		s.mu.Unlock()
		second, secondDone := gateRuntimeRequest(Background, -7, "editMessageText", time.Time{})
		gateRuntimeEnqueue(t, s, second)
		synctest.Wait()
		time.Sleep(2 * time.Second)
		synctest.Wait()
		gateRuntimePending(t, secondDone)
		s.mu.Lock()
		blockedLoops := s.loops - loops
		tokens, _ := s.messageBucket.balance(time.Now())
		s.mu.Unlock()
		if blockedLoops == 0 || blockedLoops > 4 || tokens != d.MessageBurst-1 {
			t.Fatalf("blocked across %v: loops=%d, tokens=%d; want 1–4 loops, %d tokens", time.Since(now), blockedLoops, tokens, d.MessageBurst-1)
		}
		time.Sleep(time.Second)
		synctest.Wait()
		if r := gateRuntimeResult(t, secondDone); r.Outcome.Class != telegram.OK {
			t.Fatalf("chat bucket recovery result = %+v", r)
		}
	})
}

func TestSenderGateRuntimeAllBackloggedChatsPausedNoSpin(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := gateRuntimeStart(t, gateRuntimeDeps(t))
		defer gateRuntimeStop(t, s)
		chats := [...]int64{-1, -2}
		for _, chat := range chats {
			trigger, done := gateRuntimeRequest(Decision, chat, "getChat", time.Time{})
			trigger.Do = func(context.Context, *bot.Bot) error {
				return &bot.TooManyRequestsError{RetryAfter: 1}
			}
			gateRuntimeEnqueue(t, s, trigger)
			synctest.Wait()
			if got := gateRuntimeResult(t, done); got.Outcome.RetryAfter != time.Second {
				t.Fatalf("chat %d pause trigger = %+v, want 1s RetryAfter", chat, got)
			}
		}
		var backlog [len(chats)]<-chan Result
		for i, chat := range chats {
			r, done := gateRuntimeRequest(Decision, chat, "getChat", time.Time{})
			backlog[i] = done
			gateRuntimeEnqueue(t, s, r)
		}
		synctest.Wait()
		s.mu.Lock()
		before := s.loops
		s.mu.Unlock()

		time.Sleep(time.Second - time.Nanosecond)
		synctest.Wait()
		for _, done := range backlog {
			gateRuntimePending(t, done)
		}
		s.mu.Lock()
		loops := s.loops - before
		s.mu.Unlock()
		if loops > 3 {
			t.Errorf("scheduler ran %d iterations while every backlogged chat was paused, want at most 3", loops)
		}

		time.Sleep(time.Nanosecond)
		synctest.Wait()
		for i, done := range backlog {
			if got := gateRuntimeResult(t, done); got.Outcome.Class != telegram.OK || got.Dropped != 0 || got.Attempts != 1 {
				t.Errorf("chat %d after recovery = %+v, want success in one attempt", chats[i], got)
			}
		}
	})
}

type senderTestLogWriter func([]byte) (int, error)

func (w senderTestLogWriter) Write(p []byte) (int, error) { return w(p) }

func TestSenderGateRuntimeRaidWeight(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := gateRuntimeDeps(t)
		d.ClassWeights = [4]int{1, 1, 1, 1}
		var weightLogs bytes.Buffer
		var s *Sender
		d.Log = slog.New(slog.NewJSONHandler(senderTestLogWriter(func(p []byte) (int, error) {
			testEstimate(s, Deadline, 1)
			return weightLogs.Write(p)
		}), nil))
		s = gateRuntimeStart(t, d)
		defer gateRuntimeStop(t, s)
		release := make(chan struct{})
		blocker, _ := gateRuntimeRequest(Background, 8, "getChat", time.Time{})
		blocker.Do = func(ctx context.Context, _ *bot.Bot) error {
			select {
			case <-release:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		gateRuntimeEnqueue(t, s, blocker)
		synctest.Wait()
		until := time.Now().Add(time.Minute)
		s.SetChatWeight(1, 0.25, until)
		if weightLogs.Len() != 0 {
			t.Errorf("valid chat weight produced a warning: %s", weightLogs.String())
		}
		s.SetChatWeight(1, math.NaN(), until)
		logs := weightLogs.String()
		if strings.Count(logs, "\"level\":\"WARN\"") != 1 || !strings.Contains(logs, "invalid chat weight") {
			t.Errorf("chat weight logs = %s, want one warning for the invalid weight", logs)
		}
		deadlineIDs := make(chan int64, 16)
		interactiveIDs := make(chan int64, 16)
		for _, tc := range []struct {
			class  Class
			method string
			ids    chan int64
		}{
			{Deadline, "approveChatJoinRequest", deadlineIDs},
			{Interactive, "getChat", interactiveIDs},
		} {
			for _, chatID := range []int64{1, 2} {
				for range 8 {
					r, _ := gateRuntimeRequest(tc.class, chatID, tc.method, until)
					r.Do = func(context.Context, *bot.Bot) error { tc.ids <- chatID; return nil }
					gateRuntimeEnqueue(t, s, r)
				}
			}
		}
		close(release)
		time.Sleep(100 * time.Millisecond)
		synctest.Wait()
		firstFourRaid := func(ids chan int64) int {
			t.Helper()
			if len(ids) < 4 {
				t.Fatalf("got %d attempts, want at least 4", len(ids))
			}
			raid := 0
			for range 4 {
				if <-ids == 1 {
					raid++
				}
			}
			return raid
		}
		if raid := firstFourRaid(deadlineIDs); raid > 1 {
			t.Errorf("raid chat got %d of first 4 deadline attempts, want at most 1", raid)
		}
		if raid := firstFourRaid(interactiveIDs); raid != 2 {
			t.Errorf("raid chat got %d of first 4 interactive attempts, want 2", raid)
		}
	})
}

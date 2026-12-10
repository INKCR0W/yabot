package sender

import (
	"context"
	"errors"
	"math/rand/v2"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-telegram/bot"

	"github.com/INKCR0W/yabot/internal/platform/telegram"
)

const overloadDeadline = 8 * time.Second

// overloadDeps leaves Deadline four workers on the main scheduler.
func overloadDeps(t *testing.T) Deps {
	t.Helper()
	d := gateRuntimeDeps(t)
	d.Workers, d.ReservedDecision = 5, 1
	d.ChatQueue = 256
	return d
}

func overloadRequest(chatID int64, method string, deadline time.Time, latency *atomic.Int64, done func(Result)) Request {
	return Request{
		Class: Deadline, ChatID: chatID, Method: method, Deadline: deadline,
		Do: func(ctx context.Context, _ *bot.Bot) error {
			select {
			case <-time.After(time.Duration(latency.Load())):
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		},
		Done: done,
	}
}

// holdDeadlineWorkers occupies the four Deadline workers and queues one more join request behind them.
func holdDeadlineWorkers(t *testing.T, s *Sender) (release func()) {
	t.Helper()
	gate := make(chan struct{})
	for i := range 5 {
		gateRuntimeEnqueue(t, s, Request{
			Class: Deadline, ChatID: int64(-100 - i), Method: "approveChatJoinRequest", Deadline: time.Now().Add(time.Minute),
			Do: func(ctx context.Context, _ *bot.Bot) error {
				select {
				case <-gate:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			},
			Done: func(Result) {},
		})
		synctest.Wait()
	}
	if got := queuedDepth(s, Deadline); got != 1 {
		t.Fatalf("queued Deadline requests = %d, want 1 behind the busy workers", got)
	}
	return func() { close(gate) }
}

func TestOverloadSteadyLoadIsAdmitted(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := throughputDeps(t)
		// 25 Deadline workers handle 833 round trips a second.
		d.Workers, d.ReservedDeadline, d.ReservedDecision = 26, 24, 1
		d.CapInteractive, d.CapBackground = 1, 1
		s := gateRuntimeStart(t, d)
		defer gateRuntimeStop(t, s)
		var latency atomic.Int64
		latency.Store(int64(throughputRTT))
		var completed, failed atomic.Int64
		done := func(r Result) {
			if r.Dropped == 0 && r.Outcome.Class == telegram.OK {
				completed.Add(1)
			} else {
				failed.Add(1)
			}
		}
		submitted, maxQueued := 0, 0
		enqueue := func() {
			submitted++
			r := overloadRequest(-int64(submitted%1000)-1, "sendChatJoinRequestWebApp", time.Now().Add(overloadDeadline), &latency, done)
			if err := s.Enqueue(r); err != nil {
				t.Fatalf("request %d at %v: %v", submitted, time.Now(), err)
			}
		}
		// 600 a second, first evenly and then in bursts of 60 that queue behind the busy workers.
		for range 600 {
			enqueue()
			time.Sleep(time.Second / 600)
		}
		for range 50 {
			for range 60 {
				enqueue()
			}
			maxQueued = max(maxQueued, queuedDepth(s, Deadline))
			time.Sleep(100 * time.Millisecond)
		}
		time.Sleep(time.Second)
		synctest.Wait()
		if maxQueued == 0 {
			t.Error("bursts never queued, want some backlog")
		}
		if completed.Load() != int64(submitted) || failed.Load() != 0 {
			t.Errorf("completed %d and failed %d of %d", completed.Load(), failed.Load(), submitted)
		}
	})
}

func TestOverloadShedsUntilBacklogClears(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := gateRuntimeStart(t, overloadDeps(t))
		defer gateRuntimeStop(t, s)
		var latency atomic.Int64
		latency.Store(int64(throughputRTT))
		var expired atomic.Int64
		done := func(r Result) {
			if r.Dropped == Expired {
				expired.Add(1)
			}
		}
		id := int64(0)
		enqueue := func() error {
			id++
			return s.Enqueue(overloadRequest(-id, "answerChatJoinRequestQuery", time.Now().Add(overloadDeadline), &latency, done))
		}
		// 50 a second against 133 a second of capacity.
		for range 50 {
			if err := enqueue(); err != nil {
				t.Fatalf("enqueue before overload: %v", err)
			}
			time.Sleep(20 * time.Millisecond)
		}
		// Slow calls cut capacity to 10 a second, as when the CPU saturates.
		latency.Store(int64(400 * time.Millisecond))
		var shedAt time.Duration
		start := time.Now()
		for range 750 {
			err := enqueue()
			if errors.Is(err, ErrWouldMiss) {
				shedAt = time.Since(start)
				break
			}
			if err != nil {
				t.Fatal(err)
			}
			time.Sleep(20 * time.Millisecond)
		}
		if shedAt == 0 {
			t.Fatal("overload never shed a request")
		}
		queued := queuedDepth(s, Deadline)
		if !s.WouldMiss(Deadline, -1, "approveChatJoinRequest", time.Now().Add(overloadDeadline)) {
			t.Error("WouldMiss = false while Enqueue sheds")
		}
		t.Logf("shed after %v with %d queued", shedAt, queued)
		// Ten a second for 8 seconds is 80, but the average call time trails the slowdown: after n slow
		// calls it is 400 - 370×(15/16)^n ms, and with 40 more queued a second and ten calls a second the
		// estimate reaches 8 seconds near 2.5 seconds and 100 queued.
		if queued > 100 {
			t.Errorf("queued = %d when shedding began, want at most 100", queued)
		}
		latency.Store(int64(throughputRTT))
		for queuedDepth(s, Deadline) != 0 {
			time.Sleep(100 * time.Millisecond)
		}
		if s.WouldMiss(Deadline, -1, "approveChatJoinRequest", time.Now().Add(time.Second)) {
			t.Error("WouldMiss = true after the backlog cleared")
		}
		if err := enqueue(); err != nil {
			t.Errorf("enqueue after recovery: %v", err)
		}
		time.Sleep(overloadDeadline)
		synctest.Wait()
		if expired.Load() != 0 {
			t.Errorf("%d admitted requests expired", expired.Load())
		}
	})
}

// timedCall completes one Deadline call to the chat that takes d and then returns err.
func timedCall(t *testing.T, s *Sender, chat int64, method string, d time.Duration, err error) {
	t.Helper()
	r, done := gateRuntimeRequest(Deadline, chat, method, time.Now().Add(time.Minute))
	r.NoRetry = true
	r.Do = func(context.Context, *bot.Bot) error { time.Sleep(d); return err }
	gateRuntimeEnqueue(t, s, r)
	time.Sleep(d)
	synctest.Wait()
	gateRuntimeResult(t, done)
}

func callTime(s *Sender) time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.callTime
}

// holdDeadline occupies n Deadline workers until release.
func holdDeadline(t *testing.T, s *Sender, n int) (release func()) {
	t.Helper()
	gate := make(chan struct{})
	for i := range n {
		r, _ := gateRuntimeRequest(Deadline, int64(-200-i), "approveChatJoinRequest", time.Now().Add(time.Minute))
		r.Do = func(context.Context, *bot.Bot) error { <-gate; return nil }
		gateRuntimeEnqueue(t, s, r)
		synctest.Wait()
	}
	return func() { close(gate) }
}

// The backlog waits for its turns at the average call time spread over the Deadline workers.
func TestOverloadEstimateUsesCallTime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := gateRuntimeStart(t, overloadDeps(t))
		defer gateRuntimeStop(t, s)
		at := func(d time.Duration) time.Time { return time.Now().Add(d) }
		release := holdDeadlineWorkers(t, s)
		if s.WouldMiss(Deadline, -1, "approveChatJoinRequest", at(time.Millisecond)) {
			t.Error("WouldMiss = true before any call returned")
		}
		release()
		synctest.Wait()
		timedCall(t, s, -9, "approveChatJoinRequest", time.Second, nil)
		release = holdDeadlineWorkers(t, s)
		defer release()
		// Calls so far: five instant, then one of a second. Four in flight, one queued: a new chat
		// waits two turns of that average on four workers, then makes its own call.
		avg := callTime(s)
		if want := time.Second / 16; avg != want {
			t.Fatalf("average call time = %v, want %v", avg, want)
		}
		wait := 2*avg/4 + avg
		if !s.WouldMiss(Deadline, -1, "approveChatJoinRequest", at(wait)) {
			t.Error("WouldMiss = false at the turn")
		}
		if s.WouldMiss(Deadline, -1, "approveChatJoinRequest", at(wait+time.Nanosecond)) {
			t.Error("WouldMiss = true after the turn")
		}
	})
}

func TestOverloadIgnoresMessageScheduler(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := gateRuntimeStart(t, overloadDeps(t))
		defer gateRuntimeStop(t, s)
		for i := range 2 {
			timedCall(t, s, int64(i+1), "sendMessage", time.Second, nil)
			time.Sleep(time.Second)
		}
		if got := callTime(s); got != 0 {
			t.Fatalf("average call time after messages = %v, want none", got)
		}
		timedCall(t, s, -9, "approveChatJoinRequest", time.Second, nil)
		release := holdDeadlineWorkers(t, s)
		defer release()
		soon := time.Now().Add(100 * time.Millisecond)
		if !s.WouldMiss(Deadline, -1, "getChat", soon) {
			t.Error("WouldMiss for a query = false behind a join-request backlog")
		}
		for _, method := range []string{"sendMessage", "banChatMember"} {
			if s.WouldMiss(Deadline, 7, method, soon) {
				t.Errorf("WouldMiss for %s = true for a backlog on the other scheduler", method)
			}
			r, done := gateRuntimeRequest(Deadline, 7, method, soon)
			gateRuntimeEnqueue(t, s, r)
			synctest.Wait()
			if got := gateRuntimeResult(t, done); got.Dropped != 0 {
				t.Errorf("%s result = %+v, want it sent", method, got)
			}
		}
	})
}

// Only Deadline requests get the backlog estimate, timed by Deadline calls alone.
func TestOverloadEstimatesOnlyDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := gateRuntimeStart(t, overloadDeps(t))
		defer gateRuntimeStop(t, s)
		r, done := gateRuntimeRequest(Decision, -1, "approveChatJoinRequest", time.Time{})
		r.Do = func(context.Context, *bot.Bot) error { time.Sleep(time.Second); return nil }
		gateRuntimeEnqueue(t, s, r)
		time.Sleep(time.Second)
		synctest.Wait()
		gateRuntimeResult(t, done)
		if got := callTime(s); got != 0 {
			t.Fatalf("average call time after a Decision call = %v, want none", got)
		}
		timedCall(t, s, -9, "approveChatJoinRequest", time.Second, nil)
		release := holdDeadlineWorkers(t, s)
		defer release()
		// Decision's one reserved worker is busy and another waits behind it.
		gate := make(chan struct{})
		defer close(gate)
		for i := range 2 {
			r, _ := gateRuntimeRequest(Decision, int64(-20-i), "approveChatJoinRequest", time.Time{})
			r.Do = func(context.Context, *bot.Bot) error { <-gate; return nil }
			gateRuntimeEnqueue(t, s, r)
			synctest.Wait()
		}
		if s.WouldMiss(Decision, -1, "approveChatJoinRequest", time.Now().Add(time.Millisecond)) {
			t.Error("Decision WouldMiss = true for a backlog; only pauses apply to it")
		}
	})
}

// spikeAfterIdle enqueues n Deadline requests to distinct chats from one goroutine after a single call
// of rtt, with no chance for the sender to dispatch in between. Do takes rtt.
func spikeAfterIdle(t *testing.T, s *Sender, n int, rtt time.Duration) (rejected int, completed *atomic.Int64) {
	t.Helper()
	do := func(context.Context, *bot.Bot) error { time.Sleep(rtt); return nil }
	first, done := gateRuntimeRequest(Deadline, -1, "sendChatJoinRequestWebApp", time.Now().Add(time.Minute))
	first.Do = do
	gateRuntimeEnqueue(t, s, first)
	<-done
	completed = new(atomic.Int64)
	deadline := time.Now().Add(7 * time.Second)
	for i := range n {
		err := s.Enqueue(Request{Class: Deadline, ChatID: -int64(i) - 2, Method: "sendChatJoinRequestWebApp", Deadline: deadline,
			Do: do, Done: func(r Result) {
				if r.Dropped == 0 && r.Outcome.Class == telegram.OK {
					completed.Add(1)
				}
			}})
		switch {
		case errors.Is(err, ErrWouldMiss):
			rejected++
		case err != nil:
			t.Fatalf("request %d: %v", i, err)
		}
	}
	return rejected, completed
}

// 200 requests at once after a quiet spell: 112 workers take them at 30 ms each, well within the deadline.
func TestOverloadSpikeFromNearIdleIsAdmitted(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := gateRuntimeStart(t, throughputDeps(t))
		defer gateRuntimeStop(t, s)
		rejected, completed := spikeAfterIdle(t, s, 200, throughputRTT)
		time.Sleep(time.Second)
		synctest.Wait()
		if rejected != 0 || completed.Load() != 200 {
			t.Errorf("rejected %d, completed %d of 200", rejected, completed.Load())
		}
	})
}

func TestOverloadSpikeFromNearIdleIsAdmittedInRealTime(t *testing.T) {
	s := gateRuntimeStart(t, throughputDeps(t))
	defer gateRuntimeStop(t, s)
	rejected, completed := spikeAfterIdle(t, s, 200, throughputRTT)
	for deadline := time.Now().Add(7 * time.Second); completed.Load() < 200 && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
	}
	if rejected != 0 || completed.Load() != 200 {
		t.Errorf("rejected %d, completed %d of 200", rejected, completed.Load())
	}
}

var errRateLimited = &bot.TooManyRequestsError{RetryAfter: 3}

// The queue does not drain during a pause, so the pause and the turn add up.
func TestOverloadPauseAndBacklogAdd(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := gateRuntimeStart(t, overloadDeps(t))
		defer gateRuntimeStop(t, s)
		const chat = -1
		timedCall(t, s, chat, "approveChatJoinRequest", time.Second, errRateLimited)
		release := holdDeadlineWorkers(t, s)
		defer release()
		// A 3-second pause, two turns of a second on four workers and the call itself: 4.5 seconds.
		if !s.WouldMiss(Deadline, chat, "approveChatJoinRequest", time.Now().Add(4250*time.Millisecond)) {
			t.Error("WouldMiss = false for a deadline after the pause but before the turn that follows it")
		}
		if s.WouldMiss(Deadline, chat, "approveChatJoinRequest", time.Now().Add(4750*time.Millisecond)) {
			t.Error("WouldMiss = true for a deadline after the pause and the turn")
		}
	})
}

// pauseJoinRequests times one Deadline query at a second, then pauses join requests for pause with a
// call of a second, so the average call time is a second.
func pauseJoinRequests(t *testing.T, s *Sender, pause int) {
	t.Helper()
	timedCall(t, s, -50, "getChat", time.Second, nil)
	timedCall(t, s, 0, "approveChatJoinRequest", time.Second, &bot.TooManyRequestsError{RetryAfter: pause})
}

// A join-request pause leaves the four workers free, but they cannot drain the queue.
func TestOverloadClassPauseShedsBehindQueue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := gateRuntimeStart(t, overloadDeps(t))
		defer gateRuntimeStop(t, s)
		pauseJoinRequests(t, s, 3)
		admitted := 0
		for i := range 20 {
			r, _ := gateRuntimeRequest(Deadline, int64(-100-i), "approveChatJoinRequest", time.Now().Add(6*time.Second))
			switch err := s.Enqueue(r); {
			case err == nil:
				admitted++
			case !errors.Is(err, ErrWouldMiss):
				t.Fatal(err)
			}
		}
		// The first four fit the free workers. With k queued, the next waits the 3-second pause, k+1 turns
		// of a second on four workers and its own call of a second, under 6 seconds while k+1 < 8: three more.
		if admitted != 7 {
			t.Errorf("admitted %d during the pause, want 7", admitted)
		}
	})
}

// Free workers the queue cannot use do not hide a deep backlog.
func TestOverloadFreeWorkersDoNotHideBacklog(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := gateRuntimeStart(t, overloadDeps(t))
		defer gateRuntimeStop(t, s)
		pauseJoinRequests(t, s, 3)
		for i := range 300 {
			r, _ := gateRuntimeRequest(Deadline, int64(-100-i), "approveChatJoinRequest", time.Now().Add(2*time.Minute))
			gateRuntimeEnqueue(t, s, r)
		}
		// Every worker is free, but 300 turns of a second on four workers take 75 seconds after the pause.
		if !s.WouldMiss(Deadline, -1, "approveChatJoinRequest", time.Now().Add(30*time.Second)) {
			t.Error("WouldMiss = false with free workers behind a deep paused queue")
		}
	})
}

// A pause longer than any sample window keeps shedding until it ends.
func TestOverloadLongPauseKeepsShedding(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := gateRuntimeStart(t, overloadDeps(t))
		defer gateRuntimeStop(t, s)
		pauseJoinRequests(t, s, 6)
		for i := range 200 {
			r, _ := gateRuntimeRequest(Deadline, int64(-100-i), "approveChatJoinRequest", time.Now().Add(2*time.Minute))
			gateRuntimeEnqueue(t, s, r)
		}
		time.Sleep(4 * time.Second)
		// Two seconds of pause are left, then 200 turns of a second on four workers.
		if !s.WouldMiss(Deadline, -1, "approveChatJoinRequest", time.Now().Add(8*time.Second)) {
			t.Error("WouldMiss = false four seconds into a six-second pause")
		}
	})
}

// Workers reserved for another class are no room for Deadline requests.
func TestOverloadRoomFollowsClassQuota(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := overloadDeps(t)
		d.Workers, d.ReservedDecision = 7, 3
		s := gateRuntimeStart(t, d)
		defer gateRuntimeStop(t, s)
		timedCall(t, s, -9, "approveChatJoinRequest", time.Second, nil)
		release := holdDeadlineWorkers(t, s)
		defer release()
		r, _ := gateRuntimeRequest(Deadline, -2, "approveChatJoinRequest", time.Now().Add(time.Minute))
		gateRuntimeEnqueue(t, s, r)
		// Two queued beside three free Decision workers: a new chat waits three turns of a second on four
		// workers and its own call.
		if !s.WouldMiss(Deadline, -1, "approveChatJoinRequest", time.Now().Add(700*time.Millisecond)) {
			t.Error("WouldMiss = false although no free worker may take a Deadline request")
		}
	})
}

// Slow calls of other classes hold shared workers, leaving Deadline fewer to drain its queue.
func TestOverloadOtherClassesReduceSlots(t *testing.T) {
	for _, tc := range []struct {
		name  string
		other bool
		miss  bool
	}{{"alone", false, false}, {"beside slow calls", true, true}} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := gateRuntimeStart(t, overloadDeps(t))
				defer gateRuntimeStop(t, s)
				timedCall(t, s, -9, "approveChatJoinRequest", time.Second, nil)
				gate := make(chan struct{})
				defer close(gate)
				if tc.other {
					for _, class := range []Class{Interactive, Background} {
						r, _ := gateRuntimeRequest(class, -30, "getChat", time.Now().Add(time.Minute))
						r.Do = func(context.Context, *bot.Bot) error { <-gate; return nil }
						gateRuntimeEnqueue(t, s, r)
						synctest.Wait()
					}
				}
				// Deadline holds the shared workers left and queues two more.
				for i := range 6 {
					r, _ := gateRuntimeRequest(Deadline, int64(-100-i), "approveChatJoinRequest", time.Now().Add(time.Minute))
					r.Do = func(context.Context, *bot.Bot) error { <-gate; return nil }
					gateRuntimeEnqueue(t, s, r)
					synctest.Wait()
				}
				// A new chat waits three turns of a second, 0.75 s on four workers or 1.5 s on two, then calls for a second.
				if got := s.WouldMiss(Deadline, -1, "approveChatJoinRequest", time.Now().Add(2*time.Second)); got != tc.miss {
					t.Errorf("WouldMiss = %t, want %t", got, tc.miss)
				}
			})
		})
	}
}

// As many waiting as free workers is already a backlog.
func TestOverloadQueueAsLongAsFreeWorkers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := gateRuntimeStart(t, overloadDeps(t))
		defer gateRuntimeStop(t, s)
		const paused = -9
		timedCall(t, s, paused, "approveChatJoinRequest", time.Second, errRateLimited)
		release := holdDeadline(t, s, 3)
		defer release()
		r, _ := gateRuntimeRequest(Deadline, paused, "approveChatJoinRequest", time.Now().Add(time.Minute))
		gateRuntimeEnqueue(t, s, r)
		// One waits for one free worker; a new chat waits one turn of a second on four workers and its call.
		if !s.WouldMiss(Deadline, -1, "approveChatJoinRequest", time.Now().Add(200*time.Millisecond)) {
			t.Error("WouldMiss = false with as many queued as free workers")
		}
	})
}

// A worker still delivering its result is not free yet.
func TestOverloadRoomCountsDeliveringWorkers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := gateRuntimeStart(t, overloadDeps(t))
		defer gateRuntimeStop(t, s)
		delivering := make(chan struct{})
		defer close(delivering)
		for i := range 4 {
			r, _ := gateRuntimeRequest(Deadline, int64(-100-i), "approveChatJoinRequest", time.Now().Add(time.Minute))
			r.Do = func(context.Context, *bot.Bot) error { time.Sleep(time.Second); return nil }
			r.Done = func(Result) { <-delivering }
			gateRuntimeEnqueue(t, s, r)
			synctest.Wait()
		}
		time.Sleep(time.Second)
		synctest.Wait()
		// Four workers hold results and the fifth holds a call: the pool is full, not the Deadline quota.
		release := holdDeadline(t, s, 1)
		defer release()
		for i := range 2 {
			r, _ := gateRuntimeRequest(Deadline, int64(-110-i), "approveChatJoinRequest", time.Now().Add(time.Minute))
			gateRuntimeEnqueue(t, s, r)
		}
		// A new chat waits three turns of a second on the one worker it has, then its call.
		if !s.WouldMiss(Deadline, -1, "approveChatJoinRequest", time.Now().Add(2*time.Second)) {
			t.Error("WouldMiss = false with the pool full of workers delivering results")
		}
	})
}

// Every call that went out and came back counts, whatever its outcome; one dropped before its call does not.
func TestOverloadCallTimeCountsReturnedCalls(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := gateRuntimeStart(t, overloadDeps(t))
		defer gateRuntimeStop(t, s)
		timedCall(t, s, -9, "approveChatJoinRequest", time.Second, errRateLimited)
		if got := callTime(s); got != time.Second {
			t.Fatalf("average after a 429 = %v, want 1s", got)
		}
		timeout, done := gateRuntimeRequest(Deadline, -8, "approveChatJoinRequest", time.Now().Add(100*time.Millisecond))
		timeout.NoRetry = true
		timeout.Do = func(ctx context.Context, _ *bot.Bot) error { <-ctx.Done(); return ctx.Err() }
		gateRuntimeEnqueue(t, s, timeout)
		time.Sleep(200 * time.Millisecond)
		synctest.Wait()
		gateRuntimeResult(t, done)
		want := time.Second + (100*time.Millisecond-time.Second)/16
		if got := callTime(s); got != want {
			t.Fatalf("average after a timeout = %v, want %v", got, want)
		}
		s.mu.Lock()
		s.beforeAttempt = func(*item) { time.Sleep(200 * time.Millisecond) }
		s.mu.Unlock()
		dropped, done := gateRuntimeRequest(Deadline, -7, "approveChatJoinRequest", time.Now().Add(100*time.Millisecond))
		gateRuntimeEnqueue(t, s, dropped)
		time.Sleep(300 * time.Millisecond)
		synctest.Wait()
		if got := gateRuntimeResult(t, done); got.Dropped != Expired || got.Attempts != 0 {
			t.Fatalf("result = %+v, want expiry before the call", got)
		}
		if got := callTime(s); got != want {
			t.Fatalf("average after a drop before the call = %v, want %v", got, want)
		}
		// Time in the queue is not call time: this call waits out the rest of the pause, then takes a second.
		s.mu.Lock()
		s.beforeAttempt = nil
		s.mu.Unlock()
		queued, done := gateRuntimeRequest(Deadline, -9, "approveChatJoinRequest", time.Now().Add(time.Minute))
		queued.Do = func(context.Context, *bot.Bot) error { time.Sleep(time.Second); return nil }
		gateRuntimeEnqueue(t, s, queued)
		time.Sleep(4 * time.Second)
		synctest.Wait()
		gateRuntimeResult(t, done)
		if got, want := callTime(s), want+(time.Second-want)/16; got != want {
			t.Errorf("average after a call that waited in the queue = %v, want %v", got, want)
		}
	})
}

// A request that waits out a 429 pause is timed from its new dispatch, not its first.
func TestOverloadCallTimeRestartsOnRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := overloadDeps(t)
		d.MaxRetries = 1
		s := gateRuntimeStart(t, d)
		defer gateRuntimeStop(t, s)
		r, done := gateRuntimeRequest(Deadline, -9, "approveChatJoinRequest", time.Now().Add(time.Minute))
		var attempts atomic.Int32
		r.Do = func(context.Context, *bot.Bot) error {
			time.Sleep(100 * time.Millisecond)
			if attempts.Add(1) == 1 {
				return &bot.TooManyRequestsError{RetryAfter: 2}
			}
			return nil
		}
		gateRuntimeEnqueue(t, s, r)
		time.Sleep(3 * time.Second)
		synctest.Wait()
		if got := gateRuntimeResult(t, done); got.Attempts != 2 || got.Outcome.Class != telegram.OK {
			t.Fatalf("result = %+v, want success on the retry", got)
		}
		if got := callTime(s); got != 100*time.Millisecond {
			t.Errorf("average call time = %v, want 100ms for two calls of 100ms", got)
		}
	})
}

// A chat with requests queued waits for them too: with two queued and one other chat active, its next
// request takes six turns.
func TestOverloadTurnsCountChatQueue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := gateRuntimeStart(t, overloadDeps(t))
		defer gateRuntimeStop(t, s)
		timedCall(t, s, -9, "approveChatJoinRequest", time.Second, nil)
		release := holdDeadlineWorkers(t, s)
		defer release()
		for range 2 {
			r, _ := gateRuntimeRequest(Deadline, -1, "approveChatJoinRequest", time.Now().Add(time.Minute))
			gateRuntimeEnqueue(t, s, r)
		}
		// Six turns of a second on four workers, then its own call: 2.5 s.
		at := func(d time.Duration) time.Time { return time.Now().Add(d) }
		if !s.WouldMiss(Deadline, -1, "approveChatJoinRequest", at(2500*time.Millisecond)) {
			t.Error("WouldMiss = false at the chat's turn")
		}
		if s.WouldMiss(Deadline, -1, "approveChatJoinRequest", at(2500*time.Millisecond+time.Nanosecond)) {
			t.Error("WouldMiss = true after the chat's turn")
		}
	})
}

// A chat paused by its own 429 still waits for its own backlog once the pause ends.
func TestOverloadPausedChatCountsOwnBacklog(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := gateRuntimeStart(t, overloadDeps(t))
		defer gateRuntimeStop(t, s)
		timedCall(t, s, -1, "approveChatJoinRequest", time.Second, errRateLimited)
		for range 20 {
			r, _ := gateRuntimeRequest(Deadline, -1, "approveChatJoinRequest", time.Now().Add(time.Minute))
			gateRuntimeEnqueue(t, s, r)
		}
		synctest.Wait()
		// The 3 s pause, 21 turns of a second on four workers and its own call: about 9.25 s.
		deadline := time.Now().Add(6 * time.Second)
		if !s.WouldMiss(Deadline, -1, "approveChatJoinRequest", deadline) {
			t.Error("WouldMiss = false for the paused chat behind its own backlog")
		}
		// Another chat is not paused and its turn comes at once.
		if s.WouldMiss(Deadline, -2, "approveChatJoinRequest", deadline) {
			t.Error("WouldMiss = true for a chat with neither pause nor backlog")
		}
	})
}

// An expired raid weight no longer stretches the chat's turn, even before any dispatch drops it.
func TestOverloadTurnsDropExpiredWeights(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := gateRuntimeStart(t, overloadDeps(t))
		defer gateRuntimeStop(t, s)
		timedCall(t, s, -9, "approveChatJoinRequest", time.Second, nil)
		const raided, other = -1, -2
		s.SetChatWeight(raided, .25, time.Now().Add(time.Second))
		release := holdDeadlineWorkers(t, s)
		defer release()
		for _, chat := range []int64{raided, other} {
			r, _ := gateRuntimeRequest(Deadline, chat, "approveChatJoinRequest", time.Now().Add(time.Minute))
			gateRuntimeEnqueue(t, s, r)
		}
		time.Sleep(time.Second)
		// Weight 1 again: the raided chat's next request waits two turns of three chats, 1.5 s on four
		// workers, and a second for its call; at weight 0.25 it would wait 5.5 s.
		if s.WouldMiss(Deadline, raided, "approveChatJoinRequest", time.Now().Add(3*time.Second)) {
			t.Error("WouldMiss = true with the expired weight still applied")
		}
	})
}

// With workers free a new request goes out at once, however slow the last call was.
func TestOverloadLightTrafficIsAdmitted(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := gateRuntimeStart(t, overloadDeps(t))
		defer gateRuntimeStop(t, s)
		timedCall(t, s, -1, "approveChatJoinRequest", 5*time.Second, nil)
		deadline := time.Now().Add(500 * time.Millisecond)
		if s.WouldMiss(Deadline, -2, "approveChatJoinRequest", deadline) {
			t.Fatal("WouldMiss = true with an idle worker and nothing queued")
		}
		r, done := gateRuntimeRequest(Deadline, -2, "approveChatJoinRequest", deadline)
		gateRuntimeEnqueue(t, s, r)
		synctest.Wait()
		if got := gateRuntimeResult(t, done); got.Dropped != 0 || got.Outcome.Class != telegram.OK {
			t.Errorf("result = %+v, want it sent", got)
		}
	})
}

// A raided chat fills its own queue; another chat still gets its turn in time.
func TestOverloadRaidedChatDoesNotShedOtherChats(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := gateRuntimeStart(t, overloadDeps(t))
		defer gateRuntimeStop(t, s)
		// Four workers at 200 ms each complete 20 a second.
		var latency atomic.Int64
		latency.Store(int64(200 * time.Millisecond))
		const raided, other = -1, -2
		var raidShed, raidBusy int
		for range 600 {
			err := s.Enqueue(overloadRequest(raided, "approveChatJoinRequest", time.Now().Add(overloadDeadline), &latency, func(Result) {}))
			switch {
			case errors.Is(err, ErrWouldMiss):
				raidShed++
			case errors.Is(err, ErrBusy):
				raidBusy++
			case err != nil:
				t.Fatal(err)
			}
			time.Sleep(5 * time.Millisecond)
		}
		if raidShed == 0 {
			t.Fatalf("the raided chat shed nothing (busy=%d), want its own backlog to reach the deadline", raidBusy)
		}
		queued := queuedDepth(s, Deadline)
		deadline := time.Now().Add(time.Second)
		// The other chat's third request waits behind its own two only: six turns at 20 a second.
		done := make(chan Result, 3)
		for i := range 3 {
			if s.WouldMiss(Deadline, other, "approveChatJoinRequest", deadline) {
				t.Fatalf("WouldMiss for another chat with %d queued = true beside %d queued for the raided chat", i, queued)
			}
			gateRuntimeEnqueue(t, s, overloadRequest(other, "approveChatJoinRequest", deadline, &latency, func(r Result) { done <- r }))
		}
		time.Sleep(time.Until(deadline))
		synctest.Wait()
		for range 3 {
			if r := gateRuntimeResult(t, done); r.Dropped != 0 || r.Outcome.Class != telegram.OK {
				t.Errorf("other chat result = %+v, want it sent before its deadline", r)
			}
		}
		t.Logf("raided chat: %d queued, %d shed, %d busy", queued, raidShed, raidBusy)
	})
}

type overloadStats struct {
	admitted, wouldMiss, missed, expired, completed int
	p50, p99                                        time.Duration
}

// runOverload sends join requests at 90 a second for 30 seconds to the 13 Deadline workers. Each call
// takes rtt × max(1, n/1.8) for n in flight, as on a saturated CPU, with rtt uniform in 15–45 ms from a
// fixed seed, so about 60 a second complete. shed=false keeps the backlog term at zero.
func runOverload(t *testing.T, shed bool) overloadStats {
	var stats overloadStats
	synctest.Test(t, func(t *testing.T) {
		d := throughputDeps(t)
		d.Workers, d.ReservedDeadline, d.ReservedDecision = 14, 12, 1
		d.CapInteractive, d.CapBackground = 1, 1
		s := gateRuntimeStart(t, d)
		defer gateRuntimeStop(t, s)
		var inflight, missed, expired atomic.Int64
		delays := make(chan time.Duration, 3000)
		rng := rand.New(rand.NewPCG(1, 2))
		start := time.Now()
		for i := range 2700 {
			at := start.Add(time.Duration(i) * time.Second / 90)
			time.Sleep(time.Until(at))
			if !shed {
				// A nanosecond average keeps the backlog term at zero.
				s.mu.Lock()
				s.callTime = 1
				s.mu.Unlock()
			}
			rtt := 15*time.Millisecond + time.Duration(rng.Int64N(int64(30*time.Millisecond)+1))
			err := s.Enqueue(Request{
				Class: Deadline, ChatID: -int64(i) - 1, Method: "sendChatJoinRequestWebApp", Deadline: at.Add(overloadDeadline),
				Do: func(ctx context.Context, _ *bot.Bot) error {
					n := inflight.Add(1)
					defer inflight.Add(-1)
					select {
					case <-time.After(time.Duration(float64(rtt) * max(1, float64(n)/1.8))):
						return nil
					case <-ctx.Done():
						return ctx.Err()
					}
				},
				Done: func(r Result) {
					if r.Dropped == 0 && r.Outcome.Class == telegram.OK {
						delays <- time.Since(at)
					} else {
						missed.Add(1)
						if r.Dropped == Expired {
							expired.Add(1)
						}
					}
				},
			})
			switch {
			case err == nil:
				stats.admitted++
			case errors.Is(err, ErrWouldMiss):
				stats.wouldMiss++
			default:
				t.Fatal(err)
			}
		}
		time.Sleep(overloadDeadline + time.Second)
		synctest.Wait()
		stats.missed, stats.expired = int(missed.Load()), int(expired.Load())
		var all []time.Duration
		for len(delays) > 0 {
			all = append(all, <-delays)
		}
		stats.completed = len(all)
		slices.Sort(all)
		if len(all) > 0 {
			stats.p50, stats.p99 = all[len(all)/2], all[(99*len(all)+99)/100-1]
		}
	})
	return stats
}

func TestOverloadSimulation(t *testing.T) {
	with := runOverload(t, true)
	without := runOverload(t, false)
	for _, run := range []struct {
		name  string
		stats overloadStats
	}{{"with estimate", with}, {"without estimate", without}} {
		st := run.stats
		t.Logf("%s: admitted=%d would_miss=%d missed after admission=%d (expired in queue %d) completed=%d p50=%v p99=%v",
			run.name, st.admitted, st.wouldMiss, st.missed, st.expired, st.completed, st.p50, st.p99)
	}
	// With jittered calls, some admitted requests still run out of time in their call, and those calls,
	// cut at the deadline, pull the average down. This seed misses 104 of 2283 admitted (4.6%), and five
	// other seeds 1.6–5.6%. The bound is set from those measurements with a clear margin, still far below the
	// run without the estimate.
	bound := with.admitted / 10
	if with.p99 >= overloadDeadline || with.missed > bound || with.wouldMiss == 0 {
		t.Errorf("with the estimate: p99=%v missed=%d (expired %d) of %d admitted, shed=%d; want p99 within %v, at most %d missed and some shed",
			with.p99, with.missed, with.expired, with.admitted, with.wouldMiss, overloadDeadline, bound)
	}
	if without.missed*4 < without.admitted {
		t.Errorf("without the estimate: missed=%d of %d admitted, want at least a quarter", without.missed, without.admitted)
	}
}

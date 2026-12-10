package sender

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-telegram/bot"

	"github.com/INKCR0W/yabot/internal/platform/telegram"
)

const throughputRTT = 30 * time.Millisecond

// throughputDeps matches the default configuration.
func throughputDeps(t *testing.T) Deps {
	t.Helper()
	d := gateRuntimeDeps(t)
	d.Workers, d.ReservedDeadline, d.ReservedDecision = 128, 32, 16
	d.CapInteractive, d.CapBackground = 32, 32
	d.MessageRPS, d.MessageBurst, d.MessageWorkers = 30, 10, 32
	d.ClassWeights = [4]int{8, 4, 2, 1}
	d.ChatQueue, d.MaxRetries = 256, 4
	return d
}

// startLog records the time of every Do call.
type startLog struct {
	mu    sync.Mutex
	times []time.Time
}

func (l *startLog) add() {
	l.mu.Lock()
	l.times = append(l.times, time.Now())
	l.mu.Unlock()
}

func (l *startLog) snapshot() []time.Time {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]time.Time(nil), l.times...)
}

// throughputRequest sleeps for one round trip and counts completions.
func throughputRequest(class Class, chatID int64, method string, deadline time.Time, starts *startLog, completed *atomic.Int64) Request {
	return Request{
		Class: class, ChatID: chatID, Method: method, Deadline: deadline,
		Do: func(ctx context.Context, _ *bot.Bot) error {
			if starts != nil {
				starts.add()
			}
			select {
			case <-time.After(throughputRTT):
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		},
		Done: func(r Result) {
			if completed != nil && r.Dropped == 0 && r.Outcome.Class == telegram.OK {
				completed.Add(1)
			}
		},
	}
}

func hangingRequest(class Class, chatID int64, method string, deadline time.Time) Request {
	return Request{
		Class: class, ChatID: chatID, Method: method, Deadline: deadline,
		Do: func(ctx context.Context, _ *bot.Bot) error {
			<-ctx.Done()
			return ctx.Err()
		},
		Done: func(Result) {},
	}
}

func TestThroughputNonMessageRequestsUseAllWorkers(t *testing.T) {
	for _, tc := range []struct {
		class  Class
		method string
		min    int64
	}{
		// Workers available to each class, at one round trip per call: 96/0.03 and 32/0.03.
		{Decision, "approveChatJoinRequest", 3000},
		{Background, "getChat", 1000},
	} {
		t.Run(tc.class.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := gateRuntimeStart(t, throughputDeps(t))
				defer gateRuntimeStop(t, s)
				var completed atomic.Int64
				// Rate-limited admin writes in the same class and chats must not slow these down.
				for i := range 1000 {
					gateRuntimeEnqueue(t, s, throughputRequest(tc.class, -int64(i%400)-1, "banChatMember", time.Time{}, nil, nil))
				}
				for i := range 8000 {
					gateRuntimeEnqueue(t, s, throughputRequest(tc.class, -int64(i%400)-1, tc.method, time.Time{}, nil, &completed))
				}
				time.Sleep(time.Second)
				synctest.Wait()
				got := completed.Load()
				t.Logf("%s %s completions in one second: %d", tc.class, tc.method, got)
				if got < tc.min {
					t.Fatalf("completions in one second = %d, want at least %d", got, tc.min)
				}
			})
		})
	}
}

func TestThroughputMessagesShareOneRate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := throughputDeps(t)
		s := gateRuntimeStart(t, d)
		defer gateRuntimeStop(t, s)
		var messages startLog
		var others atomic.Int64
		methods := []string{"sendMessage", "editMessageText", "copyMessage", "forwardMessage"}
		for i := range 400 {
			// Private chats keep the per-chat limit out of the way.
			r := throughputRequest(Decision, int64(i)+1, methods[i%len(methods)], time.Time{}, &messages, nil)
			gateRuntimeEnqueue(t, s, r)
		}
		for i := range 2000 {
			gateRuntimeEnqueue(t, s, throughputRequest(Decision, -int64(i%200)-1, "getChatMember", time.Time{}, nil, &others))
		}
		time.Sleep(3 * time.Second)
		synctest.Wait()

		starts := messages.snapshot()
		checkModelRuntimeRate(t, d.MessageRPS, d.MessageBurst, starts)
		if got, want := len(starts), d.MessageBurst+3*int(d.MessageRPS)-1; got < want {
			t.Errorf("message starts in 3s = %d, want at least %d", got, want)
		}
		if got := others.Load(); got != 2000 {
			t.Errorf("other requests completed = %d, want all 2000 despite the message backlog", got)
		}
	})
}

func TestThroughputAdminWritesShareMessageRate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := throughputDeps(t)
		s := gateRuntimeStart(t, d)
		defer gateRuntimeStop(t, s)
		start := time.Now()
		var bans startLog
		for i := range 1000 {
			gateRuntimeEnqueue(t, s, throughputRequest(Interactive, -int64(i)-1, "banChatMember", start.Add(time.Minute), &bans, nil))
		}
		time.Sleep(3 * time.Second)
		synctest.Wait()

		starts := bans.snapshot()
		checkModelRuntimeRate(t, d.MessageRPS, d.MessageBurst, starts)
		var firstSecond int
		for _, at := range starts {
			if at.Before(start.Add(time.Second)) {
				firstSecond++
			}
		}
		if limit := int(d.MessageRPS) + d.MessageBurst; firstSecond > limit {
			t.Errorf("bans started in the first second = %d, want at most %d", firstSecond, limit)
		}
		if got, want := len(starts), d.MessageBurst+3*int(d.MessageRPS)-1; got < want {
			t.Errorf("bans started in 3s = %d, want at least %d", got, want)
		}
	})
}

// A button answer skips the admin-write backlog and goes out at once.
func TestThroughputCallbackAnswerSkipsAdminWriteBacklog(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := gateRuntimeStart(t, throughputDeps(t))
		defer gateRuntimeStop(t, s)
		start := time.Now()
		for i := range 1000 {
			gateRuntimeEnqueue(t, s, throughputRequest(Interactive, -int64(i)-1, "banChatMember", start.Add(time.Minute), nil, nil))
		}
		time.Sleep(time.Second)
		synctest.Wait()
		var answers startLog
		var completed atomic.Int64
		sentAt := time.Now()
		for i := range 20 {
			gateRuntimeEnqueue(t, s, throughputRequest(Interactive, -int64(i)-1, "answerCallbackQuery", sentAt.Add(5*time.Second), &answers, &completed))
		}
		synctest.Wait()
		for _, at := range answers.snapshot() {
			if !at.Equal(sentAt) {
				t.Fatalf("button answer started %v after enqueue, want at once", at.Sub(sentAt))
			}
		}
		time.Sleep(throughputRTT)
		synctest.Wait()
		if got := completed.Load(); got != 20 {
			t.Errorf("button answers completed = %d, want 20", got)
		}
	})
}

// Admin writes spend global message tokens but not a chat's message bucket.
func TestThroughputAdminWritesSkipChatMessageBucket(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := gateRuntimeStart(t, throughputDeps(t))
		defer gateRuntimeStop(t, s)
		const chat = -42
		var completed atomic.Int64
		for _, method := range []string{"banChatMember", "unbanChatMember", "deleteMessage", "restrictChatMember"} {
			for range 5 {
				gateRuntimeEnqueue(t, s, throughputRequest(Decision, chat, method, time.Time{}, nil, &completed))
			}
		}
		gateRuntimeEnqueue(t, s, throughputRequest(Decision, chat, "sendMessage", time.Time{}, nil, &completed))
		time.Sleep(time.Second)
		synctest.Wait()
		if got := completed.Load(); got != 21 {
			t.Fatalf("requests to one group completed in 1s = %d, want 21", got)
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if got := len(s.chatBuckets.entries); got != 1 {
			t.Errorf("chat message buckets = %d, want only the one sendMessage created", got)
		}
	})
}

func TestThroughputWorkerQuotas(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := gateRuntimeStart(t, throughputDeps(t))
		defer gateRuntimeStop(t, s)
		far := time.Now().Add(time.Minute)
		busy := func() [Background + 1]int {
			synctest.Wait()
			s.mu.Lock()
			defer s.mu.Unlock()
			return s.others.quota.busy
		}
		add := func(class Class) {
			for i := range 200 {
				gateRuntimeEnqueue(t, s, hangingRequest(class, int64(i)+1, "getChat", far))
			}
		}
		add(Background)
		add(Interactive)
		if got := busy(); got[Background] != 32 || got[Interactive] != 32 {
			t.Fatalf("busy = %v, want both capped at 32", got)
		}
		add(Deadline)
		if got := busy(); got[Deadline] != 48 {
			t.Fatalf("busy = %v, want Deadline to take its 32 reserved and the 16 shared workers left", got)
		}
		add(Decision)
		if got := busy(); got[Decision] != 16 || got[Deadline]+got[Decision]+got[Interactive]+got[Background] != 128 {
			t.Fatalf("busy = %v, want Decision on its 16 reserved workers and all 128 busy", got)
		}
	})
}

func TestThroughputDeadlineNotStarvedBySlowRequests(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := gateRuntimeStart(t, throughputDeps(t))
		defer gateRuntimeStop(t, s)
		start := time.Now()
		for i := range 1000 {
			gateRuntimeEnqueue(t, s, hangingRequest(Background, -int64(i%250)-1, "getChat", time.Time{}))
			gateRuntimeEnqueue(t, s, hangingRequest(Interactive, -int64(i%250)-1, "getChatMember", start.Add(time.Minute)))
		}
		synctest.Wait()
		var completed atomic.Int64
		for i := range 300 {
			r := throughputRequest(Deadline, -int64(i)-1, "approveChatJoinRequest", start.Add(time.Second), nil, &completed)
			gateRuntimeEnqueue(t, s, r)
		}
		time.Sleep(time.Second - time.Nanosecond)
		synctest.Wait()
		if got := completed.Load(); got != 300 {
			t.Fatalf("Deadline requests completed before their deadline = %d, want 300", got)
		}
	})
}

func TestWouldMissNonMessageBacklogDrainsAtWorkerSpeed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := gateRuntimeStart(t, throughputDeps(t))
		defer gateRuntimeStop(t, s)
		// One returned call sets the average call time.
		gateRuntimeEnqueue(t, s, throughputRequest(Deadline, -1, "approveChatJoinRequest", time.Now().Add(time.Minute), nil, nil))
		time.Sleep(throughputRTT)
		synctest.Wait()
		start := time.Now()
		for i := range 1000 {
			gateRuntimeEnqueue(t, s, throughputRequest(Deadline, -int64(i)-1, "approveChatJoinRequest", start.Add(time.Minute), nil, nil))
		}
		// The workers are full, so the estimate applies: about 900 turns of 30 ms on the Deadline workers.
		synctest.Wait()
		deadline := start.Add(time.Second)
		if s.WouldMiss(Deadline, -5000, "approveChatJoinRequest", deadline) {
			t.Fatal("WouldMiss reported a miss for a backlog that drains in time")
		}
		var completed atomic.Int64
		if err := s.Enqueue(throughputRequest(Deadline, -5000, "approveChatJoinRequest", deadline, nil, &completed)); err != nil {
			t.Fatalf("Enqueue = %v, want admission", err)
		}
		time.Sleep(time.Until(deadline) - time.Nanosecond)
		synctest.Wait()
		if completed.Load() != 1 {
			t.Fatal("admitted request did not complete before its deadline")
		}
	})
}

func TestWouldMissReportsPauseLongerThanDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := gateRuntimeStart(t, throughputDeps(t))
		defer gateRuntimeStop(t, s)
		trigger, done := gateRuntimeRequest(Decision, 0, "approveChatJoinRequest", time.Time{})
		trigger.Do = func(context.Context, *bot.Bot) error { return &bot.TooManyRequestsError{RetryAfter: 5} }
		trigger.NoRetry = true
		gateRuntimeEnqueue(t, s, trigger)
		synctest.Wait()
		gateRuntimeResult(t, done)
		now := time.Now()
		if !s.WouldMiss(Deadline, -1, "approveChatJoinRequest", now.Add(2*time.Second)) {
			t.Error("WouldMiss ignored a join-request pause longer than the deadline")
		}
		if err := s.Enqueue(hangingRequest(Deadline, -1, "approveChatJoinRequest", now.Add(2*time.Second))); !errors.Is(err, ErrWouldMiss) {
			t.Errorf("Enqueue during pause = %v, want ErrWouldMiss", err)
		}
		if s.WouldMiss(Deadline, -1, "approveChatJoinRequest", now.Add(6*time.Second)) {
			t.Error("WouldMiss reported a miss for a deadline after the pause")
		}
		message := hangingRequest(Deadline, 1, "sendMessage", now.Add(time.Second))
		if err := s.Enqueue(message); err != nil {
			t.Errorf("Enqueue of an unpaused method = %v, want admission", err)
		}
	})
}

// A message the backlog delays past its deadline is admitted and expires in the queue.
func TestWouldMissIgnoresMessageBacklog(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := throughputDeps(t)
		s := gateRuntimeStart(t, d)
		defer gateRuntimeStop(t, s)
		start := time.Now()
		// The burst sends 10 at once and leaves 60 queued, which take two seconds at 30/s.
		for i := range 70 {
			gateRuntimeEnqueue(t, s, throughputRequest(Deadline, int64(i)+1, "sendMessage", start.Add(time.Minute), nil, nil))
		}
		synctest.Wait()
		late := make(chan Result, 1)
		r := throughputRequest(Deadline, 1000, "sendMessage", start.Add(time.Second), nil, nil)
		r.Done = func(res Result) { late <- res }
		if err := s.Enqueue(r); err != nil {
			t.Fatalf("Enqueue behind 60 messages with a 1s deadline = %v, want admission", err)
		}
		var completed atomic.Int64
		deadline := start.Add(2500 * time.Millisecond)
		if err := s.Enqueue(throughputRequest(Deadline, 1001, "sendMessage", deadline, nil, &completed)); err != nil {
			t.Fatalf("Enqueue behind 60 messages with a 2.5s deadline = %v, want admission", err)
		}
		time.Sleep(time.Until(deadline) - time.Nanosecond)
		synctest.Wait()
		if got := gateRuntimeResult(t, late); got.Dropped != Expired || got.Attempts != 0 {
			t.Errorf("message with a 1s deadline = %+v, want it expired in the queue", got)
		}
		if completed.Load() != 1 {
			t.Fatal("admitted message did not complete before its deadline")
		}
	})
}

// Many private chats with one message each must not get a later private message rejected at admission.
func TestWouldMissDoesNotRejectBehindManyPrivateChats(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := gateRuntimeStart(t, throughputDeps(t))
		defer gateRuntimeStop(t, s)
		start := time.Now()
		const target = int64(1)
		for range 4 {
			gateRuntimeEnqueue(t, s, throughputRequest(Deadline, target, "sendMessage", start.Add(time.Hour), nil, nil))
		}
		for i := range 1500 {
			gateRuntimeEnqueue(t, s, throughputRequest(Deadline, int64(i)+2, "sendMessage", start.Add(time.Hour), nil, nil))
		}
		deadline := start.Add(240 * time.Second)
		done := make(chan Result, 1)
		r := throughputRequest(Deadline, target, "sendMessage", deadline, nil, nil)
		r.Done = func(res Result) { done <- res }
		if err := s.Enqueue(r); err != nil {
			t.Fatalf("Enqueue = %v, want admission", err)
		}
		// 1505 messages at 30/s take about 50s.
		time.Sleep(60 * time.Second)
		synctest.Wait()
		if got := gateRuntimeResult(t, done); got.Dropped != 0 || got.Outcome.Class != telegram.OK {
			t.Fatalf("fifth message to the target = %+v, want it sent", got)
		}
	})
}

func TestWouldMissMessagesIgnoreOtherBacklog(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := gateRuntimeStart(t, throughputDeps(t))
		defer gateRuntimeStop(t, s)
		start := time.Now()
		for i := range 300 {
			gateRuntimeEnqueue(t, s, throughputRequest(Deadline, -int64(i)-1, "approveChatJoinRequest", start.Add(time.Minute), nil, nil))
		}
		// Join requests queued in the same chat do not consume message tokens either.
		for range 3 {
			gateRuntimeEnqueue(t, s, throughputRequest(Deadline, 7, "approveChatJoinRequest", start.Add(time.Minute), nil, nil))
		}
		var completed atomic.Int64
		deadline := start.Add(500 * time.Millisecond)
		if err := s.Enqueue(throughputRequest(Deadline, 7, "sendMessage", deadline, nil, &completed)); err != nil {
			t.Fatalf("Enqueue of a message behind join requests = %v, want admission", err)
		}
		time.Sleep(time.Until(deadline) - time.Nanosecond)
		synctest.Wait()
		if completed.Load() != 1 {
			t.Fatal("admitted message did not complete before its deadline")
		}
	})
}

// TestMessageTokensReachEveryClassWithMessages checks that requests outside the message bucket
// do not decide which class receives the next message token.
func TestMessageTokensReachEveryClassWithMessages(t *testing.T) {
	for _, tc := range []struct {
		name          string
		backlog       Class
		stream        Class
		streamMethod  string
		target        Class
		targetChat    int64
		targetMethod  string
		targetTimeout time.Duration
		batch         int
	}{
		{"interactive edit behind deadline messages", Deadline, Interactive, "getChat", Interactive, -5000, "editMessageText", time.Second, 2},
		{"deadline message behind background messages", Background, Deadline, "approveChatJoinRequest", Deadline, 5000, "sendMessage", 3 * time.Second, 24},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := gateRuntimeStart(t, throughputDeps(t))
				defer gateRuntimeStop(t, s)
				far := time.Now().Add(time.Minute)
				for i := range 200 {
					gateRuntimeEnqueue(t, s, throughputRequest(tc.backlog, int64(i)+1, "sendMessage", far, nil, nil))
				}
				var streamed atomic.Int64
				stop := make(chan struct{})
				var wg sync.WaitGroup
				defer wg.Wait()
				defer close(stop)
				wg.Go(func() {
					for i := 0; ; i++ {
						for j := range tc.batch {
							_ = s.Enqueue(throughputRequest(tc.stream, -int64(tc.batch*i+j)%50-1, tc.streamMethod, far, nil, &streamed))
						}
						select {
						case <-stop:
							return
						case <-time.After(25 * time.Millisecond):
						}
					}
				})
				time.Sleep(500 * time.Millisecond)
				done := make(chan Result, 1)
				r := throughputRequest(tc.target, tc.targetChat, tc.targetMethod, time.Now().Add(tc.targetTimeout), nil, nil)
				r.Done = func(res Result) { done <- res }
				gateRuntimeEnqueue(t, s, r)
				time.Sleep(tc.targetTimeout)
				synctest.Wait()
				if got := gateRuntimeResult(t, done); got.Dropped != 0 || got.Outcome.Class != telegram.OK {
					t.Fatalf("target result = %+v after %d streamed requests, want it sent before its deadline", got, streamed.Load())
				}
			})
		})
	}
}

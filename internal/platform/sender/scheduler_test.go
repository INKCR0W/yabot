package sender

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-telegram/bot"

	"github.com/INKCR0W/yabot/internal/platform/telegram"
)

// counter counts Do calls by key, from a given time on.
type counter struct {
	mu sync.Mutex
	n  map[string]int
}

func (c *counter) add(key string) {
	c.mu.Lock()
	if c.n == nil {
		c.n = make(map[string]int)
	}
	c.n[key]++
	c.mu.Unlock()
}

func (c *counter) get(key string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.n[key]
}

func countedRequest(c *counter, key string, class Class, chatID int64, method string, deadline, from time.Time, rtt time.Duration) Request {
	r := slowRequest(class, chatID, method, deadline, rtt)
	do := r.Do
	r.Do = func(ctx context.Context, b *bot.Bot) error {
		if !time.Now().Before(from) {
			c.add(key)
		}
		return do(ctx, b)
	}
	return r
}

// outcomes tallies the results of requests with a deadline.
type outcomes struct {
	mu                    sync.Mutex
	ok, expired, rejected int
}

func (o *outcomes) enqueue(s *Sender, r Request) {
	r.Done = func(res Result) {
		o.mu.Lock()
		defer o.mu.Unlock()
		switch {
		case res.Dropped == 0 && res.Outcome.Class == telegram.OK:
			o.ok++
		case res.Dropped == Expired:
			o.expired++
		}
	}
	if err := s.Enqueue(r); err != nil {
		o.mu.Lock()
		o.rejected++
		o.mu.Unlock()
	}
}

func (o *outcomes) check(t *testing.T, want int) {
	t.Helper()
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.ok != want || o.expired != 0 || o.rejected != 0 {
		t.Fatalf("ok=%d expired=%d rejected=%d, want all %d sent", o.ok, o.expired, o.rejected, want)
	}
}

func TestSchedulerKeepsFIFOPerChatAndKind(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := gateRuntimeDeps(t)
		d.MessageRPS, d.MessageBurst = 1000, 100
		s := gateRuntimeStart(t, d)
		defer gateRuntimeStop(t, s)
		type start struct {
			chat    int64
			message bool
			seq     int
		}
		var mu sync.Mutex
		var starts []start
		for seq := range 6 {
			for _, chat := range []int64{1, 2, 3} {
				for _, method := range []string{"sendMessage", "getChat"} {
					r := slowRequest(Decision, chat, method, time.Time{}, time.Millisecond)
					do := r.Do
					r.Do = func(ctx context.Context, b *bot.Bot) error {
						mu.Lock()
						starts = append(starts, start{chat, method == "sendMessage", seq})
						mu.Unlock()
						return do(ctx, b)
					}
					gateRuntimeEnqueue(t, s, r)
				}
			}
		}
		time.Sleep(10 * time.Second)
		synctest.Wait()
		mu.Lock()
		defer mu.Unlock()
		if len(starts) != 36 {
			t.Fatalf("started %d requests, want 36", len(starts))
		}
		next := make(map[[2]int64]int)
		var messageChats []int64
		for _, st := range starts {
			kind := int64(0)
			if st.message {
				kind = 1
				messageChats = append(messageChats, st.chat)
			}
			key := [2]int64{st.chat, kind}
			if st.seq != next[key] {
				t.Fatalf("chat %d message=%v started %d, want %d", st.chat, st.message, st.seq, next[key])
			}
			next[key]++
		}
		// Private chats take one message a second, so the chats take turns.
		for i, chat := range messageChats {
			if want := int64(i%3) + 1; chat != want {
				t.Fatalf("message order by chat = %v, want the chats in turn", messageChats)
			}
		}
	})
}

// Slow calls hold every other worker, and messages still go out at the full message rate.
func TestSchedulerMessagesKeepRateWhenWorkersAreFull(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := throughputDeps(t)
		s := gateRuntimeStart(t, d)
		defer gateRuntimeStop(t, s)
		far := time.Now().Add(time.Minute)
		for class := Deadline; class <= Background; class++ {
			for i := range 200 {
				gateRuntimeEnqueue(t, s, hangingRequest(class, -int64(i)-1, "getChat", far))
			}
		}
		var messages startLog
		for i := range 400 {
			gateRuntimeEnqueue(t, s, throughputRequest(Interactive, int64(i)+1, "sendMessage", far, &messages, nil))
		}
		time.Sleep(3 * time.Second)
		synctest.Wait()
		s.mu.Lock()
		busy := s.others.quota.busy
		s.mu.Unlock()
		if total := busy[Deadline] + busy[Decision] + busy[Interactive] + busy[Background]; total != d.Workers {
			t.Fatalf("other workers busy = %v, want all %d", busy, d.Workers)
		}
		starts := messages.snapshot()
		checkModelRuntimeRate(t, d.MessageRPS, d.MessageBurst, starts)
		if got, want := len(starts), d.MessageBurst+3*int(d.MessageRPS)-1; got < want {
			t.Fatalf("message starts in 3s = %d, want at least %d", got, want)
		}
	})
}

// A message backlog in every class leaves other requests their whole worker pool.
func TestSchedulerOtherThroughputIgnoresMessageBacklog(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := gateRuntimeStart(t, throughputDeps(t))
		defer gateRuntimeStop(t, s)
		far := time.Now().Add(time.Minute)
		for class := Deadline; class <= Background; class++ {
			for i := range 500 {
				gateRuntimeEnqueue(t, s, slowRequest(class, int64(class)*1000+int64(i), "sendMessage", far, time.Second))
			}
		}
		var completed atomic.Int64
		for i := range 8000 {
			gateRuntimeEnqueue(t, s, throughputRequest(Decision, -int64(i%400)-1, "approveChatJoinRequest", far, nil, &completed))
		}
		time.Sleep(time.Second)
		synctest.Wait()
		// Decision can use 96 workers: 3200 round trips a second.
		if got := completed.Load(); got < 3000 {
			t.Fatalf("completions in one second = %d, want at least 3000", got)
		}
	})
}

// Deadline holds a large join-request backlog and some private messages; Interactive messages still get their tokens.
func TestSchedulerInteractiveMessagesBesideDeadlineBacklog(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := gateRuntimeStart(t, throughputDeps(t))
		defer gateRuntimeStop(t, s)
		var c counter
		far := time.Now().Add(time.Hour)
		from := time.Now().Add(5 * time.Second)
		for i := range 300 {
			for range 20 {
				gateRuntimeEnqueue(t, s, countedRequest(&c, "join", Deadline, -int64(i)-1, "answerChatJoinRequestQuery", far, from, 300*time.Millisecond))
			}
		}
		for i := range 10 {
			for range 50 {
				gateRuntimeEnqueue(t, s, countedRequest(&c, "deadline", Deadline, int64(i)+1, "sendMessage", far, from, 300*time.Millisecond))
			}
		}
		for i := range 20 {
			for range 50 {
				gateRuntimeEnqueue(t, s, countedRequest(&c, "interactive", Interactive, 1001+int64(i), "sendMessage", far, from, 100*time.Millisecond))
			}
		}
		time.Sleep(15 * time.Second)
		// Ten Deadline chats take 10 messages a second at most, and Interactive the rest of the 30.
		if d, i := c.get("deadline"), c.get("interactive"); d < 90 || i < 180 {
			t.Fatalf("messages in 10s: deadline=%d interactive=%d, want about 100 and 200", d, i)
		}
		if got := c.get("join"); got < 3000 {
			t.Fatalf("join requests in 10s = %d, want the Deadline workers busy", got)
		}
	})
}

// Interactive replies with a five-second deadline arrive while Deadline holds join requests and private messages.
func TestSchedulerInteractiveRepliesBesideDeadlineBacklog(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := gateRuntimeStart(t, throughputDeps(t))
		defer gateRuntimeStop(t, s)
		far := time.Now().Add(time.Hour)
		for i := range 300 {
			for range 20 {
				gateRuntimeEnqueue(t, s, slowRequest(Deadline, -int64(i)-1, "sendChatJoinRequestWebApp", far, time.Second))
			}
		}
		// Ten private chats take 10 of the 30 message tokens a second.
		for i := range 10 {
			for range 50 {
				gateRuntimeEnqueue(t, s, slowRequest(Deadline, int64(i)+1, "sendMessage", far, time.Second))
			}
		}
		time.Sleep(3 * time.Second)
		var replies outcomes
		for n := range 100 {
			replies.enqueue(s, slowRequest(Interactive, -10000-int64(n), "sendMessage", time.Now().Add(5*time.Second), 200*time.Millisecond))
			time.Sleep(100 * time.Millisecond)
		}
		time.Sleep(6 * time.Second)
		replies.check(t, 100)
	})
}

// Interactive holds an admin-write backlog and a few message chats; Deadline private messages still go out.
func TestSchedulerDeadlineMessagesBesideInteractiveBacklog(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := gateRuntimeStart(t, throughputDeps(t))
		defer gateRuntimeStop(t, s)
		far := time.Now().Add(time.Hour)
		for i := range 300 {
			for range 20 {
				gateRuntimeEnqueue(t, s, slowRequest(Interactive, -int64(i)-1, "deleteMessage", far, time.Second))
			}
		}
		for i := range 5 {
			for range 100 {
				gateRuntimeEnqueue(t, s, slowRequest(Interactive, -1000-int64(i), "editMessageText", far, time.Second))
			}
		}
		time.Sleep(3 * time.Second)
		var p0 outcomes
		for n := range 200 {
			p0.enqueue(s, slowRequest(Deadline, 100000+int64(n), "sendMessage", time.Now().Add(8*time.Second), 300*time.Millisecond))
			time.Sleep(50 * time.Millisecond)
		}
		time.Sleep(9 * time.Second)
		p0.check(t, 200)
	})
}

// Slow calls hold the class's whole worker cap; its messages still get tokens.
func TestSchedulerMessagesOfClassAtWorkerCap(t *testing.T) {
	for _, class := range []Class{Interactive, Background} {
		for _, deadlineMessages := range []bool{false, true} {
			synctest.Test(t, func(t *testing.T) {
				s := gateRuntimeStart(t, throughputDeps(t))
				defer gateRuntimeStop(t, s)
				var c counter
				far := time.Now().Add(time.Hour)
				from := time.Now().Add(5 * time.Second)
				for i := range 50 {
					for range 20 {
						gateRuntimeEnqueue(t, s, countedRequest(&c, "other", class, -int64(i)-1, "getChat", far, from, 3*time.Second))
					}
				}
				for i := range 5 {
					for range 100 {
						gateRuntimeEnqueue(t, s, countedRequest(&c, "message", class, 50000+int64(i), "sendMessage", far, from, 100*time.Millisecond))
					}
				}
				if deadlineMessages {
					for i := range 1500 {
						gateRuntimeEnqueue(t, s, countedRequest(&c, "deadline", Deadline, int64(i)+1, "sendMessage", far, from, 100*time.Millisecond))
					}
				}
				time.Sleep(25 * time.Second)
				// Five private chats take 5 messages a second; with Deadline messages the class gets 2/10 or 1/9 of 30.
				if got := c.get("message"); got < 50 {
					t.Fatalf("%v messages in 20s = %d (other=%d deadline=%d), want at least 50", class, got, c.get("other"), c.get("deadline"))
				}
			})
		}
	}
}

// Slow join requests hold every worker Deadline can use and Background notices keep the message bucket busy.
// Deadline private messages still go out.
func TestSchedulerDeadlineMessagesWithDeadlineWorkersFull(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := gateRuntimeStart(t, throughputDeps(t))
		defer gateRuntimeStop(t, s)
		far := time.Now().Add(time.Hour)
		for i := range 300 {
			for range 20 {
				gateRuntimeEnqueue(t, s, slowRequest(Deadline, -int64(i)-1, "sendChatJoinRequestWebApp", far, 3*time.Second))
			}
		}
		for i := range 2000 {
			gateRuntimeEnqueue(t, s, slowRequest(Background, 200000+int64(i), "sendMessage", time.Time{}, 100*time.Millisecond))
		}
		time.Sleep(3 * time.Second)
		var p0 outcomes
		for n := range 100 {
			p0.enqueue(s, slowRequest(Deadline, 100000+int64(n), "sendMessage", time.Now().Add(8*time.Second), 300*time.Millisecond))
			time.Sleep(100 * time.Millisecond)
		}
		time.Sleep(9 * time.Second)
		p0.check(t, 100)
	})
}

// Slow Background notices cannot hold every message worker, so a command reply and a private P0 still go out.
func TestSchedulerSlowBackgroundMessagesLeaveMessageWorkers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := gateRuntimeStart(t, throughputDeps(t))
		defer gateRuntimeStop(t, s)
		for i := range 64 {
			gateRuntimeEnqueue(t, s, hangingRequest(Background, -int64(i)-1, "sendMessage", time.Time{}))
		}
		time.Sleep(time.Second)
		var sent outcomes
		sent.enqueue(s, slowRequest(Interactive, -1000, "sendMessage", time.Now().Add(5*time.Second), 200*time.Millisecond))
		sent.enqueue(s, slowRequest(Deadline, 1000, "sendMessage", time.Now().Add(8*time.Second), 300*time.Millisecond))
		time.Sleep(9 * time.Second)
		sent.check(t, 2)
	})
}

// Slow calls in every other class and slow Deadline messages leave a join request a worker.
func TestSchedulerJoinRequestBesideSlowDeadlineMessages(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := gateRuntimeStart(t, throughputDeps(t))
		defer gateRuntimeStop(t, s)
		far := time.Now().Add(time.Minute)
		for i := range 32 {
			gateRuntimeEnqueue(t, s, hangingRequest(Interactive, -int64(i)-1, "getChat", far))
			gateRuntimeEnqueue(t, s, hangingRequest(Background, -int64(i)-1, "getChat", far))
		}
		for i := range 16 {
			gateRuntimeEnqueue(t, s, hangingRequest(Decision, -int64(i)-1, "getChat", far))
		}
		for i := range 150 {
			gateRuntimeEnqueue(t, s, slowRequest(Deadline, int64(i)+1, "sendMessage", far, 2800*time.Millisecond))
		}
		time.Sleep(3 * time.Second)
		if got := joinRequestResult(t, s, -100, 2500*time.Millisecond); got.Dropped != 0 || got.Outcome.Class != telegram.OK {
			t.Fatalf("join request = %+v, want it sent before its deadline", got)
		}
	})
}

// Join requests dispatched between message tokens leave a down-weighted message chat its share.
func TestSchedulerWeightedMessageChatKeepsShareBesideOtherRequests(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := throughputDeps(t)
		d.MessageRPS, d.MessageBurst = 1, 1
		s := gateRuntimeStart(t, d)
		defer gateRuntimeStop(t, s)
		far := time.Now().Add(time.Hour)
		s.SetChatWeight(1, 0.25, far)
		var c counter
		start := time.Now()
		for range 100 {
			gateRuntimeEnqueue(t, s, countedRequest(&c, "light", Deadline, 1, "sendMessage", far, start, time.Millisecond))
			gateRuntimeEnqueue(t, s, countedRequest(&c, "full", Deadline, 2, "sendMessage", far, start, time.Millisecond))
		}
		stop := make(chan struct{})
		var wg sync.WaitGroup
		wg.Go(func() {
			for i := 0; ; i++ {
				_ = s.Enqueue(slowRequest(Deadline, -int64(i%50)-1, "approveChatJoinRequest", far, time.Millisecond))
				_ = s.Enqueue(slowRequest(Deadline, -int64(i%50)-1, "approveChatJoinRequest", far, time.Millisecond))
				select {
				case <-stop:
					return
				case <-time.After(500 * time.Millisecond):
				}
			}
		})
		time.Sleep(50 * time.Second)
		close(stop)
		wg.Wait()
		// One token a second split 1:4.
		if light, full := c.get("light"), c.get("full"); light < 6 || light > 14 || full < 36 {
			t.Fatalf("messages in 50s: light=%d full=%d, want about 10 and 40", light, full)
		}
	})
}

func parkedIn(s *Sender, chatID int64) (others, messages bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, others = s.others.queue.parked[chatID]
	_, messages = s.messages.queue.parked[chatID]
	return others, messages
}

func requireNoPausedChats(t *testing.T, s *Sender) {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.gate.chats) != 0 {
		t.Errorf("paused chats = %v, want none", s.gate.chats)
	}
}

// A chat 429 on a join request pauses the chat in both schedulers, and a message that cannot outlast the pause
// expires at admission.
func TestSchedulerChatPauseCoversMessages(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := gateRuntimeStart(t, gateRuntimeDeps(t))
		defer gateRuntimeStop(t, s)
		trigger, done := gateRuntimeRequest(Decision, 5, "approveChatJoinRequest", time.Time{})
		trigger.Do = func(context.Context, *bot.Bot) error { return &bot.TooManyRequestsError{RetryAfter: 3} }
		trigger.NoRetry = true
		gateRuntimeEnqueue(t, s, trigger)
		synctest.Wait()
		gateRuntimeResult(t, done)
		if other, message := parkedIn(s, 5); !other || !message {
			t.Fatalf("parked in others=%v messages=%v, want both", other, message)
		}
		late, lateDone := gateRuntimeRequest(Interactive, 5, "sendMessage", time.Now().Add(time.Second))
		gateRuntimeEnqueue(t, s, late)
		synctest.Wait()
		gateRuntimeExpired(t, lateDone, 0)
		time.Sleep(3 * time.Second)
		synctest.Wait()
		if other, message := parkedIn(s, 5); other || message {
			t.Fatalf("after the pause parked in others=%v messages=%v, want neither", other, message)
		}
	})
}

func TestSchedulerPausesSpareJoinRequests(t *testing.T) {
	for _, method := range []string{"deleteMessage", "sendMessage", "getChatMember"} {
		t.Run(method, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := gateRuntimeStart(t, gateRuntimeDeps(t))
				defer gateRuntimeStop(t, s)
				start := time.Now()
				trigger, done := gateRuntimeRequest(Decision, -5, method, time.Time{})
				trigger.Do = func(context.Context, *bot.Bot) error { return &bot.TooManyRequestsError{RetryAfter: 3} }
				trigger.NoRetry = true
				gateRuntimeEnqueue(t, s, trigger)
				synctest.Wait()
				gateRuntimeResult(t, done)

				if others, messages := parkedIn(s, -5); others || !messages {
					t.Errorf("parked in others=%v messages=%v, want only messages", others, messages)
				}
				if s.WouldMiss(Deadline, -5, "sendChatJoinRequestWebApp", start.Add(time.Second)) {
					t.Error("a join request would miss its deadline")
				}
				request, requestDone := gateRuntimeRequest(Deadline, -5, "sendChatJoinRequestWebApp", start.Add(time.Second))
				later, laterDone := gateRuntimeRequest(Decision, -5, method, time.Time{})
				gateRuntimeEnqueue(t, s, later)
				gateRuntimeEnqueue(t, s, request)
				synctest.Wait()
				if got := gateRuntimeResult(t, requestDone); got.Outcome.Class != telegram.OK {
					t.Errorf("join request during the pause = %+v, want it sent", got)
				}
				time.Sleep(3*time.Second - time.Nanosecond)
				synctest.Wait()
				gateRuntimePending(t, laterDone)
				time.Sleep(time.Nanosecond)
				synctest.Wait()
				if got := gateRuntimeResult(t, laterDone); got.Outcome.Class != telegram.OK {
					t.Errorf("request after its pause = %+v, want it sent", got)
				}
				requireNoPausedChats(t, s)
			})
		})
	}
}

func TestSchedulerQueryPauseKeepsTheTurnOfJoinRequests(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := gateRuntimeStart(t, gateRuntimeDeps(t))
		defer gateRuntimeStop(t, s)
		// The lookup holds the only worker until both requests are queued.
		lookup, _ := gateRuntimeRequest(Interactive, -1, "getChatMember", time.Now().Add(time.Minute))
		lookup.Do = func(context.Context, *bot.Bot) error {
			time.Sleep(time.Millisecond)
			return &bot.TooManyRequestsError{RetryAfter: 3}
		}
		lookup.NoRetry = true
		gateRuntimeEnqueue(t, s, lookup)
		synctest.Wait()
		var order []int64
		for _, chatID := range []int64{-1, -2} {
			approval, _ := gateRuntimeRequest(Deadline, chatID, "approveChatJoinRequest", time.Now().Add(time.Minute))
			approval.Do = func(context.Context, *bot.Bot) error {
				order = append(order, chatID)
				return nil
			}
			gateRuntimeEnqueue(t, s, approval)
		}
		time.Sleep(time.Second)
		synctest.Wait()
		if want := []int64{-1, -2}; !slices.Equal(order, want) {
			t.Errorf("chats served in order %v, want %v", order, want)
		}
	})
}

func TestSchedulerOverlappingPausesEndSeparately(t *testing.T) {
	const joinRequest = "approveChatJoinRequest"
	for _, order := range [][2]string{
		{joinRequest, "deleteMessage"}, {"deleteMessage", joinRequest}, {joinRequest, "getChatMember"}, {"getChatMember", joinRequest},
	} {
		t.Run(order[0]+" then "+order[1], func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				d := gateRuntimeDeps(t)
				d.Workers = 2
				s := gateRuntimeStart(t, d)
				defer gateRuntimeStop(t, s)
				start := time.Now()
				var other string
				for i, method := range order {
					seconds := 2
					if method != joinRequest {
						other, seconds = method, 12
					}
					trigger, _ := gateRuntimeRequest(Decision, -5, method, time.Time{})
					trigger.Do = func(context.Context, *bot.Bot) error {
						time.Sleep(time.Duration(i+1) * time.Millisecond) // Both are on their way before either is answered.
						return &bot.TooManyRequestsError{RetryAfter: seconds}
					}
					trigger.NoRetry = true
					gateRuntimeEnqueue(t, s, trigger)
				}
				time.Sleep(10 * time.Millisecond)
				// A chat that stays in the ring would count in the predicted wait of the others.
				if others, messages := parkedIn(s, -5); !others || !messages {
					t.Errorf("parked in others=%v messages=%v, want both", others, messages)
				}
				approval, approved := gateRuntimeRequest(Deadline, -5, joinRequest, start.Add(9*time.Second))
				request, sent := gateRuntimeRequest(Decision, -5, other, time.Time{})
				gateRuntimeEnqueue(t, s, approval)
				gateRuntimeEnqueue(t, s, request)
				for _, step := range []struct {
					done <-chan Result
					at   time.Duration
				}{{approved, 2 * time.Second}, {sent, 12 * time.Second}} {
					time.Sleep(time.Until(start.Add(step.at - time.Millisecond)))
					synctest.Wait()
					gateRuntimePending(t, step.done)
					time.Sleep(3 * time.Millisecond)
					synctest.Wait()
					if got := gateRuntimeResult(t, step.done); got.Outcome.Class != telegram.OK {
						t.Errorf("result after %v = %+v, want it sent", step.at, got)
					}
				}
				requireNoPausedChats(t, s)
			})
		})
	}
}

func TestMessageQuota(t *testing.T) {
	for _, tc := range []struct {
		workers, deadline, decision, cap int
	}{
		{1, 0, 0, 1},
		{2, 1, 0, 1},
		{4, 1, 0, 1},
		{8, 2, 1, 2},
		{14, 3, 1, 3},
		{32, 8, 4, 8},
	} {
		q := newMessageQuota(tc.workers)
		want := workerQuota{
			reserved: [Background + 1]int{Deadline: tc.deadline, Decision: tc.decision},
			caps:     [Background + 1]int{Interactive: tc.cap, Background: tc.cap},
			shared:   tc.workers - tc.deadline - tc.decision,
		}
		if q != want {
			t.Errorf("newMessageQuota(%d) = %+v, want %+v", tc.workers, q, want)
		}
		// Every class can take a worker of an idle pool.
		for class := Deadline; class <= Background; class++ {
			if !q.canTake(class) {
				t.Errorf("newMessageQuota(%d): %s cannot take an idle worker", tc.workers, class)
			}
		}
	}
}

// Without a message token and with idle message workers, dispatch does not scan the blocked chats.
func BenchmarkDispatchMessageWithoutToken(b *testing.B) {
	for _, chats := range []int{10, 10_000} {
		b.Run(fmt.Sprintf("chats=%d", chats), func(b *testing.B) {
			bt, err := bot.New("123456:test-token", bot.WithSkipGetMe())
			if err != nil {
				b.Fatal(err)
			}
			s, err := New(Deps{
				Bot: bt, Workers: 128, ReservedDeadline: 32, ReservedDecision: 16, CapInteractive: 32, CapBackground: 32,
				MessageRPS: 30, MessageBurst: 10, MessageWorkers: 32,
				ClassWeights: [4]int{8, 4, 2, 1}, ChatQueue: 256,
			})
			if err != nil {
				b.Fatal(err)
			}
			now := time.Now()
			s.messageBucket = newTokenBucket(30, 10, now)
			for s.messageBucket.take(now) {
			}
			deadline := now.Add(time.Hour)
			for i := range chats {
				entry := &item{request: Request{Class: Background, ChatID: int64(i) + 1, Method: "sendMessage", Deadline: deadline}, method: methodMessage}
				if err := s.messages.queue.push(entry); err != nil {
					b.Fatal(err)
				}
			}
			for b.Loop() {
				if _, dispatched := s.dispatchMessage(now); dispatched {
					b.Fatal("dispatched a message without a token")
				}
			}
		})
	}
}

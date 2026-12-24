package sender

import (
	"context"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-telegram/bot"

	"github.com/INKCR0W/yabot/internal/platform/telegram"
)

func TestRuntimeRequestsInterruptedBeforeDoKeepAdmissionOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const chat = -1
		deps := gateRuntimeDeps(t)
		deps.Workers = 3
		s, err := New(deps)
		if err != nil {
			t.Fatal(err)
		}
		var dispatched []string
		s.onDispatch = func(_ time.Time, entry *item) {
			if entry.request.Class == Deadline {
				dispatched = append(dispatched, entry.request.Method)
			}
		}
		methods := [...]string{"sendChatJoinRequestWebApp", "answerChatJoinRequestQuery"}
		permits := [2]chan struct{}{make(chan struct{}), make(chan struct{})}
		s.beforeAttempt = func(entry *item) {
			for i, method := range methods {
				if entry.request.Method == method {
					<-permits[i]
					return
				}
			}
		}
		if err := s.Start(t.Context()); err != nil {
			t.Fatal(err)
		}
		defer gateRuntimeStop(t, s)
		var resume [2]func()
		for i, permit := range permits {
			resume[i] = sync.OnceFunc(func() { close(permit) })
			defer resume[i]()
		}

		reply := make(chan struct{})
		trigger, triggerDone := gateRuntimeRequest(Decision, chat, "declineChatJoinRequest", time.Time{})
		trigger.Do = func(ctx context.Context, _ *bot.Bot) error {
			select {
			case <-reply:
				return &bot.TooManyRequestsError{RetryAfter: 1}
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		gateRuntimeEnqueue(t, s, trigger)
		synctest.Wait()

		recovery := time.Now().Add(time.Second)
		started := make(chan string, len(methods))
		var done [2]<-chan Result
		for i, method := range methods {
			deadline := recovery.Add(time.Second)
			if i == 0 {
				deadline = recovery.Add(10 * time.Millisecond)
			}
			r, result := gateRuntimeRequest(Deadline, chat, method, deadline)
			done[i] = result
			r.Do = func(context.Context, *bot.Bot) error {
				started <- method
				return nil
			}
			gateRuntimeEnqueue(t, s, r)
			synctest.Wait()
			if queuedDepth(s, Deadline) != 0 {
				t.Fatalf("%s still queued before the 429", method)
			}
			gateRuntimePending(t, done[i])
		}
		close(reply)
		synctest.Wait()
		if got := gateRuntimeResult(t, triggerDone); got.Outcome.RetryAfter != time.Second {
			t.Fatalf("pause trigger = %+v, want 1s RetryAfter", got)
		}
		for i, unblock := range resume {
			unblock()
			synctest.Wait()
			gateRuntimePending(t, done[i])
			if got, want := queuedDepth(s, Deadline), i+1; got != want {
				t.Fatalf("Deadline backlog after returning %s = %v, want %v", methods[i], got, want)
			}
		}

		time.Sleep(time.Until(recovery) - time.Nanosecond)
		synctest.Wait()
		if len(started) != 0 {
			t.Fatalf("paused requests started before recovery: %d", len(started))
		}
		time.Sleep(time.Nanosecond)
		synctest.Wait()
		s.mu.Lock()
		order := slices.Clone(dispatched)
		s.mu.Unlock()
		// Both were dispatched before the 429, so the requeued pair appears twice.
		if want := append(methods[:], methods[:]...); !slices.Equal(order, want) {
			t.Errorf("dispatch order = %v, want %v", order, want)
		}
		for i, result := range done {
			if got := gateRuntimeResult(t, result); got.Outcome.Class != telegram.OK || got.Dropped != 0 || got.Attempts != 1 {
				t.Errorf("%s result = %+v, want success on the first attempt", methods[i], got)
			}
		}
	})
}

func TestRuntime429RetriesKeepAdmissionOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const chat = -1
		const responseGap = 20 * time.Millisecond
		deps := gateRuntimeDeps(t)
		deps.Workers, deps.MaxRetries = 2, 1
		s := gateRuntimeStart(t, deps)
		defer gateRuntimeStop(t, s)
		var retried []time.Time
		s.mu.Lock()
		s.onDispatch = func(_ time.Time, entry *item) {
			if entry.result.Attempts == 1 {
				retried = append(retried, entry.request.Deadline)
			}
		}
		s.mu.Unlock()

		recovery := time.Now().Add(time.Second + responseGap)
		permits := [...]chan struct{}{make(chan struct{}), make(chan struct{})}
		deadlines := [...]time.Time{recovery.Add(10 * time.Millisecond), recovery.Add(time.Second)}
		var done [len(permits)]<-chan Result
		for i, permit := range permits {
			r, result := gateRuntimeRequest(Deadline, chat, "answerChatJoinRequestQuery", deadlines[i])
			done[i] = result
			attempts := 0
			r.Do = func(ctx context.Context, _ *bot.Bot) error {
				attempts++
				if attempts > 1 {
					return nil
				}
				select {
				case <-permit:
					return &bot.TooManyRequestsError{RetryAfter: 1}
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			gateRuntimeEnqueue(t, s, r)
		}
		synctest.Wait()
		if got := queuedDepth(s, Deadline); got != 0 {
			t.Fatalf("Deadline backlog before the 429s = %v, want both requests in flight", got)
		}
		close(permits[0])
		synctest.Wait()
		time.Sleep(responseGap)
		close(permits[1])
		synctest.Wait()

		time.Sleep(time.Until(recovery) - time.Nanosecond)
		synctest.Wait()
		for _, result := range done {
			gateRuntimePending(t, result)
		}
		time.Sleep(time.Nanosecond)
		synctest.Wait()
		s.mu.Lock()
		order := slices.Clone(retried)
		s.mu.Unlock()
		if !slices.Equal(order, deadlines[:]) {
			t.Errorf("retry dispatch order by deadline = %v, want admission order %v", order, deadlines)
		}
		for i, result := range done {
			if got := gateRuntimeResult(t, result); got.Outcome.Class != telegram.OK || got.Dropped != 0 || got.Attempts != 2 || got.Ambiguous {
				t.Errorf("request %d result = %+v, want unambiguous success after two attempts", i+1, got)
			}
		}
	})
}

func TestRuntimeRetriesDueTogetherKeepAdmissionOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		deps := gateRuntimeDeps(t)
		deps.MaxRetries = 1
		s, err := New(deps)
		if err != nil {
			t.Fatal(err)
		}
		s.retryRandom = func(int64) int64 { return 0 }
		if err := s.Start(t.Context()); err != nil {
			t.Fatal(err)
		}
		defer gateRuntimeStop(t, s)

		methods := [...]string{"getChat", "getChatMember"}
		started := make(chan string, 2*len(methods))
		var done [2]<-chan Result
		// Both first attempts return at the same virtual instant, so both retries become due together.
		for i, method := range methods {
			r, result := gateRuntimeRequest(Decision, -1, method, time.Time{})
			done[i] = result
			attempted := false
			r.Do = func(context.Context, *bot.Bot) error {
				started <- method
				if !attempted {
					attempted = true
					return context.DeadlineExceeded
				}
				return nil
			}
			gateRuntimeEnqueue(t, s, r)
			synctest.Wait()
			gateRuntimePending(t, done[i])
			if got := workerRuntimeReceive(t, started); got != method {
				t.Fatalf("first attempt = %s, want %s", got, method)
			}
		}

		time.Sleep(100 * time.Millisecond)
		synctest.Wait()
		var order []string
		for len(started) > 0 {
			order = append(order, <-started)
		}
		if !slices.Equal(order, methods[:]) {
			t.Errorf("retry start order = %v, want %v", order, methods)
		}
		for i, result := range done {
			if got := gateRuntimeResult(t, result); got.Outcome.Class != telegram.OK || got.Dropped != 0 || got.Attempts != 2 || !got.Ambiguous {
				t.Errorf("%s result = %+v, want ambiguous success after two attempts", methods[i], got)
			}
		}
	})
}

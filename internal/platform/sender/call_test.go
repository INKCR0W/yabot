package sender

import (
	"context"
	"fmt"
	"testing"
	"testing/synctest"

	"github.com/go-telegram/bot"

	"github.com/INKCR0W/yabot/internal/platform/telegram"
)

type enqueueFunc func(Request) error

func (f enqueueFunc) Enqueue(r Request) error { return f(r) }

func TestCallContextStopsWaitingBeforeLateCompletion(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var finish func(Result)
		q := enqueueFunc(func(r Request) error {
			finish = r.Done
			cancel()
			return nil
		})
		got := CallContext(ctx, q, Request{Method: "getChatMemberCount"})
		if got.Err != context.Canceled || got.Outcome.Class != telegram.Retry {
			t.Fatalf("canceled call = %+v", got)
		}
		finish(Result{Outcome: telegram.Outcome{Class: telegram.OK}})
	})
}

func TestCallReturnsCompletion(t *testing.T) {
	want := Result{Outcome: telegram.Outcome{Class: telegram.OK}, Attempts: 2, Ambiguous: true}
	q := enqueueFunc(func(r Request) error {
		if !r.NoRetry {
			t.Error("Call dropped NoRetry")
		}
		r.Done(want)
		return nil
	})
	synctest.Test(t, func(t *testing.T) {
		if got := Call(q, Request{Method: "getChat", NoRetry: true}); got != want {
			t.Errorf("Call = %+v, want %+v", got, want)
		}
	})
}

func TestCallMapsRejections(t *testing.T) {
	for _, tc := range []struct {
		name    string
		err     error
		dropped DropReason
		class   telegram.Class
	}{
		{"busy", ErrBusy, Busy, telegram.Retry},
		{"would miss", ErrWouldMiss, Expired, telegram.Retry},
		{"closed", ErrClosed, Shutdown, telegram.Retry},
		{"invalid request", ErrInvalidRequest, 0, telegram.Fatal},
		{"unexpected rejection", context.Canceled, 0, telegram.Fatal},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := fmt.Errorf("admission failed: %w", tc.err)
			q := enqueueFunc(func(Request) error { return err })
			want := Result{Outcome: telegram.Outcome{Class: tc.class}, Err: err, Dropped: tc.dropped}
			if got := Call(q, Request{}); got != want {
				t.Errorf("Call = %+v, want %+v", got, want)
			}
		})
	}
}

func TestCallReturnsWhenSenderStops(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := workerRuntimeStart(t, workerRuntimeDeps(t))
		started := make(chan struct{})
		r := workerRuntimeRequest(Interactive, 42, func(ctx context.Context, _ *bot.Bot) error {
			close(started)
			<-ctx.Done()
			return nil
		}, nil)
		done := make(chan Result, 1)
		go func() { done <- Call(s, r) }()
		workerRuntimeReceive(t, started)
		synctest.Wait()
		select {
		case got := <-done:
			t.Errorf("Call completed before Stop: %+v", got)
		default:
		}
		workerRuntimeStop(t, s)
		workerRuntimeShutdown(t, workerRuntimeReceive(t, done), 1, false)
	})
}

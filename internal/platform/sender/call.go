package sender

import (
	"context"
	"errors"

	"github.com/INKCR0W/yabot/internal/platform/telegram"
)

// Call supplies r.Done and waits for the result of an accepted request.
// Callers must run outside shard and sender goroutines.
func Call(q interface{ Enqueue(Request) error }, r Request) Result {
	return CallContext(context.Background(), q, r)
}

// CallContext waits like Call but returns Retry with ctx.Err() if the wait is canceled.
// An accepted request may still run, so only read its output after a successful result.
func CallContext(ctx context.Context, q interface{ Enqueue(Request) error }, r Request) Result {
	done := make(chan Result, 1)
	r.Done = func(result Result) { done <- result }
	if err := q.Enqueue(r); err != nil {
		return RejectedResult(err)
	}
	select {
	case result := <-done:
		return result
	case <-ctx.Done():
		return Result{Outcome: telegram.Outcome{Class: telegram.Retry}, Err: ctx.Err()}
	}
}

// RejectedResult maps a non-nil Enqueue error to a result with zero attempts.
func RejectedResult(err error) Result {
	switch {
	case errors.Is(err, ErrBusy):
		return DroppedResult(Busy, err)
	case errors.Is(err, ErrWouldMiss):
		return DroppedResult(Expired, err)
	case errors.Is(err, ErrClosed):
		return DroppedResult(Shutdown, err)
	default:
		return Result{Outcome: telegram.Outcome{Class: telegram.Fatal}, Err: err}
	}
}

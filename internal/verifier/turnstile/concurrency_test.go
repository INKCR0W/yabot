package turnstile_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/INKCR0W/yabot/internal/verifier"
)

func TestCheckLimitsConcurrentRequests(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const limit = 2
		entered := make(chan struct{}, limit+1)
		release := make(chan struct{}, limit+1)
		defer close(release)
		deps := testDeps(nil)
		deps.Concurrency = limit
		deps.HTTPClient = blockingClient(entered, release)
		v := newVerifier(t, deps)
		in := testInput(t, "concurrent-check")
		ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
		defer cancel()
		done := make(chan timingCheckResult, limit+1)
		for range limit + 1 {
			go func() {
				outcome, err := v.Check(ctx, in)
				done <- timingCheckResult{outcome, err}
			}()
		}

		synctest.Wait()
		if got := len(entered); got != limit {
			t.Errorf("requests before releasing a slot = %d, want %d", got, limit)
		}
		release <- struct{}{}
		synctest.Wait()
		if got := len(entered); got != limit+1 {
			t.Errorf("requests after releasing a slot = %d, want %d", got, limit+1)
		}
		for range limit {
			release <- struct{}{}
		}
		for range limit + 1 {
			result := <-done
			if result.outcome != verifier.Retry || result.err != nil {
				t.Errorf("Check = (%v, %v), want Retry without error", result.outcome, result.err)
			}
		}
	})
}

func TestCheckRetryKeepsItsSlot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const (
			attemptTimeout = 3 * time.Second
			replyDelay     = 2 * time.Second
			retryingToken  = "retrying"
			waitingToken   = "waiting"
		)
		type request struct {
			token string
			key   string
			reply chan string
		}
		requests := make(chan request, 3)
		deps := testDeps(nil)
		deps.Concurrency = 1
		deps.Timeout = attemptTimeout
		deps.HTTPClient = &http.Client{Transport: timingTransport(func(req *http.Request) (*http.Response, error) {
			form, err := io.ReadAll(req.Body)
			if err := errors.Join(err, req.Body.Close()); err != nil {
				return nil, err
			}
			values, err := url.ParseQuery(string(form))
			if err != nil {
				return nil, err
			}
			call := request{token: values.Get("response"), key: values.Get("idempotency_key"), reply: make(chan string, 1)}
			select {
			case requests <- call:
			case <-req.Context().Done():
				return nil, req.Context().Err()
			}
			select {
			case body := <-call.reply:
				return timingReply(body), nil
			case <-req.Context().Done():
				return nil, req.Context().Err()
			}
		})}
		v := newVerifier(t, deps)
		ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
		defer cancel()
		done := make(chan timingCheckResult, 2)
		start := func(token string) {
			in := testInput(t, token)
			go func() {
				outcome, err := v.Check(ctx, in)
				done <- timingCheckResult{outcome, err}
			}()
		}
		nextRequest := func() request {
			synctest.Wait()
			if got := len(requests); got != 1 {
				t.Fatalf("new siteverify requests = %d, want 1", got)
			}
			return <-requests
		}

		start(retryingToken)
		first := nextRequest()
		start(waitingToken)
		synctest.Wait()
		if len(requests) != 0 {
			t.Fatal("waiting check reached siteverify during the first attempt")
		}
		time.Sleep(replyDelay)
		first.reply <- `{"success":false,"error-codes":["internal-error"]}`
		retry := nextRequest()
		if retry.token != retryingToken || retry.key == "" || retry.key != first.key {
			t.Fatal("retry did not reuse the original request's token and idempotency key")
		}
		// Virtual time crosses the per-attempt timeout while the second check waits for its slot.
		time.Sleep(replyDelay)
		synctest.Wait()
		if len(requests) != 0 {
			t.Fatal("waiting check reached siteverify during the retry")
		}
		retry.reply <- successResponse(t, v, testInput(t, retryingToken), testHostname)
		waiting := nextRequest()
		if waiting.token != waitingToken {
			t.Fatal("the waiting check did not reach siteverify after the retry")
		}
		waiting.reply <- successResponse(t, v, testInput(t, waitingToken), testHostname)

		synctest.Wait()
		if got := len(done); got != 2 {
			t.Fatalf("completed checks = %d, want 2", got)
		}
		for range 2 {
			if result := <-done; result.outcome != verifier.Pass || result.err != nil {
				t.Errorf("Check = (%v, %v), want Pass without error", result.outcome, result.err)
			}
		}
	})
}

func TestCheckDeadlineWhileWaitingForSlot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		entered := make(chan struct{}, 2)
		release := make(chan struct{}, 1)
		defer close(release)
		deps := testDeps(nil)
		deps.Concurrency = 1
		deps.Timeout = 3 * time.Second
		deps.HTTPClient = blockingClient(entered, release)
		v := newVerifier(t, deps)
		holding := testInput(t, "holding-slot")
		done := make(chan timingCheckResult, 1)
		go func() {
			outcome, err := v.Check(t.Context(), holding)
			done <- timingCheckResult{outcome, err}
		}()
		synctest.Wait()
		if got := len(entered); got != 1 {
			t.Fatalf("requests holding the slot = %d, want 1", got)
		}

		const wait = time.Second
		ctx, cancel := context.WithTimeout(t.Context(), wait)
		defer cancel()
		start := time.Now()
		outcome, err := v.Check(ctx, testInput(t, "waiting-for-slot"))
		if elapsed := time.Since(start); outcome != verifier.Retry || !errors.Is(err, context.DeadlineExceeded) || elapsed != wait {
			t.Errorf("waiting Check = (%v, %v) after %v, want Retry with deadline error after %v", outcome, err, elapsed, wait)
		}
		if got := len(entered); got != 1 {
			t.Errorf("requests before releasing the slot = %d, want 1", got)
		}
		release <- struct{}{}
		result := <-done
		if result.outcome != verifier.Retry || result.err != nil {
			t.Errorf("holding Check = (%v, %v), want Retry without error", result.outcome, result.err)
		}
	})
}

func TestCheckReturnsAtDeadline(t *testing.T) {
	const attemptTimeout = 3 * time.Second
	for _, tc := range []struct {
		name          string
		callerTimeout time.Duration
		firstDelay    time.Duration
		wantElapsed   time.Duration
		wantCalls     int
	}{
		{name: "single attempt", callerTimeout: 8 * time.Second, wantElapsed: attemptTimeout, wantCalls: 1},
		{name: "caller deadline first", callerTimeout: time.Second, wantElapsed: time.Second, wantCalls: 1},
		{name: "retry shares caller deadline", callerTimeout: 4 * time.Second, firstDelay: 2 * time.Second, wantElapsed: 4 * time.Second, wantCalls: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				deps := testDeps(nil)
				deps.Timeout = attemptTimeout
				calls := 0
				deps.HTTPClient = &http.Client{Transport: timingTransport(func(req *http.Request) (*http.Response, error) {
					calls++
					if calls == 1 && tc.firstDelay > 0 {
						select {
						case <-time.After(tc.firstDelay):
							return timingReply(`{"success":false,"error-codes":["internal-error"]}`), nil
						case <-req.Context().Done():
							return nil, req.Context().Err()
						}
					}
					select {
					case <-req.Context().Done():
						return nil, req.Context().Err()
					case <-time.After(10 * time.Second):
						return nil, errors.New("request did not honor its deadline")
					}
				})}
				v := newVerifier(t, deps)
				in := testInput(t, "timed-check")
				ctx, cancel := context.WithTimeout(t.Context(), tc.callerTimeout)
				defer cancel()
				start := time.Now()
				outcome, err := v.Check(ctx, in)
				if elapsed := time.Since(start); outcome != verifier.Retry || !errors.Is(err, context.DeadlineExceeded) || elapsed != tc.wantElapsed {
					t.Errorf("Check = (%v, %v) after %v, want Retry with deadline error after %v", outcome, err, elapsed, tc.wantElapsed)
				}
				if calls != tc.wantCalls {
					t.Errorf("requests = %d, want %d", calls, tc.wantCalls)
				}
			})
		})
	}
}

type timingCheckResult struct {
	outcome verifier.Outcome
	err     error
}

type timingTransport func(*http.Request) (*http.Response, error)

func (f timingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if err := req.Body.Close(); err != nil {
		return nil, err
	}
	return f(req)
}

func blockingClient(entered chan<- struct{}, release <-chan struct{}) *http.Client {
	return &http.Client{Transport: timingTransport(func(req *http.Request) (*http.Response, error) {
		entered <- struct{}{}
		select {
		case <-release:
			return timingReply(`{"success":false,"error-codes":["invalid-input-response"]}`), nil
		case <-req.Context().Done():
			return nil, req.Context().Err()
		}
	})}
}

func timingReply(body string) *http.Response {
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": {"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

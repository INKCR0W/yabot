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
		deps := testDeps("")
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
		keys := make(chan string, 3)
		replies := make(chan string, 3)
		deps := testDeps("")
		deps.Concurrency = 1
		deps.HTTPClient = &http.Client{Transport: timingTransport(func(req *http.Request) (*http.Response, error) {
			form, err := io.ReadAll(req.Body)
			if err != nil {
				return nil, err
			}
			values, err := url.ParseQuery(string(form))
			if err != nil {
				return nil, err
			}
			keys <- values.Get("idempotency_key")
			return timingReply(<-replies), nil
		})}
		v := newVerifier(t, deps)
		done := make(chan timingCheckResult, 2)
		for _, query := range []string{"retrying", "waiting"} {
			in := testInput(t, query)
			go func() {
				outcome, err := v.Check(t.Context(), in)
				done <- timingCheckResult{outcome, err}
			}()
			synctest.Wait()
		}

		// The second check is already queued when the first one learns that it must retry.
		replies <- `{"success":false,"error-codes":["internal-error"]}`
		synctest.Wait()
		if first, next := <-keys, <-keys; next != first {
			t.Error("a waiting check was sent before the retry")
		}
		for range 2 {
			replies <- `{"success":false,"error-codes":["invalid-input-response"]}`
			if result := <-done; result.outcome != verifier.Retry || result.err != nil {
				t.Errorf("Check = (%v, %v), want Retry without error", result.outcome, result.err)
			}
		}
	})
}

func TestCheckDeadlineWhileWaitingForSlot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		entered := make(chan struct{}, 2)
		release := make(chan struct{}, 1)
		defer close(release)
		deps := testDeps("")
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
				deps := testDeps("")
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

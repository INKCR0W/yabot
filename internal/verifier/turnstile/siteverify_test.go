package turnstile_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/VictoriaMetrics/metrics"

	"github.com/INKCR0W/yabot/internal/verifier"
	"github.com/INKCR0W/yabot/internal/verifier/turnstile"
)

const (
	siteverifyToken = "token-for-siteverify-test"
	internalFailure = `{"success":false,"error-codes":["internal-error"]}`
	invalidResponse = `{"success":false,"error-codes":["invalid-input-response"]}`
)

func TestSiteverifyFailureMapping(t *testing.T) {
	for _, tc := range []struct {
		name     string
		body     string
		wantErr  bool
		logError bool
	}{
		{"timeout-or-duplicate", `{"success":false,"error-codes":["timeout-or-duplicate"]}`, false, false},
		{"invalid-input-response", invalidResponse, false, false},
		{"missing-input-response", `{"success":false,"error-codes":["missing-input-response"]}`, false, false},
		{"invalid-input-secret", `{"success":false,"error-codes":["invalid-input-secret"]}`, true, true},
		{"missing-input-secret", `{"success":false,"error-codes":["missing-input-secret"]}`, true, true},
		{"bad-request", `{"success":false,"error-codes":["bad-request"]}`, true, false},
		{"unknown", `{"success":false,"error-codes":["new-error-code"]}`, true, false},
		{"missing", `{"success":false}`, true, false},
		{"empty", `{"success":false,"error-codes":[]}`, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				calls.Add(1)
				writeSiteverifyBody(t, w, tc.body)
			}))
			defer srv.Close()

			var logs bytes.Buffer
			deps := testDeps(siteverifyClient(t, srv))
			deps.Log = slog.New(slog.NewJSONHandler(&logs, nil))
			v := newVerifier(t, deps)
			in := testInput(t, siteverifyToken)
			if err := assertSiteverifyResult(t, v, in, verifier.Retry, tc.wantErr); err != nil {
				assertSiteverifyNoDisclosure(t, err.Error(), testSecret, siteverifyToken, in.QueryID)
			}
			if tc.logError && !strings.Contains(logs.String(), `"level":"ERROR"`) {
				t.Error("siteverify secret failure was not logged at error level")
			}
			assertSiteverifyNoDisclosure(t, logs.String(), testSecret, siteverifyToken, in.QueryID)
			assertSiteverifyCallCount(t, &calls, 1)
		})
	}
}

func TestSiteverifyHTTPAndDecodeFailures(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{"HTTP 5xx", http.StatusBadGateway, internalFailure},
		{"HTTP 400 for an invalid secret", http.StatusBadRequest, `{"success":false,"error-codes":["invalid-input-secret"]}`},
		{"non-JSON", http.StatusOK, `not JSON`},
		{"missing success", http.StatusOK, `{"error-codes":["invalid-input-response"]}`},
		{"null success", http.StatusOK, `{"success":null,"error-codes":["invalid-input-response"]}`},
		{"trailing JSON", http.StatusOK, invalidResponse + `{}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				calls.Add(1)
				w.WriteHeader(tc.status)
				if _, err := io.WriteString(w, tc.body); err != nil {
					t.Log("client closed the response body before the server finished writing")
				}
			}))
			defer srv.Close()

			deps := testDeps(siteverifyClient(t, srv))
			deps.Concurrency = 1
			v := newVerifier(t, deps)
			// The second check can only reach the server if the failed one released its slot.
			for call := range 2 {
				assertSiteverifyResult(t, v, testInput(t, siteverifyToken), verifier.Retry, true)
				assertSiteverifyCallCount(t, &calls, int32(call+1))
			}
		})
	}
}

func TestSiteverifyStopsReadingOversizedBody(t *testing.T) {
	body := &io.LimitedReader{R: siteverifySpaces{}, N: 1 << 20}
	deps := testDeps(&http.Client{Transport: siteverifyTransport(func(r *http.Request) (*http.Response, error) {
		if err := r.Body.Close(); err != nil {
			return nil, err
		}
		reader := io.MultiReader(strings.NewReader(invalidResponse), body)
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(reader)}, nil
	})})
	assertSiteverifyResult(t, newVerifier(t, deps), testInput(t, siteverifyToken), verifier.Retry, true)
	if read := 1<<20 - body.N; read > 64<<10 {
		t.Errorf("read %d bytes of an oversized response", read)
	}
}

type siteverifySpaces struct{}

func (siteverifySpaces) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = ' '
	}
	return len(p), nil
}

type siteverifyTransport func(*http.Request) (*http.Response, error)

func (f siteverifyTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func siteverifyClient(t *testing.T, server *httptest.Server) *http.Client {
	t.Helper()
	return &http.Client{Transport: siteverifyTransport(func(r *http.Request) (*http.Response, error) {
		const wantURL = "https://challenges.cloudflare.com/turnstile/v0/siteverify"
		if got := r.URL.String(); got != wantURL {
			t.Errorf("siteverify request URL = %q, want %q", got, wantURL)
			return nil, errors.Join(errors.New("unexpected siteverify URL"), r.Body.Close())
		}
		local := r.Clone(r.Context())
		local.URL.Scheme = "http"
		local.URL.Host = server.Listener.Addr().String()
		local.Host = local.URL.Host
		return server.Client().Transport.RoundTrip(local)
	})}
}

func TestSiteverifyNetworkFailureIsSanitizedAndDoesNotRetry(t *testing.T) {
	var calls atomic.Int32
	var logs bytes.Buffer
	client := &http.Client{Transport: siteverifyTransport(func(r *http.Request) (*http.Response, error) {
		calls.Add(1)
		return nil, errors.Join(errors.New("network failure containing "+testSecret+" and "+siteverifyToken), r.Body.Close())
	})}
	deps := testDeps(client)
	deps.Log = slog.New(slog.NewJSONHandler(&logs, nil))
	v := newVerifier(t, deps)
	err := assertSiteverifyResult(t, v, testInput(t, siteverifyToken), verifier.Retry, true)
	assertSiteverifyCallCount(t, &calls, 1)
	assertSiteverifyNoDisclosure(t, err.Error()+logs.String(), testSecret, siteverifyToken)
}

func TestSiteverifyDoesNotFollowRedirects(t *testing.T) {
	for _, injected := range []bool{false, true} {
		t.Run(fmt.Sprintf("injected client %t", injected), func(t *testing.T) {
			calls := 0
			transport := siteverifyTransport(func(r *http.Request) (*http.Response, error) {
				if err := r.Body.Close(); err != nil {
					return nil, err
				}
				calls++
				if calls > 1 {
					return timingReply(invalidResponse), nil
				}
				return &http.Response{
					StatusCode: http.StatusTemporaryRedirect,
					Header:     http.Header{"Location": {"https://redirect.example.test/"}},
					Body:       http.NoBody,
				}, nil
			})
			var client *http.Client
			if injected {
				client = &http.Client{Transport: transport}
			} else {
				original := http.DefaultTransport
				http.DefaultTransport = transport
				defer func() { http.DefaultTransport = original }()
			}
			v := newVerifier(t, testDeps(client))
			assertSiteverifyResult(t, v, testInput(t, siteverifyToken), verifier.Retry, true)
			if calls != 1 {
				t.Errorf("requests = %d, want only the initial request", calls)
			}
		})
	}
}

func TestSiteverifyRetriesInternalErrorWithSameKey(t *testing.T) {
	for _, tc := range []struct {
		name    string
		outcome verifier.Outcome
		wantErr bool
	}{
		{"second request succeeds", verifier.Pass, false},
		{"second request still fails", verifier.Retry, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const token = "opaque+token/with&escaping?"
			var calls atomic.Int32
			keys := make(chan string, 2)
			secondResponse := make(chan string, 1)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				call := calls.Add(1)
				if err := r.ParseForm(); err != nil {
					t.Error("siteverify request form could not be parsed")
				}
				if r.Method != http.MethodPost || r.URL.RawQuery != "" || len(r.PostForm) != 3 ||
					r.PostForm.Get("secret") != testSecret || r.PostForm.Get("response") != token ||
					r.PostForm.Has("remoteip") {
					t.Error("siteverify request did not contain exactly the permitted POST form fields")
				}
				if call <= 2 {
					keys <- r.PostForm.Get("idempotency_key")
				}
				body := internalFailure
				if call == 2 {
					body = <-secondResponse
				}
				writeSiteverifyBody(t, w, body)
			}))
			defer srv.Close()

			var logs bytes.Buffer
			deps := testDeps(siteverifyClient(t, srv))
			deps.Log = slog.New(slog.NewJSONHandler(&logs, nil))
			v := newVerifier(t, deps)
			in := testInput(t, token)
			body := internalFailure
			if tc.outcome == verifier.Pass {
				body = successResponse(t, v, in, testHostname)
			}
			secondResponse <- body
			assertSiteverifyResult(t, v, in, tc.outcome, tc.wantErr)
			assertSiteverifyCallCount(t, &calls, 2)
			if !strings.Contains(logs.String(), "retrying turnstile siteverify") {
				t.Error("siteverify retry was not logged")
			}
			if len(keys) != 2 {
				t.Fatal("siteverify request keys were not captured")
			}
			first, second := <-keys, <-keys
			if first == "" || first != second {
				t.Error("siteverify retry did not reuse a nonempty idempotency key")
			}
		})
	}
}

func TestSiteverifyReportsReplayedTokenAsRetry(t *testing.T) {
	var calls atomic.Int32
	firstResponse := make(chan string, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil || r.PostForm.Get("response") != siteverifyToken {
			t.Error("siteverify did not receive the same token on each check")
		}
		if calls.Add(1) == 1 {
			writeSiteverifyBody(t, w, <-firstResponse)
			return
		}
		writeSiteverifyBody(t, w, `{"success":false,"error-codes":["timeout-or-duplicate"]}`)
	}))
	defer srv.Close()

	v := newVerifier(t, testDeps(siteverifyClient(t, srv)))
	in := testInput(t, siteverifyToken)
	firstResponse <- successResponse(t, v, in, testHostname)
	assertSiteverifyResult(t, v, in, verifier.Pass, false)
	in.Seq++
	assertSiteverifyResult(t, v, in, verifier.Retry, false)
	assertSiteverifyCallCount(t, &calls, 2)
}

func TestSiteverifyMetricsAndPrivacy(t *testing.T) {
	responses := make(chan string, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		select {
		case body := <-responses:
			writeSiteverifyBody(t, w, body)
		default:
			t.Error("unexpected additional siteverify request")
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer srv.Close()

	var logs bytes.Buffer
	deps := testDeps(siteverifyClient(t, srv))
	deps.Log = slog.New(slog.NewJSONHandler(&logs, nil))
	deps.Metrics = metrics.NewSet()
	v := newVerifier(t, deps)
	in := testInput(t, siteverifyToken)
	cdata := publicCData(t, v, in)
	for _, tc := range []struct {
		label   string
		body    string
		outcome verifier.Outcome
		wantErr bool
	}{
		{"pass", successResponse(t, v, in, testHostname), verifier.Pass, false},
		{"retry", invalidResponse, verifier.Retry, false},
		{"fail", successResponse(t, v, in, "unexpected.example.test"), verifier.Fail, false},
		{"error", fmt.Sprintf(`{"success":false,"error-codes":[%q]}`, strings.Join([]string{testSecret, siteverifyToken, cdata, in.QueryID}, " ")), verifier.Retry, true},
	} {
		responses <- tc.body
		if err := assertSiteverifyResult(t, v, in, tc.outcome, tc.wantErr); err != nil {
			assertSiteverifyNoDisclosure(t, err.Error(), testSecret, siteverifyToken, cdata, in.QueryID)
		}
	}
	const metricPrefix = `yabot_turnstile_verify_total{`
	registered := deps.Metrics.ListMetricNames()
	series := 0
	for _, name := range registered {
		if strings.HasPrefix(name, metricPrefix) {
			series++
		}
	}
	if series != 4 {
		t.Errorf("verification metric series = %d, want 4", series)
	}
	for _, label := range []string{"pass", "retry", "fail", "error"} {
		metric := metricPrefix + `outcome="` + label + `"}`
		if got := deps.Metrics.GetOrCreateCounter(metric).Get(); got != 1 {
			t.Errorf("metric %s = %d, want 1", metric, got)
		}
	}
	assertSiteverifyNoDisclosure(t, logs.String(), testSecret, siteverifyToken, cdata, in.QueryID)
	assertSiteverifyNoDisclosure(t, strings.Join(registered, "\n"), testSecret, siteverifyToken, cdata, in.QueryID)
}

func writeSiteverifyBody(t *testing.T, w http.ResponseWriter, body string) {
	t.Helper()
	w.Header().Set("Content-Type", "application/json")
	if _, err := io.WriteString(w, body); err != nil {
		t.Error("siteverify response could not be written")
	}
}

func successResponse(t *testing.T, v *turnstile.Verifier, in verifier.CheckInput, host string) string {
	t.Helper()
	return fmt.Sprintf(`{"success":true,"hostname":%q,"action":"guard","cdata":%q,"challenge_ts":%q}`,
		host, publicCData(t, v, in), in.ReceivedAt.Format(time.RFC3339Nano))
}

func assertSiteverifyResult(t *testing.T, v *turnstile.Verifier, in verifier.CheckInput, want verifier.Outcome, wantErr bool) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	got, err := v.Check(ctx, in)
	if got != want || (err != nil) != wantErr {
		t.Fatalf("Check outcome = %d, error present = %t, want %d, %t", got, err != nil, want, wantErr)
	}
	return err
}

func assertSiteverifyCallCount(t *testing.T, calls *atomic.Int32, want int32) {
	t.Helper()
	if got := calls.Load(); got != want {
		t.Fatalf("siteverify calls = %d, want %d", got, want)
	}
}

func assertSiteverifyNoDisclosure(t *testing.T, output string, privateValues ...string) {
	t.Helper()
	for i, value := range privateValues {
		if strings.Contains(output, value) {
			t.Errorf("private field %d was disclosed", i)
		}
	}
}

func TestSiteverifyRetriesOnlyWithOneSecondLeft(t *testing.T) {
	for _, tc := range []struct {
		name   string
		budget time.Duration
		// firstCall is how long the first siteverify call takes.
		firstCall time.Duration
		calls     int32
	}{
		{"one second left", time.Second, 0, 2},
		{"under one second left", 999 * time.Millisecond, 0, 1},
		{"first call leaves under one second", 2 * time.Second, 1500 * time.Millisecond, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Virtual time moves only while the fake transport sleeps.
			synctest.Test(t, func(t *testing.T) {
				var calls atomic.Int32
				client := &http.Client{Transport: timingTransport(func(*http.Request) (*http.Response, error) {
					if calls.Add(1) == 1 {
						time.Sleep(tc.firstCall)
					}
					return timingReply(internalFailure), nil
				})}
				v := newVerifier(t, testDeps(client))
				ctx, cancel := context.WithTimeout(t.Context(), tc.budget)
				defer cancel()
				if got, err := v.Check(ctx, testInput(t, "budget-token")); got != verifier.Retry || err == nil {
					t.Fatalf("Check = %d, %v, want retry with the rejection", got, err)
				}
				assertSiteverifyCallCount(t, &calls, tc.calls)
			})
		})
	}
}

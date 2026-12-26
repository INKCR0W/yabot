package classifier

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func serve(t *testing.T, handler http.HandlerFunc) *Client {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	return New(server.URL + "/")
}

func TestRequestsAndAnswers(t *testing.T) {
	type call struct{ method, path, contentType, body string }
	var got call
	client := serve(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		got = call{r.Method, r.URL.Path, r.Header.Get("Content-Type"), string(body)}
		if r.URL.Path == "/healthz" {
			_, _ = io.WriteString(w, `{"model":"abc","review":true}`)
			return
		}
		_, _ = io.WriteString(w, `{"ad":"unsure","ad_score":0.4,"part":"name","adult":true,"adult_score":0.7,"model":"abc"}`)
	})
	want := Result{Ad: Unsure, AdScore: 0.4, Part: Name, Adult: true, AdultScore: 0.7, Model: "abc"}

	if result, err := client.Check(t.Context(), Message{Text: `say "hi"`, Name: "Mika", Bio: "my bio"}); err != nil || result != want {
		t.Fatalf("Check = %+v, %v", result, err)
	}
	if want := (call{"POST", "/v1/check", "application/json", `{"text":"say \"hi\"","name":"Mika","bio":"my bio"}`}); got != want {
		t.Errorf("check request = %+v, want %+v", got, want)
	}
	if result, err := client.Check(t.Context(), Message{Channel: "shop"}); err != nil || result != want {
		t.Fatalf("Check of a channel = %+v, %v", result, err)
	}
	if want := (call{"POST", "/v1/check", "application/json", `{"text":"","name":"","bio":"","channel":"shop"}`}); got != want {
		t.Errorf("check request = %+v, want %+v", got, want)
	}
	if result, err := client.Review(t.Context(), Message{"text", "Mika", "bio", "shop"}, always); err != nil || result != want {
		t.Fatalf("Review = %+v, %v", result, err)
	}
	if want := (call{"POST", "/v1/review", "application/json", `{"text":"text","name":"Mika","bio":"bio","channel":"shop"}`}); got != want {
		t.Errorf("review request = %+v, want %+v", got, want)
	}
	if health, err := client.Health(t.Context()); err != nil || health != (Health{Model: "abc", Review: true}) {
		t.Fatalf("Health = %+v, %v", health, err)
	}
	if want := (call{method: "GET", path: "/healthz"}); got != want {
		t.Errorf("health request = %+v, want %+v", got, want)
	}
}

func TestAnswerNamesAPartUnlessThereIsNoAd(t *testing.T) {
	for _, answer := range []Result{{Ad: No}, {Ad: Yes, Part: Text}, {Ad: Yes, Part: Name}, {Ad: Unsure, Part: Bio}} {
		answer.Model = "abc"
		client := serve(t, func(w http.ResponseWriter, _ *http.Request) { _ = json.NewEncoder(w).Encode(answer) })
		if result, err := client.Check(t.Context(), Message{Text: "text"}); err != nil || result != answer {
			t.Errorf("Check = %+v, %v, want %+v", result, err, answer)
		}
	}
}

func TestAnswersAreAboutAChannelOnlyIfItWasSent(t *testing.T) {
	want := Result{Ad: Yes, Part: Channel, Model: "abc"}
	client := serve(t, func(w http.ResponseWriter, _ *http.Request) { _ = json.NewEncoder(w).Encode(want) })
	for step, ask := range map[string]func(Message) (Result, error){
		"check":  func(m Message) (Result, error) { return client.Check(t.Context(), m) },
		"review": func(m Message) (Result, error) { return client.Review(t.Context(), m, always) },
	} {
		if result, err := ask(Message{Text: "text", Channel: "shop"}); err != nil || result != want {
			t.Errorf("%s = %+v, %v, want %+v", step, result, err, want)
		}
		if result, err := ask(Message{Text: "text"}); err == nil {
			t.Errorf("%s without a channel = %+v, want an error", step, result)
		}
	}
}

func TestBadAnswersAreErrorsWithoutContent(t *testing.T) {
	const secret = "private words"
	for name, handler := range map[string]http.HandlerFunc{
		"error status": func(w http.ResponseWriter, _ *http.Request) { http.Error(w, secret, http.StatusServiceUnavailable) },
		"not JSON":     func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, secret) },
		"unknown verdict": func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, `{"ad":"`+secret+`","model":"abc"}`)
		},
		"no model":   func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, `{"ad":"no"}`) },
		"no verdict": func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, `{"model":"abc"}`) },
		"no part": func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, `{"ad":"yes","ad_score":0.9,"model":"abc"}`)
		},
		"unsure without a part": func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, `{"ad":"unsure","ad_score":0.4,"model":"abc"}`)
		},
		"unknown part": func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, `{"ad":"yes","ad_score":0.9,"part":"photo","model":"abc"}`)
		},
		"score too high": func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, `{"ad":"yes","part":"text","ad_score":1.5,"model":"abc"}`)
		},
		"negative score": func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, `{"ad":"yes","part":"text","adult_score":-0.1,"model":"abc"}`)
		},
		"too long": func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, `{"ad":"no","model":"`+strings.Repeat("a", maxResponseBytes)+`"}`)
		},
	} {
		t.Run(name, func(t *testing.T) {
			result, err := serve(t, handler).Check(t.Context(), Message{Text: secret})
			if err == nil || result != (Result{}) {
				t.Fatalf("Check = %+v, %v; want an error", result, err)
			}
			if strings.Contains(err.Error(), secret) {
				t.Errorf("error %q contains the message or the answer", err)
			}
		})
	}
}

func TestRedirectsAreNotFollowed(t *testing.T) {
	client := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/elsewhere" {
			t.Error("the message was sent to the redirect target")
			_, _ = io.WriteString(w, `{"ad":"no","model":"abc"}`)
			return
		}
		http.Redirect(w, r, "/elsewhere", http.StatusTemporaryRedirect)
	})
	if _, err := client.Check(t.Context(), Message{Text: "text"}); err == nil {
		t.Error("Check followed a redirect")
	}
}

func TestHealthWithoutModelIsAnError(t *testing.T) {
	client := serve(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "null") })
	if health, err := client.Health(t.Context()); err == nil {
		t.Errorf("Health = %+v, want an error", health)
	}
}

func TestReviewWithoutAIServiceIsNotAnOutage(t *testing.T) {
	for body, want := range map[string]bool{`{"error":"review_disabled"}`: true, `{"error":"review_busy"}`: false, "": false} {
		client := serve(t, func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, body)
		})
		if _, err := client.Review(t.Context(), Message{Text: "text"}, always); err == nil || errors.Is(err, ErrReviewDisabled) != want {
			t.Errorf("answer %q: Review = %v, want ErrReviewDisabled: %t", body, err, want)
		}
	}
}

func TestUnreachableServiceIsAnError(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	server.Close()
	if _, err := New(server.URL).Check(t.Context(), Message{Text: "text"}); err == nil {
		t.Fatal("Check succeeded without a service")
	}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// blocked makes every request wait until its context ends.
func blocked(started *atomic.Int32) *Client {
	client := New("http://127.0.0.1:1")
	client.http.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		started.Add(1)
		<-r.Context().Done()
		return nil, r.Context().Err()
	})
	return client
}

func TestConcurrentRequestsAreLimited(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var started atomic.Int32
		client := blocked(&started)
		ctx, cancel := context.WithCancel(t.Context())
		const calls = 2 * (maxChecks + maxReviews)
		done := make(chan error, calls)
		for range 2 * maxChecks {
			go func() {
				_, err := client.Check(ctx, Message{Text: "text"})
				done <- err
			}()
		}
		synctest.Wait()
		if n := started.Load(); n != maxChecks {
			t.Errorf("%d checks started, want %d", n, maxChecks)
		}
		// Reviews have their own limit and do not wait for checks.
		for range 2 * maxReviews {
			go func() {
				_, err := client.Review(ctx, Message{Text: "text"}, always)
				done <- err
			}()
		}
		synctest.Wait()
		if n := started.Load() - maxChecks; n != maxReviews {
			t.Errorf("%d reviews started, want %d", n, maxReviews)
		}
		cancel()
		for range calls {
			if err := <-done; err == nil {
				t.Error("a canceled request succeeded")
			}
		}
		synctest.Wait()
		if len(client.checks) != 0 || len(client.reviews) != 0 {
			t.Errorf("%d check and %d review slots still taken", len(client.checks), len(client.reviews))
		}
	})
}

func TestReviewIsNotSentOnceStale(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var started atomic.Int32
		client := blocked(&started)
		others, cancel := context.WithCancel(t.Context())
		for range maxReviews {
			go func() { _, _ = client.Review(others, Message{Text: "text"}, always) }()
		}
		synctest.Wait()
		var isStale atomic.Bool
		done := make(chan error, 1)
		go func() {
			_, err := client.Review(t.Context(), Message{Text: "text"}, func() bool { return !isStale.Load() })
			done <- err
		}()
		synctest.Wait()
		isStale.Store(true)
		cancel()
		if err := <-done; !errors.Is(err, ErrStale) {
			t.Errorf("Review = %v, want ErrStale", err)
		}
		if n := started.Load(); n != maxReviews {
			t.Errorf("%d reviews sent, want %d", n, maxReviews)
		}
		synctest.Wait()
		if n := len(client.reviews); n != 0 {
			t.Errorf("%d review slots still taken", n)
		}
	})
}

func TestRequestsTimeOut(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var started atomic.Int32
		client := blocked(&started)
		for name, test := range map[string]struct {
			call func() error
			want time.Duration
		}{
			"check":  {func() error { _, err := client.Check(t.Context(), Message{Text: "text"}); return err }, checkTimeout},
			"review": {func() error { _, err := client.Review(t.Context(), Message{Text: "text"}, always); return err }, reviewTimeout},
			"health": {func() error { _, err := client.Health(t.Context()); return err }, healthTimeout},
		} {
			start := time.Now()
			if err := test.call(); err == nil || time.Since(start) != test.want {
				t.Errorf("%s ended after %v with %v, want a timeout after %v", name, time.Since(start), err, test.want)
			}
		}
	})
}

func TestResultFieldNames(t *testing.T) {
	// The Mini App reads the same names.
	raw, err := json.Marshal(Result{Ad: Yes, AdScore: 0.5, Part: Bio, Adult: true, AdultScore: 0.25, Profile: true, Model: "m"})
	if want := `{"ad":"yes","ad_score":0.5,"part":"bio","adult":true,"adult_score":0.25,"profile":true,"model":"m"}`; err != nil || string(raw) != want {
		t.Errorf("Result = %s, %v; want %s", raw, err, want)
	}
}

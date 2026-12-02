package turnstile_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/INKCR0W/yabot/internal/platform/i18n"
	"github.com/INKCR0W/yabot/internal/verifier"
	"github.com/INKCR0W/yabot/internal/verifier/turnstile"
)

const (
	testSiteKey  = "site-key-for-test"
	testSecret   = "siteverify-secret-for-test"
	testHostname = "guard.example.test"
)

func testDeps(client *http.Client) turnstile.Deps {
	return turnstile.Deps{
		SiteKey: testSiteKey, Secret: testSecret, Hostname: testHostname,
		HMACKey: []byte("0123456789abcdef0123456789abcdef"), Timeout: 3 * time.Second,
		Concurrency: 2, Catalog: i18n.New(i18n.Deps{}), HTTPClient: client,
	}
}

func newVerifier(t *testing.T, deps turnstile.Deps) *turnstile.Verifier {
	t.Helper()
	v, err := turnstile.New(deps)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func testInput(t *testing.T, token string) verifier.CheckInput {
	t.Helper()
	payload, err := json.Marshal(map[string]string{"token": token})
	if err != nil {
		t.Fatal(err)
	}
	return verifier.CheckInput{
		ChatID: -100123, UserID: 456, QueryID: "query-for-test", Seq: 3,
		ReceivedAt: time.Date(2026, time.January, 2, 3, 4, 5, int(123*time.Millisecond), time.UTC),
		Payload:    payload,
	}
}

func publicCData(t *testing.T, v *turnstile.Verifier, in verifier.CheckInput) string {
	t.Helper()
	challenge, err := v.Begin(t.Context(), verifier.BeginInput{ChatID: in.ChatID, UserID: in.UserID, QueryID: in.QueryID})
	if err != nil {
		t.Fatal(err)
	}
	if challenge.Kind != "turnstile" || v.Kind() != challenge.Kind {
		t.Fatalf("unexpected challenge or verifier kind: %q, %q", challenge.Kind, v.Kind())
	}
	var public map[string]string
	if err := json.Unmarshal(challenge.Public, &public); err != nil {
		t.Fatal(err)
	}
	if len(public) != 3 || public["site_key"] != testSiteKey || public["action"] != "guard" {
		t.Fatalf("unexpected public challenge: %s", challenge.Public)
	}
	return public["cdata"]
}

func TestBeginBindsCDataToApplication(t *testing.T) {
	v := newVerifier(t, testDeps(nil))
	base := testInput(t, "token-for-test")
	const expected = "e514skxcOtxABhC5nQ_v60"
	for range 2 {
		if got := publicCData(t, v, base); got != expected {
			t.Errorf("cdata = %q, want %q", got, expected)
		}
	}
	pattern := regexp.MustCompile(`^[A-Za-z0-9_-]{22}$`)
	seen := map[string]string{expected: "base"}
	cases := []struct {
		name           string
		chatID, userID int64
		queryID        string
	}{
		{"chat sign", -base.ChatID, base.UserID, base.QueryID},
		{"user", base.ChatID, base.UserID + 1, base.QueryID},
		{"query", base.ChatID, base.UserID, base.QueryID + "|other"},
		{"first ID boundary", -10, 234, "5|query"},
		{"shifted first ID boundary", -102, 34, "5|query"},
		{"shifted query boundary", -102, 345, "|query"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := publicCData(t, v, verifier.CheckInput{ChatID: tc.chatID, UserID: tc.userID, QueryID: tc.queryID})
			if !pattern.MatchString(got) {
				t.Errorf("cdata = %q, want 22 base64url characters", got)
			}
			if earlier, ok := seen[got]; ok {
				t.Errorf("cdata matches distinct input %q", earlier)
			}
			seen[got] = tc.name
		})
	}
}

func TestCheckValidatesBindingBeforeTimestamp(t *testing.T) {
	in := testInput(t, "token-for-test")
	cdata := publicCData(t, newVerifier(t, testDeps(nil)), in)
	oldest := in.ReceivedAt.Add(-60 * time.Second)
	cases := []struct {
		name      string
		overrides map[string]any
		want      verifier.Outcome
		wantErr   bool
	}{
		{"exactly at timestamp boundary", map[string]any{"challenge_ts": oldest.Format(time.RFC3339Nano)}, verifier.Pass, false},
		{"one millisecond too old", map[string]any{"challenge_ts": oldest.Add(-time.Millisecond).Format(time.RFC3339Nano)}, verifier.Retry, false},
		{"missing timestamp", map[string]any{"challenge_ts": nil}, verifier.Retry, true},
		{"invalid timestamp", map[string]any{"challenge_ts": "not-a-timestamp"}, verifier.Retry, true},
		{"numeric timestamp", map[string]any{"challenge_ts": 123}, verifier.Retry, true},
		{"hostname mismatch", map[string]any{"hostname": "wrong.example.test"}, verifier.Fail, false},
		{"uppercase hostname", map[string]any{"hostname": strings.ToUpper(testHostname)}, verifier.Pass, false},
		{"action mismatch", map[string]any{"action": "GUARD"}, verifier.Fail, false},
		{"cdata mismatch", map[string]any{"cdata": strings.Repeat("A", len(cdata))}, verifier.Fail, false},
		{"cdata missing", map[string]any{"cdata": nil}, verifier.Fail, false},
		{"binding precedes invalid timestamp", map[string]any{"hostname": "wrong.example.test", "challenge_ts": "not-a-timestamp"}, verifier.Fail, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reply := map[string]any{
				"success": true, "hostname": testHostname, "action": "guard", "cdata": cdata,
				"challenge_ts": in.ReceivedAt.Format(time.RFC3339Nano),
			}
			for field, value := range tc.overrides {
				if value == nil {
					delete(reply, field)
				} else {
					reply[field] = value
				}
			}
			body, err := json.Marshal(reply)
			if err != nil {
				t.Fatal(err)
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if _, err := w.Write(body); err != nil {
					t.Error(err)
				}
			}))
			t.Cleanup(server.Close)
			outcome, err := newVerifier(t, testDeps(siteverifyClient(t, server))).Check(t.Context(), in)
			if outcome != tc.want || (err != nil) != tc.wantErr {
				t.Errorf("Check() = (%v, %v), want (%v, error: %t)", outcome, err, tc.want, tc.wantErr)
			}
		})
	}
}

func TestCheckIdempotencyKeyBindsReservationAndToken(t *testing.T) {
	type request struct {
		key string
		err error
	}
	keys := make(chan request, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		err := r.ParseForm()
		select {
		case keys <- request{key: r.PostForm.Get("idempotency_key"), err: err}:
		default:
			t.Error("unexpected additional siteverify request")
		}
		if _, err := io.WriteString(w, `{"success":false,"error-codes":["invalid-input-response"]}`); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(server.Close)
	v := newVerifier(t, testDeps(siteverifyClient(t, server)))
	const token = "token-for-test"
	base := testInput(t, token)
	const expected = "c20ad88f-c5b4-5fbc-a986-8ab2a444b341"
	pattern := regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-5[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	seen := map[string]string{expected: "base"}
	cases := []struct {
		name, token, query string
		seq                uint32
		wantSame           bool
	}{
		{"base", token, base.QueryID, base.Seq, true},
		{"repeat", token, base.QueryID, base.Seq, true},
		{"other token", token + "|other", base.QueryID, base.Seq, false},
		{"other sequence", token, base.QueryID, base.Seq + 1, false},
		{"other query", token, base.QueryID + "|other", base.Seq, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := testInput(t, tc.token)
			in.QueryID, in.Seq = tc.query, tc.seq
			if outcome, err := v.Check(t.Context(), in); outcome != verifier.Retry || err != nil {
				t.Fatalf("Check() = (%v, %v), want (Retry, nil)", outcome, err)
			}
			select {
			case sent := <-keys:
				if sent.err != nil {
					t.Fatal(sent.err)
				}
				if !pattern.MatchString(sent.key) {
					t.Errorf("key = %q, want UUIDv5", sent.key)
				}
				if tc.wantSame {
					if sent.key != expected {
						t.Errorf("key = %q, want %q", sent.key, expected)
					}
					return
				}
				if earlier, ok := seen[sent.key]; ok {
					t.Errorf("key matches distinct input %q", earlier)
				}
				seen[sent.key] = tc.name
			default:
				t.Fatal("missing siteverify request")
			}
		})
	}
}

func TestCheckRejectsInvalidPayloadWithoutRequest(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		if _, err := io.WriteString(w, `{"success":false,"error-codes":["invalid-input-response"]}`); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(server.Close)
	v := newVerifier(t, testDeps(siteverifyClient(t, server)))
	cases := []struct{ name, payload string }{
		{"malformed", `{"token":`},
		{"array", `["token"]`},
		{"missing token", `{}`},
		{"incorrect token field", `{"TOKEN":"a"}`},
		{"empty token", `{"token":""}`},
		{"null token", `{"token":null}`},
		{"numeric token", `{"token":42}`},
		{"oversized token in bytes", `{"token":"` + strings.Repeat("é", 1024) + `a"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := testInput(t, "token-for-test")
			in.Payload = json.RawMessage(tc.payload)
			if outcome, err := v.Check(t.Context(), in); outcome != verifier.Retry || err != nil {
				t.Errorf("Check() = (%v, %v), want (Retry, nil)", outcome, err)
			}
			if got := requests.Load(); got != 0 {
				t.Errorf("siteverify requests = %d, want none", got)
			}
		})
	}
	if outcome, err := v.Check(t.Context(), testInput(t, strings.Repeat("é", 1024))); outcome != verifier.Retry || err != nil {
		t.Errorf("Check() = (%v, %v), want (Retry, nil)", outcome, err)
	}
	if got := requests.Load(); got != 1 {
		t.Errorf("siteverify requests = %d, want one for the valid payload", got)
	}
}

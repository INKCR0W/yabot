package guard

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/a0love/yabot/internal/platform/dispatch"
	"github.com/a0love/yabot/internal/platform/sender"
	"github.com/a0love/yabot/internal/platform/store"
	"github.com/a0love/yabot/internal/platform/telegram"
	"github.com/a0love/yabot/internal/tenant/chats"
	"github.com/a0love/yabot/internal/verifier"
)

const (
	apiChat       int64 = -109
	apiUser       int64 = 70
	apiQuery            = "join-query"
	apiSubmitBody       = `{"attempt":1,"payload":{"token":"fixture-token"}}`
	apiReportBody       = `{"attempt":1,"code":"600010","phase":"challenge"}`
)

type apiVerifier struct {
	kind  string
	begin func(context.Context, verifier.BeginInput) (verifier.Challenge, error)
	check func(context.Context, verifier.CheckInput) (verifier.Outcome, error)
}

func (v apiVerifier) Kind() string {
	if v.kind != "" {
		return v.kind
	}
	return "test"
}

func (v apiVerifier) Begin(ctx context.Context, in verifier.BeginInput) (verifier.Challenge, error) {
	if v.begin != nil {
		return v.begin(ctx, in)
	}
	return verifier.Challenge{Kind: v.Kind(), Public: json.RawMessage(`{"site_key":"fixture-key"}`)}, nil
}

func (v apiVerifier) Check(ctx context.Context, in verifier.CheckInput) (verifier.Outcome, error) {
	if v.check != nil {
		return v.check(ctx, in)
	}
	return verifier.Retry, nil
}

func guardVerifierRegistry(t *testing.T, verifiers ...verifier.Verifier) *verifier.Registry {
	t.Helper()
	registry := new(verifier.Registry)
	for _, v := range verifiers {
		if err := registry.Register(v); err != nil {
			t.Fatal(err)
		}
	}
	return registry
}

type guardAPITestChats struct {
	flowChatView
	title string
}

func (c guardAPITestChats) State(chat int64) (chats.ChatSnapshot, bool) {
	return chats.ChatSnapshot{ChatID: chat, Title: c.title, State: chats.Active}, true
}

func newGuardAPITest(t *testing.T) *runtimeHarness {
	t.Helper()
	return newRuntime(t, func(d *Deps, _ *dispatch.Deps) {
		d.Verifiers = guardVerifierRegistry(t, apiVerifier{})
		d.Chats = guardAPITestChats{title: "Snapshot title"}
	})
}

func (r *runtimeHarness) guardRequest(ctx context.Context, endpoint, query string, authDate time.Time, body string) *httptest.ResponseRecorder {
	return r.guardRequestFor(ctx, endpoint, apiChat, apiUser, query, authDate, body)
}

func (r *runtimeHarness) guardRequestFor(ctx context.Context, endpoint string, chat, user int64, query string, authDate time.Time, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/v1/guard/"+endpoint, strings.NewReader(body))
	req.Header.Set("Authorization", "tma "+guardAuthData(chat, user, query, authDate))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.http.ServeHTTP(w, req)
	return w
}

func guardAuthData(chat, user int64, query string, authDate time.Time) string {
	data := url.Values{
		"auth_date": {strconv.FormatInt(authDate.Unix(), 10)},
		"user":      {fmt.Sprintf(`{"id":%d,"language_code":"en"}`, user)},
	}
	if chat != 0 {
		data.Set("chat", fmt.Sprintf(`{"id":%d,"title":"Untrusted title"}`, chat))
	}
	if query != "" {
		data.Set("chat_join_request_query_id", query)
	}
	var lines []string
	for _, key := range []string{"auth_date", "chat", "chat_join_request_query_id", "user"} {
		if data.Has(key) {
			lines = append(lines, key+"="+data.Get(key))
		}
	}
	mac := hmac.New(sha256.New, []byte("WebAppData"))
	mac.Write([]byte(runtimeBotToken))
	signature := hmac.New(sha256.New, mac.Sum(nil))
	signature.Write([]byte(strings.Join(lines, "\n")))
	data.Set("hash", hex.EncodeToString(signature.Sum(nil)))
	return data.Encode()
}

func (r *runtimeHarness) guardRoundTrip(endpoint, query string, authDate time.Time, body string) *httptest.ResponseRecorder {
	ctx, cancel := context.WithTimeout(r.t.Context(), runtimeWait)
	defer cancel()
	return r.guardRequest(ctx, endpoint, query, authDate, body)
}

func (r *runtimeHarness) startGuardRequest(endpoint, query, body string) <-chan *httptest.ResponseRecorder {
	out := make(chan *httptest.ResponseRecorder, 1)
	go func() { out <- r.guardRoundTrip(endpoint, query, r.clock.Now(), body) }()
	return out
}

func assertGuardJSON(t *testing.T, response *httptest.ResponseRecorder, status int, want string) {
	t.Helper()
	var gotJSON, wantJSON any
	if err := json.Unmarshal([]byte(want), &wantJSON); err != nil {
		t.Fatalf("invalid expected JSON: %v", err)
	}
	if err := json.Unmarshal(response.Body.Bytes(), &gotJSON); err != nil {
		t.Fatalf("invalid JSON response: %v (%q)", err, response.Body.String())
	}
	if response.Code != status || !reflect.DeepEqual(gotJSON, wantJSON) {
		t.Fatalf("got %d %s, want %d %s", response.Code, response.Body.String(), status, want)
	}
}

func assertGuardError(t *testing.T, response *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	messages := map[string]string{
		"bad_request":  "Invalid request.",
		"unauthorized": "Authentication failed.",
		"not_found":    "Not found.",
		"conflict":     "The content has changed. Refresh and try again.",
		"busy":         "The server is busy. Try again later.",
		"internal":     "Internal server error.",
	}
	assertGuardJSON(t, response, status, fmt.Sprintf(`{"error":{"code":%q,"message":%q}}`, code, messages[code]))
}

func openJSON(state State, resultJSON, title string, remaining, attempt, maxAttempts int, challengeJSON string) string {
	return fmt.Sprintf(`{"state":%q,"result":%s,"language":"","chat":{"title":%q},"remaining_sec":%d,"attempt":%d,"max_attempts":%d%s}`,
		state, resultJSON, title, remaining, attempt, maxAttempts, challengeJSON)
}

const guardTestChallengeJSON = `,"challenge":{"kind":"test","public":{"site_key":"fixture-key"}}`

func guardAPISession(r *runtimeHarness, state State) Session {
	now := r.clock.Now()
	return Session{Chat: apiChat, User: apiUser, QueryID: apiQuery, ReqDate: now.Unix(), RecvAt: now,
		UpdateID: 1, Seq: 1, State: state, Opened: state != StatePresenting, Inflight: state == StateVerifying,
		PresentBy: now.Add(8 * time.Second), Deadline: now.Add(90 * time.Second)}
}

func seedGuardAPISession(r *runtimeHarness, s Session) {
	k := keyOf(s.Chat, s.User)
	r.onShard(k, func(sh *dispatch.Shard) {
		r.g.shards.Get(sh).sessions[k] = activeSession{Session: s}
	})
}

func TestGuardOpenReturnsApplicantLanguagePreference(t *testing.T) {
	for _, tc := range []struct{ name, language string }{
		{"follow Telegram", ""},
		{"Chinese", "zh"},
		{"English", "en"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRuntime(t, func(d *Deps, _ *dispatch.Deps) {
				d.Verifiers = guardVerifierRegistry(t, apiVerifier{})
				d.UserLanguage = func(userID int64) string {
					if userID == apiUser {
						return tc.language
					}
					return ""
				}
			})
			seedGuardAPISession(r, guardAPISession(r, StatePresented))

			response := r.guardRoundTrip("open", apiQuery, r.clock.Now(), "{}")
			if response.Code != http.StatusOK {
				t.Fatalf("open returned %d: %s", response.Code, response.Body)
			}
			var body struct {
				Language *string `json:"language"`
			}
			if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			if body.Language == nil || *body.Language != tc.language {
				t.Errorf("open response language = %s, want %q", response.Body, tc.language)
			}
		})
	}
}

func TestGuardAPIVerifyingAndDecidingResponses(t *testing.T) {
	for _, tc := range []struct {
		name               string
		state              State
		decision           Decision
		openResult, result string
	}{
		{"verifying", StateVerifying, "", "null", ""},
		{"approving", StateDeciding, DecisionApprove, `"approved"`, "processing"},
		{"declining", StateDeciding, DecisionDecline, `"declined"`, "declined"},
		{"queueing", StateDeciding, DecisionQueue, `"queued"`, "queued"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newGuardAPITest(t)
			s := guardAPISession(r, tc.state)
			s.Attempts, s.Decision = 1, tc.decision
			s.Deadline = s.Deadline.Add(125 * time.Millisecond)
			seedGuardAPISession(r, s)
			challenge := ""
			if tc.state == StateVerifying {
				challenge = guardTestChallengeJSON
			}
			assertGuardJSON(t, r.guardRoundTrip("open", apiQuery, r.clock.Now(), "{}"), 200,
				openJSON(tc.state, tc.openResult, "Snapshot title", 91, 2, 3, challenge))
			for _, op := range []struct{ endpoint, body string }{
				{"submit", strings.Replace(apiSubmitBody, "1", "2", 1)},
				{"report", strings.Replace(apiReportBody, "1", "2", 1)},
			} {
				body := op.body
				if tc.state == StateDeciding {
					body = strings.Replace(body, "2", "99", 1)
				}
				response := r.guardRoundTrip(op.endpoint, apiQuery, r.clock.Now(), body)
				if tc.state == StateVerifying {
					assertGuardError(t, response, 409, "conflict")
				} else {
					assertGuardJSON(t, response, 200, fmt.Sprintf(`{"result":%q}`, tc.result))
				}
			}
			if tc.state == StateVerifying {
				assertGuardAPIErrorCount(t, r, "conflict", 2)
			}
			assertFlowEmpty(t, r.writes)
			assertFlowEmpty(t, r.sends)
		})
	}
}

func TestGuardAPIRecentHistoryResults(t *testing.T) {
	r := newGuardAPITest(t)
	db := newGuardTestStore(t)
	now := r.clock.Now()
	closed := guardAPISession(r, StateClosed)
	closed.ReqDate = now.Add(-2 * time.Hour).Unix()
	writeGuardOp(t, db, newSessionWrites(db).closeOp(closed, ResultApproved, now.Add(-time.Minute)))
	history := readGuardRecentHistory(t, db, now.Add(-time.Hour))
	if len(history) != 1 {
		t.Fatalf("recent history = %+v", history)
	}
	row := history[0]
	k := keyOf(row.Chat, row.User)
	active := guardAPISession(r, StatePresented)
	active.QueryID = "another-active-query"
	seedGuardAPISession(r, active)
	for _, tc := range []struct {
		result Result
		want   string
	}{
		{row.Result, "approved"}, {ResultDeclined, "declined"}, {ResultQueued, "queued"},
		{ResultExpired, "expired"}, {ResultMissed, "expired"}, {ResultWithdrawn, "expired"},
		{ResultSuperseded, "expired"}, {ResultChatClosed, "expired"},
		{ResultBotLostRights, "error"}, {ResultError, "error"}, {Result("unknown"), "error"},
	} {
		t.Run(string(tc.result), func(t *testing.T) {
			r.onShard(k, func(sh *dispatch.Shard) {
				r.g.shards.Get(sh).recent.put(k, recentApplication{
					Order: row.Order, RecvMilli: row.RecvAt.UnixMilli(), QueryHash: row.QueryHash, Result: tc.result,
				}, now)
			})
			assertGuardJSON(t, r.guardRoundTrip("open", apiQuery, now, "{}"), 200,
				openJSON(StateClosed, strconv.Quote(tc.want), "Snapshot title", 0, 0, 3, ""))
			assertGuardJSON(t, r.guardRoundTrip("submit", apiQuery, now, strings.Replace(apiSubmitBody, "1", "99", 1)), 200,
				fmt.Sprintf(`{"result":%q}`, tc.want))
			assertGuardJSON(t, r.guardRoundTrip("report", apiQuery, now, strings.Replace(apiReportBody, "1", "99", 1)), 200,
				fmt.Sprintf(`{"result":%q}`, tc.want))
			assertGuardError(t, r.guardRoundTrip("open", apiQuery, now.Add(-time.Hour-time.Second), "{}"), 401, "unauthorized")
		})
	}
	assertGuardJSON(t, r.guardRoundTrip("open", active.QueryID, now, "{}"), 200,
		openJSON(StatePresented, "null", "Snapshot title", 90, 1, 3, guardTestChallengeJSON))
}

func TestGuardAPIRequiresMatchingApplication(t *testing.T) {
	r := newGuardAPITest(t)
	now := r.clock.Now()
	for _, op := range []struct{ endpoint, body string }{
		{"open", "{}"}, {"submit", apiSubmitBody}, {"report", apiReportBody},
	} {
		assertGuardError(t, r.guardRoundTrip(op.endpoint, apiQuery, now, op.body), 404, "not_found")
	}
	seedGuardAPISession(r, guardAPISession(r, StatePresented))
	for _, op := range []struct{ endpoint, body string }{
		{"open", "{}"}, {"submit", apiSubmitBody}, {"report", apiReportBody},
	} {
		for _, scope := range []struct {
			chat, user int64
			query      string
		}{
			{apiChat, apiUser, "different-query"},
			{apiChat, apiUser + 1, apiQuery},
			{apiChat - 1, apiUser, apiQuery},
			{0, apiUser, apiQuery},
			{apiChat, apiUser, ""},
		} {
			ctx, cancel := context.WithTimeout(t.Context(), runtimeWait)
			response := r.guardRequestFor(ctx, op.endpoint, scope.chat, scope.user, scope.query, now, op.body)
			cancel()
			assertGuardError(t, response, 404, "not_found")
		}
	}
	assertGuardAPIErrorCount(t, r, "not_found", 18)
	assertFlowEmpty(t, r.writes)
}

func TestGuardOpenHonorsBothAuthenticationBoundaries(t *testing.T) {
	r := newGuardAPITest(t)
	now := r.clock.Now()
	for _, tc := range []struct {
		name                string
		requestAge, authAge time.Duration
		ok                  bool
	}{
		{"request-boundary", 0, time.Minute, true},
		{"before-request-boundary", 0, time.Minute + time.Second, false},
		{"age-boundary", time.Hour, time.Hour, true},
		{"past-age-boundary", time.Hour, time.Hour + time.Second, false},
		{"platform-future-boundary", 0, -2 * time.Minute, true},
		{"past-platform-future-boundary", 0, -2*time.Minute - time.Second, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := guardAPISession(r, StatePresented)
			s.ReqDate = now.Add(-tc.requestAge).Unix()
			seedGuardAPISession(r, s)
			response := r.guardRoundTrip("open", apiQuery, now.Add(-tc.authAge), "{}")
			if tc.ok {
				assertGuardJSON(t, response, 200,
					openJSON(StatePresented, "null", "Snapshot title", 90, 1, 3, guardTestChallengeJSON))
			} else {
				assertGuardError(t, response, 401, "unauthorized")
			}
		})
	}
	s := guardAPISession(r, StateDeciding)
	s.Decision = DecisionQueue
	seedGuardAPISession(r, s)
	for _, op := range []struct{ endpoint, body string }{{"submit", apiSubmitBody}, {"report", apiReportBody}} {
		assertGuardJSON(t, r.guardRoundTrip(op.endpoint, apiQuery, now.Add(-2*time.Hour), op.body), 200, `{"result":"queued"}`)
	}
}

func TestGuardOpenCommitsBeforeReplyAndInvalidatesOnlyLatePresentation(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{{"committed", nil}, {"aborted", store.ErrAborted}} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := newGuardAPITest(t)
				receipt := r.accept(apiChat, apiUser, 1, apiQuery)
				r.write().done(nil)
				assertApplicationsAck(t, receipt)
				presentation := r.send()
				open := r.startGuardRequest("open", apiQuery, "{}")
				write := r.write()
				synctest.Wait()
				assertFlowEmpty(t, open)
				write.done(tc.err)
				response := takeRuntime(t, open)
				if tc.err == nil {
					assertGuardJSON(t, response, 200,
						openJSON(StatePresented, "null", "Snapshot title", 300, 1, 3, guardTestChallengeJSON))
				} else {
					assertGuardError(t, response, 503, "busy")
					assertGuardAPIErrorCount(t, r, "busy", 1)
				}
				presentation.Done(flowResult(telegram.Done, telegram.RequestMissing))
				synctest.Wait()
				if tc.err == nil {
					assertFlowEmpty(t, r.writes)
					if count := r.metrics.GetOrCreateCounter("yabot_guard_stale_event_total").Get(); count != 1 {
						t.Fatalf("stale presentation completions = %d, want 1", count)
					}
				} else {
					r.write().done(nil)
					synctest.Wait()
					assertGuardJSON(t, r.guardRoundTrip("open", apiQuery, r.clock.Now(), "{}"), 200,
						openJSON(StateClosed, `"expired"`, "Snapshot title", 0, 0, 3, ""))
				}
			})
		})
	}
}

func TestGuardOpenUsesCurrentVerifierAndEmptyTitleWithoutSnapshot(t *testing.T) {
	r := newRuntime(t, func(d *Deps, _ *dispatch.Deps) {
		d.Chats = flowChatView(chats.NoRecord)
		d.Verifiers = guardVerifierRegistry(t, apiVerifier{})
	})
	s := guardAPISession(r, StatePresented)
	s.Deadline = r.clock.Now().Add(125 * time.Millisecond)
	seedGuardAPISession(r, s)
	assertGuardJSON(t, r.guardRoundTrip("open", apiQuery, r.clock.Now(), "{}"), 200,
		openJSON(StatePresented, "null", "", 1, 1, 3, guardTestChallengeJSON))

	begin := make(chan verifier.BeginInput, 1)
	r = newRuntime(t, func(d *Deps, _ *dispatch.Deps) {
		selected := apiVerifier{kind: "test-alt", begin: func(_ context.Context, in verifier.BeginInput) (verifier.Challenge, error) {
			begin <- in
			return verifier.Challenge{Kind: "test-alt", Public: json.RawMessage(`{"site_key":"alternate-key"}`)}, nil
		}}
		d.Verifiers = guardVerifierRegistry(t, apiVerifier{}, selected)
	})
	seedGuardAPISession(r, guardAPISession(r, StatePresented))
	patchRuntimeSettings(t, r, apiChat, "verifier", `"test-alt"`)
	patchRuntimeSettings(t, r, apiChat, "max_attempts", "5")
	assertGuardJSON(t, r.guardRoundTrip("open", apiQuery, r.clock.Now(), "{}"), 200,
		openJSON(StatePresented, "null", "", 90, 1, 5, `,"challenge":{"kind":"test-alt","public":{"site_key":"alternate-key"}}`))
	if got := takeRuntime(t, begin); got != (verifier.BeginInput{ChatID: apiChat, UserID: apiUser, QueryID: apiQuery}) {
		t.Fatalf("challenge bound to %+v", got)
	}
}

func TestGuardOpenBeginFailureReturnsLocalizedInternalError(t *testing.T) {
	r := newRuntime(t, func(d *Deps, _ *dispatch.Deps) {
		d.Verifiers = guardVerifierRegistry(t, apiVerifier{begin: func(context.Context, verifier.BeginInput) (verifier.Challenge, error) {
			return verifier.Challenge{}, errors.New("sensitive verifier error")
		}})
	})
	seedGuardAPISession(r, guardAPISession(r, StatePresented))
	assertGuardError(t, r.guardRoundTrip("open", apiQuery, r.clock.Now(), "{}"), 500, "internal")
	assertGuardAPIErrorCount(t, r, "internal", 1)
	assertFlowEmpty(t, r.writes)
}

func assertGuardAPIErrorCount(t *testing.T, r *runtimeHarness, code string, want uint64) {
	t.Helper()
	counter := r.metrics.GetOrCreateCounter(`yabot_guard_api_errors_total{code="` + code + `"}`)
	if got := counter.Get(); got != want {
		t.Fatalf("API errors with code %q = %d, want %d", code, got, want)
	}
}

func TestAPICallDeliversOnlyFirstResponse(t *testing.T) {
	call := &apiCall{response: make(chan apiResponse, 1), grant: make(chan checkGrant, 1)}
	call.finish(resultResponse(resultBody{Result: "approved"}))
	select {
	case response := <-call.response:
		if response.status != http.StatusOK || response.body != (resultBody{Result: "approved"}) {
			t.Fatalf("first response = %+v", response)
		}
	default:
		t.Fatal("first response was not delivered")
	}
	select {
	case _, ok := <-call.grant:
		if ok {
			t.Fatal("unexpected grant")
		}
	default:
		t.Fatal("grant channel was not closed")
	}
	call.finish(busyResponse())
	assertFlowEmpty(t, call.response)
}

func TestGuardAPIStrictRequestBodies(t *testing.T) {
	r := newGuardAPITest(t)
	for _, tc := range []struct{ name, endpoint, body string }{
		{"missing_open", "open", ""},
		{"null_open", "open", "null"},
		{"unknown_open_field", "open", `{"extra":1}`},
		{"multiple_values", "open", "{} {}"},
		{"missing_attempt", "submit", `{"payload":{}}`},
		{"string_attempt", "submit", `{"attempt":"1","payload":{}}`},
		{"missing_payload", "submit", `{"attempt":1}`},
		{"unknown_submit_field", "submit", `{"attempt":1,"payload":{},"extra":1}`},
		{"large_payload", "submit", `{"attempt":1,"payload":"` + strings.Repeat("x", 16<<10-1) + `"}`},
		{"large_body", "submit", `{"attempt":1,"payload":"` + strings.Repeat("x", 64<<10) + `"}`},
		{"empty_code", "report", `{"attempt":1,"code":"","phase":"load"}`},
		{"invalid_code", "report", `{"attempt":1,"code":"bad code","phase":"load"}`},
		{"long_code", "report", `{"attempt":1,"code":"` + strings.Repeat("x", 65) + `","phase":"load"}`},
		{"invalid_prior_code", "report", `{"attempt":1,"code":"600010","prior_code":"bad code","phase":"load"}`},
		{"long_prior_code", "report", `{"attempt":1,"code":"600010","prior_code":"` + strings.Repeat("x", 65) + `","phase":"load"}`},
		{"invalid_phase", "report", `{"attempt":1,"code":"600010","phase":"retry"}`},
		{"unknown_report_field", "report", `{"attempt":1,"code":"600010","phase":"load","extra":1}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assertGuardError(t, r.guardRoundTrip(tc.endpoint, apiQuery, r.clock.Now(), tc.body), 400, "bad_request")
		})
	}
	payloadAtLimit := `{"attempt":1,"payload":"` + strings.Repeat("x", 16<<10-2) + `"}`
	assertGuardError(t, r.guardRoundTrip("submit", apiQuery, r.clock.Now(), payloadAtLimit), 404, "not_found")
	assertFlowEmpty(t, r.writes)
}

func TestGuardAPIStrictRequestBodiesWithoutJoinQuery(t *testing.T) {
	r := newGuardAPITest(t)
	for _, tc := range []struct{ name, endpoint, body string }{
		{"numeric_ticket", "open", `{"ticket":5}`},
		{"unknown_open_field", "open", `{"ticket":"t","extra":1}`},
		{"missing_payload", "submit", `{"attempt":1,"ticket":"t"}`},
		{"missing_attempt", "submit", `{"payload":{},"ticket":"t"}`},
		{"invalid_phase", "report", `{"attempt":1,"code":"600010","phase":"retry","ticket":"t"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), runtimeWait)
			defer cancel()
			assertGuardError(t, r.guardRequestFor(ctx, tc.endpoint, 0, apiUser, "", r.clock.Now(), tc.body), 400, "bad_request")
		})
	}
	assertFlowEmpty(t, r.writes)
}

func TestGuardAPIRejectsFullInboxAndMailbox(t *testing.T) {
	const tickets = 2
	k := keyOf(apiChat, apiUser)
	verify := func(t *testing.T, r *runtimeHarness, reason string) {
		t.Helper()
		for _, op := range []struct{ endpoint, body string }{
			{"open", "{}"}, {"submit", apiSubmitBody}, {"report", apiReportBody},
		} {
			assertGuardError(t, r.guardRoundTrip(op.endpoint, apiQuery, r.clock.Now(), op.body), 503, "busy")
		}
		assertGuardAPIErrorCount(t, r, "busy", 3)
		counter := r.metrics.GetOrCreateCounter(`yabot_guard_events_total{reason="` + reason + `"}`)
		if got := counter.Get(); got != 3 {
			t.Fatalf("rejections for %q = %d, want 3", reason, got)
		}
	}
	t.Run("inbox", func(t *testing.T) {
		r := newRuntime(t, func(_ *Deps, d *dispatch.Deps) {
			d.Inbox, d.TicketsPerShard = 1, tickets
		})
		queued := make(chan struct{})
		func() {
			started, release := make(chan struct{}), make(chan struct{})
			defer close(release)
			if err := r.dispatcher.Submit(k, func(context.Context, *dispatch.Shard) {
				close(started)
				<-release
			}); err != nil {
				t.Fatal(err)
			}
			takeRuntime(t, started)
			if err := r.dispatcher.Submit(k, func(context.Context, *dispatch.Shard) { close(queued) }); err != nil {
				t.Fatal(err)
			}
			verify(t, r, "inbox_full")
		}()
		takeRuntime(t, queued)
		assertSubmitTicketsReturned(t, r, tickets)
		assertFlowEmpty(t, r.writes)
	})
	t.Run("mailbox", func(t *testing.T) {
		r := newRuntime(t, func(_ *Deps, d *dispatch.Deps) {
			d.MailboxPerEntity, d.TicketsPerShard = 1, tickets
		})
		queued := make(chan struct{})
		r.onShard(k, func(sh *dispatch.Shard) {
			sh.Hold(k)
			if !sh.Defer(k, dispatch.Item{
				Run:   func(context.Context, *dispatch.Shard) { close(queued) },
				Abort: func(err error) { t.Errorf("mailbox fixture aborted: %v", err) },
			}) {
				t.Error("could not fill the entity mailbox")
			}
		})
		defer func() {
			r.onShard(k, func(sh *dispatch.Shard) { sh.Release(k) })
			takeRuntime(t, queued)
		}()
		verify(t, r, "mailbox_full")
		assertSubmitTicketsReturned(t, r, tickets)
		assertFlowEmpty(t, r.writes)
	})
}

func TestGuardOpenWriteAdmissionFailureKeepsPresentationResultValid(t *testing.T) {
	r := newRuntime(t, func(d *Deps, sh *dispatch.Deps) {
		d.Verifiers = guardVerifierRegistry(t, apiVerifier{})
		sh.TicketsPerShard = 1
	})
	receipt := r.accept(apiChat, apiUser, 1, apiQuery)
	r.write().done(nil)
	assertApplicationsAck(t, receipt)
	presentation := r.send()
	defer func() {
		if presentation.Done != nil {
			presentation.Done(runtimeShutdownResult())
		}
	}()
	assertGuardError(t, r.guardRoundTrip("open", apiQuery, r.clock.Now(), "{}"), 503, "busy")
	assertGuardAPIErrorCount(t, r, "busy", 1)
	assertFlowEmpty(t, r.writes)
	presentation.Done(flowResult(telegram.Done, telegram.RequestMissing))
	presentation.Done = nil
	r.write().done(nil)
	assertGuardJSON(t, r.guardRoundTrip("open", apiQuery, r.clock.Now(), "{}"), 200,
		openJSON(StateClosed, `"expired"`, "", 0, 0, 3, ""))
	assertSubmitTicketsReturned(t, r, 1)
}

func TestGuardReportCommitsClientFailureFromBothPresentationStates(t *testing.T) {
	for _, tc := range []struct {
		name, code, phase, category, stored, decision, result string
		p0Completed                                           bool
		prior, loggedPrior                                    string
	}{
		{"presenting", "600010", "challenge", "600", "600010", "decline", "declined", false, `,"prior_code":"300030"`, "300030"},
		{"presented", "script_load_failed", "load", "other", "other", "queue", "queued", true, `,"prior_code":"script_load_failed"`, "other"},
		{"unsupported", "unsupported", "load", "unsupported", "unsupported", "queue", "queued", true, `,"prior_code":""`, ""},
		{"load_error", "load_error", "load", "load_error", "load_error", "queue", "queued", true, `,"prior_code":"widget_timeout"`, "widget_timeout"},
		{"script_timeout", "script_timeout", "load", "script_timeout", "script_timeout", "queue", "queued", true, "", ""},
		{"widget_timeout", "widget_timeout", "load", "widget_timeout", "widget_timeout", "queue", "queued", true, "", ""},
		{"not_in_telegram", "not_in_telegram", "load", "not_in_telegram", "not_in_telegram", "decline", "declined", true, "", ""},
		{"seven digits", "6000100", "challenge", "other", "other", "queue", "queued", true, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r, logs := newTimerRuntime(t, func(d *Deps) {
					d.Chats = guardAPITestChats{title: "Snapshot title"}
				})
				patchRuntimeSettings(t, r, apiChat, "on_client_fail", strconv.Quote(tc.decision))
				receipt := r.accept(apiChat, apiUser, 1, apiQuery)
				r.write().done(nil)
				assertApplicationsAck(t, receipt)
				p0 := r.send()
				if tc.p0Completed {
					p0.Done(flowResult(telegram.OK, telegram.ReasonNone))
					r.write().done(nil)
				} else {
					defer p0.Done(runtimeShutdownResult())
				}
				wrongAttempt := strings.Replace(apiReportBody, ":1", ":2", 1)
				assertGuardError(t, r.guardRoundTrip("report", apiQuery, r.clock.Now(), wrongAttempt), 409, "conflict")
				assertFlowEmpty(t, r.writes)

				body := fmt.Sprintf(`{"attempt":1,"code":%q,"phase":%q%s}`, tc.code, tc.phase, tc.prior)
				report := r.startGuardRequest("report", apiQuery, body)
				failed := r.write()
				synctest.Wait()
				assertFlowEmpty(t, report)
				assertFlowEmpty(t, r.sends)
				failed.done(store.ErrAborted)
				assertGuardError(t, takeRuntime(t, report), 503, "busy")
				assertGuardError(t, r.guardRoundTrip("report", apiQuery, r.clock.Now(), wrongAttempt), 409, "conflict")
				assertNoRuntimeEffects(t, r)

				logs.reset()
				retry := r.startGuardRequest("report", apiQuery, body)
				written := r.write()
				synctest.Wait()
				assertFlowEmpty(t, retry)
				assertFlowEmpty(t, r.sends)
				written.done(nil)
				assertGuardJSON(t, takeRuntime(t, retry), 200, fmt.Sprintf(`{"result":%q}`, tc.result))
				assertGuardJSON(t, r.guardRoundTrip("open", apiQuery, r.clock.Now(), "{}"), 200,
					openJSON(StateDeciding, strconv.Quote(tc.result), "Snapshot title", 300, 1, 3, ""))
				assertGuardJSON(t, r.guardRoundTrip("report", apiQuery, r.clock.Now(), body), 200, fmt.Sprintf(`{"result":%q}`, tc.result))
				passDisplayDelay(t, r)
				decision := r.send()
				defer decision.Done(runtimeShutdownResult())
				assertFlowRequest(t, decision, answerMethod, sender.Decision, apiChat, time.Time{},
					map[string][]string{"chat_join_request_query_id": {apiQuery}, "result": {tc.decision}})
				counter := r.metrics.GetOrCreateCounter(`yabot_turnstile_client_errors_total{code="` + tc.category + `"}`)
				if counter.Get() == 0 {
					t.Fatalf("client errors with category %q were not counted", tc.category)
				}
				reports := logs.reports(t)
				if len(reports) == 0 {
					t.Fatal("client report was not logged")
				}
				for _, got := range reports {
					if got.Code != tc.stored || got.Phase != tc.phase {
						t.Fatalf("report log code=%q phase=%q, want code=%q phase=%q", got.Code, got.Phase, tc.stored, tc.phase)
					}
					if (got.Prior != nil) != (tc.loggedPrior != "") || got.Prior != nil && *got.Prior != tc.loggedPrior {
						t.Fatalf("report log = %+v, want prior code %q", got, tc.loggedPrior)
					}
				}
			})
		})
	}
}

func TestGuardOpenAndReportTimeOutDuringWriteReplay(t *testing.T) {
	for _, tc := range []struct{ endpoint, body string }{
		{"open", "{}"},
		{"report", apiReportBody},
	} {
		t.Run(tc.endpoint, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := newGuardAPITest(t)
				p0 := prepareSubmit(t, r, apiQuery, 1, false)
				p0.Done(flowResult(telegram.Done, telegram.RequestMissing))
				pending := r.write()

				started := time.Now()
				ctx, cancel := context.WithTimeout(t.Context(), 14*time.Second)
				defer cancel()
				response := queuedGuardRequest(r, ctx, tc.endpoint, apiQuery, tc.body)
				for range 3 {
					pending.done(store.ErrAborted)
					synctest.Wait()
					assertFlowEmpty(t, response)
					time.Sleep(4 * time.Second)
					r.advance(4 * time.Second)
					pending = r.write()
				}
				synctest.Wait()
				assertFlowEmpty(t, response)
				got := takeRuntime(t, response)
				elapsed := time.Since(started)
				pending.done(nil)
				assertGuardError(t, got, 503, "busy")
				if elapsed != 13*time.Second {
					t.Fatalf("%s replied after %v, want 13 seconds", tc.endpoint, elapsed)
				}
			})
		})
	}
}

package guard

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/INKCR0W/yabot/internal/platform/app"
	"github.com/INKCR0W/yabot/internal/platform/dispatch"
	"github.com/INKCR0W/yabot/internal/platform/httpx"
	"github.com/INKCR0W/yabot/internal/platform/i18n"
	"github.com/INKCR0W/yabot/internal/platform/janitor"
	"github.com/INKCR0W/yabot/internal/platform/miniapp/api"
	"github.com/INKCR0W/yabot/internal/platform/scheduler"
	"github.com/INKCR0W/yabot/internal/platform/sender"
	"github.com/INKCR0W/yabot/internal/platform/store"
	"github.com/INKCR0W/yabot/internal/platform/store/storetest"
	"github.com/INKCR0W/yabot/internal/platform/telegram"
	"github.com/INKCR0W/yabot/internal/tenant/chats"
	"github.com/INKCR0W/yabot/internal/tenant/erasure"
	"github.com/INKCR0W/yabot/internal/tenant/notify"
	"github.com/INKCR0W/yabot/internal/tenant/settings"
	"github.com/INKCR0W/yabot/internal/verifier/turnstile"
	"github.com/VictoriaMetrics/metrics"
	"github.com/go-telegram/bot"
)

const (
	e2eTitle     = "Verification group"
	e2eCData     = "Az6ttCUVEkfRWNN1QN-tjo"
	e2eOtherData = "1NYa9r3DTTqWkxLPTQBkYN"
	e2eSecret    = "fixture-secret"
)

func TestGuardEndToEnd(t *testing.T) {
	for _, tc := range []struct {
		name   string
		cdata  string
		result Result
		reason Reason
		answer string
	}{
		{"approval", e2eCData, ResultApproved, ReasonVerified, "approve"},
		{"binding mismatch and cooldown", e2eOtherData, ResultDeclined, ReasonVerifyFailed, "decline"},
		{"service failure queues for review", "", ResultQueued, ReasonVerifierError, "queue"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				db := newGuardE2EStore(t, storetest.TempDir(t))
				r := startGuardE2E(t, db, tc.cdata, false)
				attempts := 3
				if tc.cdata == "" {
					patch := map[string]json.RawMessage{"max_attempts": json.RawMessage(`2`),
						"on_client_fail": json.RawMessage(`"queue"`), "on_fail": json.RawMessage(`"decline"`)}
					_, err := r.g.settings.Patch(t.Context(), apiChat, settings.Actor{}, patch, `"0"`, func() bool { return true })
					requireE2E(t, err)
					attempts = 2
				}
				at := r.clock.Now()
				r.open(attempts)
				response := r.submit(apiSubmitBody, "fixture-token")
				if tc.cdata == "" {
					assertGuardJSON(t, takeRuntime(t, response), http.StatusOK, `{"result":"retry","attempt":2}`)
					response = r.submit(`{"attempt":2,"payload":{"token":"next-token"}}`, "next-token")
				}
				if tc.result == ResultApproved {
					r.answer(apiQuery, tc.answer)
				}
				assertGuardJSON(t, takeRuntime(t, response), http.StatusOK, fmt.Sprintf(`{"result":%q}`, tc.result))
				closedAt := at
				if tc.result != ResultApproved {
					// The verification page shows the result before Telegram receives the answer and closes it.
					synctest.Wait()
					assertFlowEmpty(t, r.botCalls)
					r.clock.Advance(3 * time.Second)
					closedAt = r.clock.Now()
					r.answer(apiQuery, tc.answer)
				}
				synctest.Wait()
				first := e2eHistory(apiQuery, 1, at, tc.result, tc.reason)
				first.ClosedAt = closedAt.UTC()
				want := []historyRow{first}
				if tc.reason == ReasonVerifyFailed {
					const nextQuery = "second-application"
					r.clock.Advance(time.Second)
					requireE2E(t, r.accept(apiChat, apiUser, 2, nextQuery).Wait(runtimeWait))
					assertE2ECall(t, takeRuntime(t, r.botCalls), "/bot123456:fake/sendMessage", url.Values{"chat_id": {"70"}, "parse_mode": {"HTML"},
						"link_preview_options": {`{"is_disabled":true}`},
						"text":                 {"You did not pass verification for an earlier request to join <b>Verification group</b>, so a cooldown is in effect. Please request again in 10 min."}})
					r.answer(nextQuery, "decline")
					want = append(want, e2eHistory(nextQuery, 2, r.clock.Now(), ResultDeclined, ReasonCooldown))
				}
				r.closed(want...)
			})
		})
	}
}

func TestGuardEndToEndRecoversUndeliveredApproval(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := storetest.TempDir(t)
		db := newGuardE2EStore(t, dir)
		r := startGuardE2E(t, db, e2eCData, true)
		at := r.clock.Now()
		r.open(3)
		response := r.submit(apiSubmitBody, "fixture-token")
		r.answer(apiQuery, "approve")
		if got := readGuardSessions(t, db); len(got) != 1 || got[0].QueryID != apiQuery ||
			got[0].State != StateDeciding || got[0].Decision != DecisionApprove || got[0].Reason != ReasonVerified {
			t.Fatalf("saved approval before delivery = %+v", got)
		}
		synctest.Wait()
		r.clock.Advance(3 * time.Second)
		assertGuardJSON(t, takeRuntime(t, response), http.StatusOK, `{"result":"processing"}`)
		r.stop()

		db = openGuardTestStore(t, dir, chats.Migrations(), settings.Migrations())
		if got := readGuardRecentHistory(t, db, at.Add(-time.Second)); len(got) != 0 {
			t.Fatalf("approval closed before delivery: %+v", got)
		}
		restarted := startGuardE2E(t, db, "", false)
		restarted.answer(apiQuery, "approve")
		want := e2eHistory(apiQuery, 1, at, ResultApproved, ReasonVerified)
		want.ClosedAt = restarted.clock.Now().UTC()
		restarted.closed(want)
	})
}

type guardE2E struct {
	*runtimeHarness
	db             *store.Store
	botCalls, site chan e2eCall
	stop           func()
}

func newGuardE2EStore(t *testing.T, dir string) *store.Store {
	t.Helper()
	db := openGuardTestStore(t, dir, chats.Migrations(), settings.Migrations())
	execGuardSQL(t, db, `INSERT INTO chats (chat_id, title, type, state, bot_rights, guard_assigned, updated_at, ever_active)
VALUES (?, ?, 'supergroup', 'active', ?, 1, ?, 1)`, apiChat, e2eTitle, chats.ManageChat|chats.InviteUsers, time.Now().Unix())
	return db
}

func startGuardE2E(t *testing.T, db *store.Store, cdata string, blockApproval bool) *guardE2E {
	t.Helper()
	clock := scheduler.NewFakeClock(time.Now())
	metricSet := metrics.NewSet()
	r := &guardE2E{runtimeHarness: &runtimeHarness{t: t, clock: clock}, db: db,
		botCalls: make(chan e2eCall, 8), site: make(chan e2eCall, 8)}
	var started = []app.Component{db}
	r.stop = sync.OnceFunc(func() {
		for _, component := range slices.Backward(started) {
			ctx, cancel := context.WithTimeout(context.Background(), guardTestWait)
			err := component.Stop(ctx)
			cancel()
			if err != nil {
				t.Errorf("stop %s: %v", component.Name(), err)
			}
		}
	})
	t.Cleanup(r.stop)
	botClient := &http.Client{Transport: e2eTransport(r.botCalls, func(req *http.Request) (int, string, error) {
		if blockApproval && req.FormValue("result") == "approve" {
			<-req.Context().Done()
			return 0, "", req.Context().Err()
		}
		if strings.HasSuffix(req.URL.Path, "/sendMessage") {
			return http.StatusOK, `{"ok":true,"result":{"message_id":1,"date":1,"chat":{"id":70,"type":"private"}}}`, nil
		}
		return http.StatusOK, `{"ok":true,"result":true}`, nil
	})}
	upstream, err := bot.New("123456:fake", bot.WithSkipGetMe(), bot.WithServerURL("https://telegram.test"), bot.WithHTTPClient(guardTestWait, botClient))
	requireE2E(t, err)
	siteClient := &http.Client{Transport: e2eTransport(r.site, func(*http.Request) (int, string, error) {
		if cdata == "" {
			return http.StatusServiceUnavailable, `{}`, nil
		}
		return http.StatusOK, fmt.Sprintf(`{"success":true,"hostname":"guard.example","action":"guard","cdata":%q,"challenge_ts":%q}`,
			cdata, clock.Now().UTC().Format(time.RFC3339Nano)), nil
	})}
	catalog := i18n.New(i18n.Deps{})
	v, err := turnstile.New(turnstile.Deps{SiteKey: "fixture-key", Secret: e2eSecret, Hostname: "guard.example",
		HMACKey: make([]byte, 32), Timeout: 3 * time.Second, Concurrency: 1, HTTPClient: siteClient})
	requireE2E(t, err)
	r.dispatcher, err = dispatch.New(dispatch.Deps{Shards: 1, Inbox: 32, TicketsPerShard: 8, MailboxPerEntity: 8, Now: clock.Now})
	requireE2E(t, err)
	r.router = dispatch.NewRouter(r.dispatcher, dispatch.RouterDeps{})
	r.scheduler, err = scheduler.New(scheduler.Deps{Dispatcher: r.dispatcher, Clock: clock})
	requireE2E(t, err)
	outbound, err := sender.New(sender.Deps{Bot: upstream, Workers: 1, CapInteractive: 1, CapBackground: 1,
		MessageRPS: 25, MessageBurst: 8, MessageWorkers: 1, ClassWeights: [4]int{8, 4, 2, 1}, ChatQueue: 8, MaxRetries: 4})
	requireE2E(t, err)
	gate := erasure.New()
	jobs := janitor.New(janitor.Deps{Now: clock.Now, Metrics: metricSet})
	registry, err := settings.New(settings.Deps{Store: db, Catalog: catalog, Janitor: jobs, Erasure: gate,
		AuditRetention: 90 * 24 * time.Hour, Now: clock.Now})
	requireE2E(t, err)
	notifier := noticeSink(func(notify.Notice) {})
	view, err := chats.New(chats.Deps{Store: db, Dispatcher: r.dispatcher, Router: r.router, Sender: outbound, Notifier: notifier,
		Banned:  func(int64) bool { return false },
		Janitor: jobs, Catalog: catalog, UserLanguage: func(int64) string { return "" }, Erasure: gate, Now: clock.Now, BotID: 123456, BotUsername: "guard_bot"})
	requireE2E(t, err)
	server := httpx.New(httpx.Deps{Now: clock.Now, Metrics: metricSet})
	r.http = server.Handler()
	miniApp, err := api.New(api.Deps{Server: server, BotToken: runtimeBotToken, Catalog: catalog, Now: clock.Now, Metrics: metricSet,
		Log: slog.New(slog.DiscardHandler), MaxAge: 24 * time.Hour, UserRPS: 5, UserBurst: 10})
	requireE2E(t, err)
	r.g, err = New(Deps{API: miniApp, Dispatcher: r.dispatcher, Router: r.router, Scheduler: r.scheduler,
		Store: db, Sender: outbound, Chats: view, Reporter: view, Settings: registry, Janitor: jobs, Catalog: catalog,
		Notifier: notifier, UserLanguage: func(int64) string { return "" },
		Verifiers: guardVerifierRegistry(t, v), Skew: telegram.NewTimeSkew(nil, nil), Now: clock.Now, StatsLocation: time.UTC,
		PublicBaseURL: "https://guard.example/", BotUsername: "guard_example_bot", HMACKey: make([]byte, 32), Erasure: erasure.New(), PresentBudget: 8 * time.Second, BacklogCutoff: 9 * time.Second,
		MaxActivePerChat: 20, MaxActiveTotal: 20, RaidWeight: .25})
	requireE2E(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), guardTestWait)
	defer cancel()
	for _, component := range []app.Component{r.dispatcher, r.scheduler, outbound, registry, view, r.g, jobs} {
		requireE2E(t, component.Start(ctx))
		started = append(started, component)
	}
	return r
}

func (r *guardE2E) open(attempts int) {
	r.t.Helper()
	requireE2E(r.t, r.accept(apiChat, apiUser, 1, apiQuery).Wait(runtimeWait))
	assertE2ECall(r.t, takeRuntime(r.t, r.botCalls), "/bot123456:fake/sendChatJoinRequestWebApp",
		url.Values{"chat_join_request_query_id": {apiQuery}, "web_app_url": {"https://guard.example/v/"}})
	assertGuardJSON(r.t, r.guardRoundTrip("open", apiQuery, r.clock.Now(), `{}`), http.StatusOK,
		openJSON(StatePresented, "null", e2eTitle, 300, 1, attempts,
			`,"challenge":{"kind":"turnstile","public":{"site_key":"fixture-key","action":"guard","cdata":"`+e2eCData+`"}}`))
}

func (r *guardE2E) submit(body, token string) <-chan *httptest.ResponseRecorder {
	r.t.Helper()
	response := r.startGuardRequest("submit", apiQuery, body)
	call := takeRuntime(r.t, r.site)
	key := call.form.Get("idempotency_key")
	if len(key) != 36 || key[14] != '5' {
		r.t.Fatalf("siteverify idempotency key = %q, want a version 5 UUID", key)
	}
	assertE2ECall(r.t, call, "/turnstile/v0/siteverify",
		url.Values{"secret": {e2eSecret}, "response": {token}, "idempotency_key": {key}})
	return response
}

func (r *guardE2E) answer(query, decision string) {
	r.t.Helper()
	assertE2ECall(r.t, takeRuntime(r.t, r.botCalls), "/bot123456:fake/answerChatJoinRequestQuery",
		url.Values{"chat_join_request_query_id": {query}, "result": {decision}})
}

func e2eHistory(query string, update int64, at time.Time, result Result, reason Reason) historyRow {
	digest := sha256.Sum256([]byte(query))
	return historyRow{Chat: apiChat, User: apiUser, Order: dispatch.Order{Date: at.Unix(), ID: update},
		RecvAt: at.UTC(), QueryHash: [16]byte(digest[:16]), Result: result, Reason: reason, ClosedAt: at.UTC()}
}

func (r *guardE2E) closed(want ...historyRow) {
	r.t.Helper()
	synctest.Wait()
	if got := readGuardSessions(r.t, r.db); len(got) != 0 {
		r.t.Errorf("active sessions after closure = %+v", got)
	}
	if got := readGuardRecentHistory(r.t, r.db, want[0].RecvAt.Add(-time.Second)); !slices.Equal(got, want) {
		r.t.Errorf("history = %+v, want %+v", got, want)
	}
	assertFlowEmpty(r.t, r.botCalls)
	assertFlowEmpty(r.t, r.site)
}

type e2eCall struct {
	method, path string
	form         url.Values
}

func e2eTransport(calls chan<- e2eCall, reply func(*http.Request) (int, string, error)) flowTransport {
	return func(req *http.Request) (*http.Response, error) {
		parse := req.ParseForm
		if req.URL.Host == "telegram.test" {
			parse = func() error { return req.ParseMultipartForm(1 << 10) }
		}
		if err := errors.Join(parse(), req.Body.Close()); err != nil {
			return nil, err
		}
		select {
		case calls <- e2eCall{req.Method, req.URL.Path, req.PostForm}:
		case <-req.Context().Done():
			return nil, req.Context().Err()
		}
		status, body, err := reply(req)
		if err != nil {
			return nil, err
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
	}
}

func assertE2ECall(t *testing.T, call e2eCall, path string, form url.Values) {
	t.Helper()
	if call.method != http.MethodPost || call.path != path || !maps.EqualFunc(call.form, form, slices.Equal) {
		t.Fatalf("outbound call = %s %s %v, want POST %s %v", call.method, call.path, call.form, path, form)
	}
}

func requireE2E(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

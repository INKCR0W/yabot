package commands_test

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/VictoriaMetrics/metrics"

	"github.com/INKCR0W/yabot/internal/feature/commands"
	"github.com/INKCR0W/yabot/internal/feature/guard"
	"github.com/INKCR0W/yabot/internal/platform/app"
	"github.com/INKCR0W/yabot/internal/platform/dispatch"
	"github.com/INKCR0W/yabot/internal/platform/httpx"
	"github.com/INKCR0W/yabot/internal/platform/i18n"
	"github.com/INKCR0W/yabot/internal/platform/ingress"
	"github.com/INKCR0W/yabot/internal/platform/janitor"
	"github.com/INKCR0W/yabot/internal/platform/miniapp/api"
	"github.com/INKCR0W/yabot/internal/platform/obs"
	"github.com/INKCR0W/yabot/internal/platform/scheduler"
	"github.com/INKCR0W/yabot/internal/platform/sender"
	"github.com/INKCR0W/yabot/internal/platform/store"
	"github.com/INKCR0W/yabot/internal/platform/telegram"
	"github.com/INKCR0W/yabot/internal/tenant/authz"
	"github.com/INKCR0W/yabot/internal/tenant/chats"
	"github.com/INKCR0W/yabot/internal/tenant/erasure"
	"github.com/INKCR0W/yabot/internal/tenant/maintainer"
	"github.com/INKCR0W/yabot/internal/tenant/moderation"
	"github.com/INKCR0W/yabot/internal/tenant/notify"
	"github.com/INKCR0W/yabot/internal/tenant/peerlist"
	"github.com/INKCR0W/yabot/internal/tenant/settings"
	"github.com/INKCR0W/yabot/internal/verifier"
	"github.com/INKCR0W/yabot/internal/verifier/turnstile"
)

const (
	e2eToken            = "123456:e2e-token"
	e2eBotID      int64 = 123456
	e2eBotName          = "yabot_e2e_bot"
	e2eBaseURL          = "https://yabot.example/"
	e2eGroup      int64 = -1001
	e2eOtherGroup int64 = -1002
	e2eChannel    int64 = -1009
	e2eOwner      int64 = 41
	e2eAdmin      int64 = 42
	e2eMember     int64 = 45
	e2eMaintainer int64 = 71
	e2eAnonymous  int64 = 1087968824
	e2eMessageID        = 700
	e2eSecret           = "e2e-secret"
)

// e2e runs the real components from getUpdates decoding to outbound Bot API requests.
type e2e struct {
	t        *testing.T
	db       *store.Store
	lists    *peerlist.Lists
	registry *settings.Registry
	metrics  *metrics.Set
	logs     *e2eLogs
	tg       *e2eTelegram
	site     *e2eSiteverify
	http     http.Handler
	update   int64
}

func startE2E(t *testing.T, dir string, seed ...int64) *e2e {
	t.Helper()
	h := &e2e{t: t, metrics: metrics.NewSet(), logs: &e2eLogs{}, tg: newE2ETelegram(), site: &e2eSiteverify{}}
	logger := slog.New(h.logs)
	var started []app.Component
	stop := func(component app.Component) {
		ctx, cancel := context.WithTimeout(context.Background(), flowWait)
		defer cancel()
		if err := component.Stop(ctx); err != nil {
			t.Errorf("stop %s: %v", component.Name(), err)
		}
	}
	t.Cleanup(func() {
		for _, component := range slices.Backward(started) {
			stop(component)
		}
	})

	db, err := store.Open(t.Context(), store.Deps{
		Dir: dir, CacheKiB: 8000, WriteQueue: 16, CheckpointInterval: time.Hour, BackupKeep: 1,
		Log: logger, Metrics: metrics.NewSet(), Health: obs.NewHealth(),
		Fatal: func(component string, err error) { t.Errorf("%s failed: %v", component, err) },
	})
	checkFlow(t, err)
	t.Cleanup(func() { stop(db) })
	checkFlow(t, db.Migrate(t.Context(), peerlist.Migrations(), settings.Migrations(), chats.Migrations(),
		guard.Migrations(), maintainer.Migrations(), ingress.Migrations()))
	checkFlow(t, db.Start(t.Context()))
	h.db = db
	for _, id := range seed {
		checkFlow(t, db.WriteWait(t.Context(), func(tx *sql.Tx) error {
			_, err := tx.Exec(`INSERT INTO chats (chat_id, title, type, state, bot_rights, guard_assigned, owner_id,
				added_at, updated_at, ever_active) VALUES (?, ?, 'supergroup', 'active', ?, 1, ?, ?, ?, 1)`,
				id, e2eTitle(id), chats.ManageChat|chats.RestrictMembers|chats.InviteUsers, e2eOwner,
				time.Now().Unix(), time.Now().Unix())
			return err
		}))
	}

	client := h.tg.serve(t)
	skew := telegram.NewTimeSkew(nil, nil)
	catalog := i18n.New(i18n.Deps{})
	d, err := dispatch.New(dispatch.Deps{Shards: 2, Inbox: 32, TicketsPerShard: 8, MailboxPerEntity: 8, Log: logger, Metrics: h.metrics})
	checkFlow(t, err)
	router := dispatch.NewRouter(d, dispatch.RouterDeps{Log: logger, Metrics: h.metrics})
	tasks, err := scheduler.New(scheduler.Deps{Dispatcher: d, Clock: scheduler.SystemClock(), Log: logger, Metrics: h.metrics})
	checkFlow(t, err)
	outbound, err := sender.New(sender.Deps{Bot: client.Bot, Log: logger, Metrics: h.metrics, Workers: 4, CapInteractive: 4,
		CapBackground: 4, MessageRPS: 30, MessageBurst: 30, MessageWorkers: 4, ClassWeights: [4]int{8, 4, 2, 1}, ChatQueue: 16, MaxRetries: 2})
	checkFlow(t, err)
	// Periodic maintenance jobs are registered but never run: no scenario covers them.
	jobs := janitor.New(janitor.Deps{Log: logger, Metrics: h.metrics})
	gate := erasure.New()
	h.registry, err = settings.New(settings.Deps{Store: db, Catalog: catalog, Janitor: jobs, Erasure: gate,
		AuditRetention: 90 * 24 * time.Hour, Metrics: h.metrics, Log: logger})
	checkFlow(t, err)
	h.lists, err = peerlist.New(peerlist.Deps{Store: db})
	checkFlow(t, err)
	notifier, err := notify.New(notify.Deps{Sender: outbound, Log: logger, Metrics: h.metrics})
	checkFlow(t, err)
	view, err := chats.New(chats.Deps{Store: db, Dispatcher: d, Router: router, Sender: outbound, Notifier: notifier,
		Banned: h.lists.Banned, Janitor: jobs, Catalog: catalog, UserLanguage: func(int64) string { return "" }, Erasure: gate, Log: logger,
		Metrics: h.metrics, BotID: e2eBotID, BotUsername: e2eBotName, AcceptNewChats: true})
	checkFlow(t, err)
	access, err := authz.New(authz.Deps{Chats: view, Reporter: view, Sender: outbound, Log: logger, Metrics: h.metrics})
	checkFlow(t, err)

	server := httpx.New(httpx.Deps{Metrics: h.metrics, Log: logger})
	h.http = server.Handler()
	miniApp, err := api.New(api.Deps{Server: server, BotToken: e2eToken, Catalog: catalog, Metrics: h.metrics, Log: logger,
		MaxAge: 24 * time.Hour, UserRPS: 100, UserBurst: 100})
	checkFlow(t, err)
	verifiers := new(verifier.Registry)
	v, err := turnstile.New(turnstile.Deps{SiteKey: "site-key", Secret: e2eSecret, Hostname: "yabot.example",
		HMACKey: make([]byte, 32), Timeout: 3 * time.Second, Concurrency: 2,
		HTTPClient: &http.Client{Transport: h.site}, Log: logger, Metrics: h.metrics})
	checkFlow(t, err)
	checkFlow(t, verifiers.Register(v))
	alerts, err := maintainer.New(maintainer.Deps{Maintainers: []int64{e2eMaintainer}, Store: db, Chats: view,
		Lists: h.lists, Settings: h.registry, Sender: outbound, Catalog: catalog,
		UserLanguage: func(int64) string { return "" }, API: miniApp, Log: logger, Metrics: h.metrics})
	checkFlow(t, err)
	miniApp.Mount(alerts)
	g, err := guard.New(guard.Deps{API: miniApp, Dispatcher: d, Router: router, Store: db, Sender: outbound,
		Scheduler: tasks, Chats: view, Reporter: view, Notifier: notifier, UserLanguage: func(int64) string { return "" },
		Settings: h.registry, Verifiers: verifiers, Catalog: catalog, Janitor: jobs, Skew: skew, Now: time.Now, Log: logger,
		Metrics: h.metrics, Blacklisted: h.lists.Blacklisted, PublicBaseURL: e2eBaseURL, BotUsername: e2eBotName, HMACKey: make([]byte, 32),
		PresentBudget: 8 * time.Second, BacklogCutoff: 9 * time.Second, MaxActivePerChat: 20, MaxActiveTotal: 20,
		StatsLocation: time.UTC, RaidWeight: .25, ServiceResult: alerts.ServiceResult, Erasure: gate})
	checkFlow(t, err)
	bans, err := moderation.New(moderation.Deps{Authz: access, Lists: h.lists, DeclinePending: g.DeclineBlacklisted, Chats: view, Sender: outbound})
	checkFlow(t, err)
	_, err = commands.New(commands.Deps{Router: router, Dispatcher: d, Sender: outbound, Chats: view, Authz: access,
		Lists: h.lists, Moderation: bans, Settings: h.registry, Catalog: catalog, BotID: e2eBotID,
		UserLanguage: func(int64) string { return "" },
		BotUsername:  e2eBotName, PublicBaseURL: e2eBaseURL, Log: logger, Metrics: h.metrics})
	checkFlow(t, err)
	poller, err := ingress.New(ingress.Deps{Source: ingress.TelegramSource(client), Router: router, Store: db, Skew: skew,
		Fatal:       func(component string, err error) { t.Errorf("%s failed: %v", component, err) },
		PollTimeout: 30 * time.Second, SettleTimeout: 10 * time.Second, TransientBudget: 30 * time.Second,
		PoisonThreshold: 3, Log: logger, Metrics: h.metrics})
	checkFlow(t, err)

	for _, component := range []app.Component{h.lists, d, tasks, outbound, h.registry, view, g, alerts, poller} {
		checkFlow(t, component.Start(t.Context()))
		started = append(started, component)
	}
	// Startup logs are not part of any scenario.
	synctest.Wait()
	h.logs.take()
	return h
}

// feed delivers one getUpdates batch and returns once the long poll has taken it.
func (h *e2e) feed(updates ...string) time.Time {
	h.t.Helper()
	select {
	case h.tg.updates <- "[" + strings.Join(updates, ",") + "]":
		return time.Now()
	case <-time.After(flowWait):
		h.t.Fatal("ingress did not poll for updates")
		return time.Time{}
	}
}

func (h *e2e) next(kind, body string) string {
	h.update++
	return fmt.Sprintf(`{"update_id":%d,%q:%s}`, h.update, kind, body)
}

func (h *e2e) message(chat int64, id int, from, text, extra string) string {
	entities := ""
	if command, _, _ := strings.Cut(text, " "); strings.HasPrefix(command, "/") {
		entities = fmt.Sprintf(`,"entities":[{"type":"bot_command","offset":0,"length":%d}]`, len(command))
	}
	return h.next("message", fmt.Sprintf(`{"message_id":%d,"date":%d,"chat":%s,"from":%s,"text":%q%s%s}`,
		id, time.Now().Unix(), e2eChat(chat), from, text, entities, extra))
}

func (h *e2e) joinRequest(chat, user int64, query string) string {
	return h.next("chat_join_request", fmt.Sprintf(`{"chat":%s,"from":%s,"user_chat_id":%d,"date":%d,"query_id":%q}`,
		e2eChat(chat), e2eUser(user), user, time.Now().Unix(), query))
}

func (h *e2e) button(chat, from int64, id, data string) string {
	return h.next("callback_query", fmt.Sprintf(`{"id":%q,"from":%s,"chat_instance":"e2e","data":%q,
		"message":{"message_id":%d,"date":%d,"chat":%s,"from":%s,"text":"confirmation"}}`,
		id, e2eUser(from), data, e2eMessageID, time.Now().Unix(), e2eChat(chat), e2eBot()))
}

// membership reports the bot's own status change made by from.
func (h *e2e) membership(chat, from int64, old, next string) string {
	return h.next("my_chat_member", fmt.Sprintf(`{"chat":%s,"from":%s,"date":%d,"old_chat_member":%s,"new_chat_member":%s}`,
		e2eChat(chat), e2eUser(from), time.Now().Unix(), e2eBotStatus(old), e2eBotStatus(next)))
}

func e2eTitle(chat int64) string { return fmt.Sprintf("Group %d", -chat) }

func e2eChat(chat int64) string {
	return fmt.Sprintf(`{"id":%d,"type":"supergroup","title":%q}`, chat, e2eTitle(chat))
}

func e2eUser(id int64) string {
	if id == e2eAnonymous {
		return `{"id":1087968824,"is_bot":true,"first_name":"Group","username":"GroupAnonymousBot"}`
	}
	return fmt.Sprintf(`{"id":%d,"is_bot":%t,"first_name":"User %d","language_code":"zh-CN"}`, id, id == e2eBotID, id)
}

func e2eBot() string { return e2eUser(e2eBotID) }

func e2eBotStatus(status string) string {
	if status == "administrator" {
		return fmt.Sprintf(`{"status":"administrator","user":%s,"can_be_edited":false,"is_anonymous":false,
			"can_manage_chat":true,"can_delete_messages":true,"can_restrict_members":true,"can_invite_users":true,
			"can_post_messages":true,"can_pin_messages":true,"can_change_info":true}`, e2eBot())
	}
	return fmt.Sprintf(`{"status":%q,"user":%s}`, status, e2eBot())
}

// request sends an authenticated Mini App API request. Extra init data fields are signed with the user.
func (h *e2e) request(method, target string, user int64, body string, extra url.Values) *httptest.ResponseRecorder {
	fields := url.Values{
		"auth_date": {strconv.FormatInt(time.Now().Unix(), 10)},
		"user":      {fmt.Sprintf(`{"id":%d,"language_code":"en"}`, user)},
	}
	for key, values := range extra {
		fields[key] = values
	}
	keys := slices.Sorted(func(yield func(string) bool) {
		for key := range fields {
			if !yield(key) {
				return
			}
		}
	})
	lines := make([]string, 0, len(keys))
	for _, key := range keys {
		lines = append(lines, key+"="+fields.Get(key))
	}
	secret := hmac.New(sha256.New, []byte("WebAppData"))
	secret.Write([]byte(e2eToken))
	signature := hmac.New(sha256.New, secret.Sum(nil))
	signature.Write([]byte(strings.Join(lines, "\n")))
	fields.Set("hash", hex.EncodeToString(signature.Sum(nil)))

	req := httptest.NewRequestWithContext(h.t.Context(), method, target, strings.NewReader(body))
	req.Header.Set("Authorization", "tma "+fields.Encode())
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if method == http.MethodPut {
		req.Header.Set("If-Match", `"true:0"`) // The default alert settings.
	}
	w := httptest.NewRecorder()
	h.http.ServeHTTP(w, req)
	return w
}

func (h *e2e) guardRequest(endpoint string, chat, user int64, query, body string) *httptest.ResponseRecorder {
	return h.request(http.MethodPost, "/api/v1/guard/"+endpoint, user, body, url.Values{
		"chat":                       {fmt.Sprintf(`{"id":%d,"title":"Untrusted"}`, chat)},
		"chat_join_request_query_id": {query},
	})
}

func (h *e2e) assertResponse(w *httptest.ResponseRecorder, status int, want string) {
	h.t.Helper()
	var got, expected any
	checkFlow(h.t, json.Unmarshal([]byte(want), &expected))
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || w.Code != status || !reflect.DeepEqual(got, expected) {
		h.t.Fatalf("response = %d %s, want %d %s", w.Code, w.Body, status, want)
	}
}

func (h *e2e) counter(name string) uint64 { return h.metrics.GetOrCreateCounter(name).Get() }

func (h *e2e) commandTotal() uint64 {
	var total uint64
	for _, name := range h.metrics.ListMetricNames() {
		if strings.HasPrefix(name, "yabot_commands_total{") {
			total += h.counter(name)
		}
	}
	return total
}

func (h *e2e) assertBlacklist(chat, peer int64, want bool) {
	h.t.Helper()
	if got := h.lists.Blacklisted(chat, peer); got != want {
		h.t.Errorf("in-memory blacklist has %d in %d = %t, want %t", peer, chat, got, want)
	}
	entries, _, _, err := h.lists.Page(h.t.Context(), peerlist.Blacklist, chat, 0)
	checkFlow(h.t, err)
	stored := slices.ContainsFunc(entries, func(e peerlist.Entry) bool { return e.PeerID == peer })
	if stored != want || len(entries) > 1 {
		h.t.Errorf("SQLite blacklist of %d = %v, want %d present=%t", chat, entries, peer, want)
	}
}

type e2eCall struct {
	seq    int
	at     time.Time
	method string
	form   url.Values
}

func (c e2eCall) String() string { return fmt.Sprintf("#%d %s %v", c.seq, c.method, c.form) }

// e2eTelegram is the Bot API behind an in-memory connection. It hands out queued update batches
// to getUpdates and records every other request.
type e2eTelegram struct {
	updates chan string
	signal  chan struct{}

	mu      sync.Mutex
	seq     int
	pending []e2eCall
}

func newE2ETelegram() *e2eTelegram {
	return &e2eTelegram{updates: make(chan string), signal: make(chan struct{}, 1)}
}

// serve returns a client whose HTTP transport dials this fake. telegram.New clones
// http.DefaultTransport, so the default is swapped only while the client is created.
func (f *e2eTelegram) serve(t *testing.T) *telegram.Client {
	t.Helper()
	listener := &e2eListener{conns: make(chan net.Conn), closed: make(chan struct{})}
	server := &http.Server{Handler: f, ErrorLog: log.New(io.Discard, "", 0)}
	go server.Serve(listener)
	t.Cleanup(func() { checkFlow(t, server.Close()) })
	original := http.DefaultTransport
	http.DefaultTransport = &http.Transport{DialContext: listener.dial, DisableKeepAlives: true}
	defer func() { http.DefaultTransport = original }()
	client, err := telegram.New(telegram.Config{Token: e2eToken, ServerURL: "http://telegram.test", Skew: telegram.NewTimeSkew(nil, nil)})
	checkFlow(t, err)
	return client
}

func (f *e2eTelegram) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	method := path.Base(r.URL.Path)
	result := "true"
	switch method {
	case "deleteWebhook":
	case "getUpdates":
		var params struct {
			Timeout int64 `json:"timeout"`
		}
		if err := json.NewDecoder(r.Body).Decode(&params); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		result = "[]"
		wait := time.NewTimer(time.Duration(params.Timeout) * time.Second)
		defer wait.Stop()
		select {
		case result = <-f.updates:
		case <-wait.C:
		case <-r.Context().Done():
			return
		}
	default:
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		call := f.record(method, r.PostForm)
		result = e2eResult(call)
	}
	w.Header().Set("Content-Type", "application/json")
	fmt.Fprintf(w, `{"ok":true,"result":%s}`, result)
}

func (f *e2eTelegram) record(method string, form url.Values) e2eCall {
	f.mu.Lock()
	f.seq++
	call := e2eCall{seq: f.seq, at: time.Now(), method: method, form: form}
	f.pending = append(f.pending, call)
	f.mu.Unlock()
	select {
	case f.signal <- struct{}{}:
	default:
	}
	return call
}

func e2eResult(call e2eCall) string {
	chat := call.form.Get("chat_id")
	switch call.method {
	case "getChatMember":
		user, _ := strconv.ParseInt(call.form.Get("user_id"), 10, 64)
		switch user {
		case e2eBotID:
			return e2eBotStatus("administrator")
		case e2eOwner:
			return fmt.Sprintf(`{"status":"creator","user":%s,"is_anonymous":false}`, e2eUser(user))
		case e2eAdmin:
			return fmt.Sprintf(`{"status":"administrator","user":%s,"can_be_edited":false,"can_restrict_members":true}`, e2eUser(user))
		default:
			return fmt.Sprintf(`{"status":"member","user":%s}`, e2eUser(user))
		}
	case "getChat":
		if chat == strconv.FormatInt(e2eChannel, 10) {
			return fmt.Sprintf(`{"id":%s,"type":"channel","title":"Status"}`, chat)
		}
		return fmt.Sprintf(`{"id":%s,"type":"supergroup","title":"Group","join_by_request":true,"guard_bot":%s}`, chat, e2eBot())
	case "getChatAdministrators":
		return fmt.Sprintf(`[{"status":"creator","user":%s,"is_anonymous":false}]`, e2eUser(e2eOwner))
	case "sendMessage", "editMessageText":
		return fmt.Sprintf(`{"message_id":%d,"date":%d,"chat":{"id":%s,"type":"supergroup"}}`, e2eMessageID, time.Now().Unix(), chat)
	default:
		return "true"
	}
}

// take returns the earliest recorded request of method whose form has all the given key and value pairs.
func (f *e2eTelegram) take(t *testing.T, method string, pairs ...string) e2eCall {
	t.Helper()
	timeout := time.After(flowWait)
	for {
		f.mu.Lock()
		for i, call := range f.pending {
			if call.method == method && e2eFormHas(call.form, pairs) {
				f.pending = slices.Delete(f.pending, i, i+1)
				f.mu.Unlock()
				return call
			}
		}
		f.mu.Unlock()
		select {
		case <-f.signal:
		case <-timeout:
			t.Fatalf("no %s request with %v; other requests: %v", method, pairs, f.rest())
		}
	}
}

func e2eFormHas(form url.Values, pairs []string) bool {
	for i := 0; i+1 < len(pairs); i += 2 {
		if form.Get(pairs[i]) != pairs[i+1] {
			return false
		}
	}
	return true
}

// settle waits until every goroutine is idle and returns the requests nobody took.
func (f *e2eTelegram) settle() []e2eCall {
	synctest.Wait()
	return f.rest()
}

func (f *e2eTelegram) rest() []e2eCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	rest := f.pending
	f.pending = nil
	return rest
}

func (f *e2eTelegram) idle(t *testing.T) {
	t.Helper()
	if rest := f.settle(); len(rest) != 0 {
		t.Errorf("unexpected Bot API requests: %v", rest)
	}
}

type e2eListener struct {
	conns  chan net.Conn
	closed chan struct{}
	once   sync.Once
}

func (l *e2eListener) Accept() (net.Conn, error) {
	select {
	case conn := <-l.conns:
		return conn, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *e2eListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (*e2eListener) Addr() net.Addr { return &net.UnixAddr{Name: "telegram", Net: "pipe"} }

func (l *e2eListener) dial(ctx context.Context, _, _ string) (net.Conn, error) {
	client, server := net.Pipe()
	select {
	case l.conns <- server:
		return client, nil
	case <-l.closed:
		return nil, net.ErrClosed
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// e2eSiteverify fails while failing is set and otherwise passes with the token as the bound cdata.
type e2eSiteverify struct {
	mu      sync.Mutex
	failing bool
}

func (s *e2eSiteverify) set(failing bool) {
	s.mu.Lock()
	s.failing = failing
	s.mu.Unlock()
}

func (s *e2eSiteverify) RoundTrip(req *http.Request) (*http.Response, error) {
	if err := errors.Join(req.ParseForm(), req.Body.Close()); err != nil {
		return nil, err
	}
	s.mu.Lock()
	failing := s.failing
	s.mu.Unlock()
	status, body := http.StatusServiceUnavailable, `{}`
	if !failing {
		status = http.StatusOK
		body = fmt.Sprintf(`{"success":true,"hostname":"yabot.example","action":"guard","cdata":%q,"challenge_ts":%q}`,
			req.PostForm.Get("response"), time.Now().UTC().Format(time.RFC3339Nano))
	}
	return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
}

// e2eLogs records log messages at Info level and above.
type e2eLogs struct {
	mu      sync.Mutex
	records []string
}

func (*e2eLogs) Enabled(_ context.Context, level slog.Level) bool { return level >= slog.LevelInfo }

func (l *e2eLogs) Handle(_ context.Context, r slog.Record) error {
	l.mu.Lock()
	l.records = append(l.records, r.Level.String()+" "+r.Message)
	l.mu.Unlock()
	return nil
}

func (l *e2eLogs) WithAttrs([]slog.Attr) slog.Handler { return l }
func (l *e2eLogs) WithGroup(string) slog.Handler      { return l }

func (l *e2eLogs) take() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	records := l.records
	l.records = nil
	return records
}

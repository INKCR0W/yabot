package maintainer_test

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/VictoriaMetrics/metrics"
	"github.com/go-telegram/bot/models"

	"github.com/INKCR0W/yabot/internal/platform/i18n"
	"github.com/INKCR0W/yabot/internal/platform/miniapp/api"
	"github.com/INKCR0W/yabot/internal/platform/sender"
	"github.com/INKCR0W/yabot/internal/platform/store"
	"github.com/INKCR0W/yabot/internal/platform/store/storetest"
	"github.com/INKCR0W/yabot/internal/tenant/chats"
	"github.com/INKCR0W/yabot/internal/tenant/maintainer"
	"github.com/INKCR0W/yabot/internal/tenant/peerlist"
	"github.com/INKCR0W/yabot/internal/tenant/settings"
)

const (
	testToken     = "900:test-token"
	maintainerID  = 71
	basePath      = "/api/v1/maintainer"
	alertsPath    = basePath + "/alerts"
	updatesPath   = basePath + "/updates"
	blacklistPath = basePath + "/blacklist"
	clearChannel  = `{"maintainers":false,"status_channel":""}`
)

func TestMaintainerAuthorization(t *testing.T) {
	f := newUpdateFixture(t)
	f.deps.Maintainers = []int64{maintainerID}
	f.ifMatch = `"true:0"`
	f.deps.Classifier = &classifierFixture{}
	for _, route := range []struct {
		method, path, body string
	}{
		{"GET", basePath + "/chats", ""},
		{"GET", basePath + "/chats/-7/settings", ""},
		{"GET", blacklistPath, ""},
		{"GET", basePath + "/names?ids=19", ""},
		{"PUT", blacklistPath + "/19", ""},
		{"DELETE", blacklistPath + "/19", ""},
		{"GET", alertsPath, ""},
		{"PUT", alertsPath, clearChannel},
		{"GET", updatesPath, ""},
		{"PUT", updatesPath, `{"channel":"edge"}`},
		{"GET", classifierPath, ""},
		{"POST", classifierPath + "/test", `{"text":"hello"}`},
	} {
		t.Run(route.method+" "+route.path, func(t *testing.T) {
			assertError(t, f.request(t, route.method, route.path, route.body, 0), 401, "unauthorized")
			assertError(t, f.request(t, route.method, route.path, route.body, 72), 403, "forbidden")
			requireStatus(t, f.request(t, route.method, route.path, route.body, maintainerID), 200)
		})
	}
	value := f.metrics.GetOrCreateCounter(`yabot_maintainer_errors_total{outcome="forbidden"}`).Get()
	if value != 12 || len(f.log.records) != 0 {
		t.Fatalf("denials produced counter %d and logs %v", value, f.log.records)
	}
}

func TestMaintainerListMembership(t *testing.T) {
	for _, tc := range []struct {
		name        string
		maintainers []int64
		user        int64
		status      int
	}{
		{"empty list denies", nil, maintainerID, 403},
		{"later entry allowed", []int64{72, maintainerID}, maintainerID, 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			f.deps.Maintainers = tc.maintainers
			response := f.request(t, "GET", basePath+"/chats", "", tc.user)
			if tc.status == 403 {
				assertError(t, response, 403, "forbidden")
				return
			}
			requireStatus(t, response, tc.status)
		})
	}
}

func TestPresentChatsAndReadOnlySettings(t *testing.T) {
	f := newFixture(t)
	got := f.request(t, "GET", basePath+"/chats", "", maintainerID)
	assertJSON(t, got, 200, `{"chats":[
		{"id":-8,"title":"Waiting","type":"group","state":"onboarding","guard_assigned":false,"owner_known":false},
		{"id":-7,"title":"Known <group>","type":"supergroup","state":"degraded","guard_assigned":true,"owner_known":true}
	]}`)
	for _, tc := range []struct {
		method, path, code string
		status             int
	}{
		{"GET", "/chats/-7/settings", "", 200},
		{"GET", "/chats/-8/settings", "", 200},
		{"GET", "/chats/-9/settings", "not_found", 404},
		{"GET", "/chats/-10/settings", "not_found", 404},
		{"GET", "/chats/-1011/settings", "not_found", 404},
		{"GET", "/chats/invalid/settings", "bad_request", 400},
		{"PUT", "/chats/-7/settings", "not_found", 404},
		{"PUT", "/chats/-7/settings/guard", "not_found", 404},
	} {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			response := f.request(t, tc.method, basePath+tc.path, "", maintainerID)
			if tc.status == 200 {
				assertJSON(t, response, 200, `{"schema_version":1,"specs":[{"feature":"guard","title":"Guard (en)",
					"groups":[],"fields":[],"values":{"enabled":true},"etag":"current"}]}`)
				return
			}
			assertError(t, response, tc.status, tc.code)
		})
	}
	if !reflect.DeepEqual(f.settings.rendered, []int64{-7, -8}) {
		t.Errorf("settings rendered for %v", f.settings.rendered)
	}
}

type fixture struct {
	ifMatch   string // Sent with every request if set.
	api       *api.API
	mux       *http.ServeMux
	component *maintainer.Maintainer
	deps      maintainer.Deps
	store     *store.Store
	lists     *peerlist.Lists
	chats     *chatFixture
	settings  *settingsFixture
	log       *recordedLog
	metrics   *metrics.Set
	now       time.Time
	languages map[int64]string // Preferences by user ID; set before mount.
	service   context.Context  // Given to Start. Nil means the context of the test.
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	clock := time.Unix(1800000000, 0)
	f := &fixture{
		now: clock, metrics: metrics.NewSet(), log: &recordedLog{}, settings: &settingsFixture{},
		chats: &chatFixture{
			refs: []chats.ChatRef{
				{ID: -8, Title: "Waiting", Type: models.ChatTypeGroup, State: chats.Onboarding},
				{ID: -7, Title: "Known <group>", Type: models.ChatTypeSupergroup, State: chats.Degraded, GuardAssigned: true, OwnerID: 999},
			},
			states: map[int64]chats.ChatSnapshot{
				-7:    {ChatID: -7, Title: "Known <group>", State: chats.Degraded},
				-8:    {ChatID: -8, Title: "Waiting", State: chats.Onboarding},
				-9:    {ChatID: -9, Title: "Old group", State: chats.Removed},
				-1011: {ChatID: -1011, Title: "Channel", Type: models.ChatTypeChannel, State: chats.Active},
			},
		},
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	var err error
	f.store, err = store.Open(t.Context(), store.Deps{
		Dir: storetest.TempDir(t), CacheKiB: 1024, WriteQueue: 8, CheckpointInterval: time.Hour,
		BackupKeep: 1, Log: logger, Metrics: f.metrics, Health: healthStub{},
		Fatal: func(component string, err error) { t.Errorf("%s: %v", component, err) },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := f.store.Stop(context.Background()); err != nil {
			t.Error(err)
		}
	})
	if err := f.store.Migrate(t.Context(), peerlist.Migrations(), maintainer.Migrations()); err != nil {
		t.Fatal(err)
	}
	if err := f.store.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.lists, err = peerlist.New(peerlist.Deps{Store: f.store, Now: func() time.Time { return f.now }})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.lists.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.deps = maintainer.Deps{
		Maintainers: []int64{maintainerID},
		Store:       f.store, Chats: f.chats, Lists: f.lists, Settings: f.settings,
		Sender: sendFunc(func(req sender.Request) error {
			t.Errorf("unexpected Telegram request: %s", req.Method)
			return sender.ErrInvalidRequest
		}),
		UserLanguage: func(id int64) string { return f.languages[id] },
		Log:          f.log, Metrics: f.metrics, Now: func() time.Time { return clock },
	}
	return f
}

func (f *fixture) mount(t *testing.T) {
	t.Helper()
	if f.component != nil {
		return
	}
	f.mux = http.NewServeMux()
	var err error
	f.api, err = api.New(api.Deps{
		Server: testRegistrar{f.mux}, BotToken: testToken, MaxAge: time.Hour,
		UserRPS: 1000, UserBurst: 1000, Catalog: i18n.New(i18n.Deps{}), Metrics: f.metrics,
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Now: func() time.Time { return f.now },
	})
	if err != nil {
		t.Fatal(err)
	}
	f.deps.API = f.api
	// Each mount builds a new component, which registers its translations again.
	f.deps.Catalog = i18n.New(i18n.Deps{})
	f.component, err = maintainer.New(f.deps)
	if err != nil {
		t.Fatal(err)
	}
	service := f.service
	if service == nil {
		service = t.Context()
	}
	if err := f.component.Start(service); err != nil {
		t.Fatal(err)
	}
	component := f.component
	t.Cleanup(func() {
		if err := component.Stop(context.Background()); err != nil {
			t.Error(err)
		}
	})
	f.api.Mount(f.component)
}

func (f *fixture) request(t *testing.T, method, path, body string, userID int64) *httptest.ResponseRecorder {
	t.Helper()
	return f.requestContext(t, context.Background(), method, path, body, userID)
}

// saveAlerts sends the settings as a page would that has just loaded them.
func (f *fixture) saveAlerts(t *testing.T, body string) *httptest.ResponseRecorder {
	t.Helper()
	var loaded struct{ ETag string }
	if err := json.Unmarshal(f.request(t, "GET", alertsPath, "", maintainerID).Body.Bytes(), &loaded); err != nil {
		t.Fatal(err)
	}
	f.ifMatch = loaded.ETag
	defer func() { f.ifMatch = "" }()
	return f.request(t, "PUT", alertsPath, body, maintainerID)
}

func (f *fixture) requestContext(t *testing.T, ctx context.Context, method, path, body string, userID int64) *httptest.ResponseRecorder {
	t.Helper()
	return f.serve(t, ctx, method, path, body, userID).ResponseRecorder
}

func (f *fixture) serve(t *testing.T, ctx context.Context, method, path, body string, userID int64) *deadlineRecorder {
	t.Helper()
	f.mount(t)
	req := httptest.NewRequestWithContext(ctx, method, path, strings.NewReader(body))
	if f.ifMatch != "" {
		req.Header.Set("If-Match", f.ifMatch)
	}
	if userID != 0 {
		fields := url.Values{
			"auth_date": {strconv.FormatInt(f.now.Unix(), 10)},
			"user":      {fmt.Sprintf(`{"id":%d,"language_code":"en"}`, userID)},
		}
		secret := hmac.New(sha256.New, []byte("WebAppData"))
		secret.Write([]byte(testToken))
		signature := hmac.New(sha256.New, secret.Sum(nil))
		fmt.Fprintf(signature, "auth_date=%s\nuser=%s", fields.Get("auth_date"), fields.Get("user"))
		fields.Set("hash", hex.EncodeToString(signature.Sum(nil)))
		req.Header.Set("Authorization", "tma "+fields.Encode())
	}
	resp := &deadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
	f.mux.ServeHTTP(resp, req)
	return resp
}

type deadlineRecorder struct {
	*httptest.ResponseRecorder
	deadline time.Time // Zero if the handler keeps the server's write timeout.
}

func (r *deadlineRecorder) SetWriteDeadline(deadline time.Time) error {
	r.deadline = deadline
	return nil
}

type testRegistrar struct{ *http.ServeMux }

func (testRegistrar) SetErrorMessages(func(*http.Request, string) string) {}

type healthStub struct{}

func (healthStub) Register(string, func() error) {}

type sendFunc func(sender.Request) error

func (f sendFunc) Enqueue(req sender.Request) error { return f(req) }

type chatFixture struct {
	refs    []chats.ChatRef
	gone    map[int64]bool // Owners that no longer own any present chat.
	states  map[int64]chats.ChatSnapshot
	evicted []int64
	onEvict func(int64)
}

func (c *chatFixture) State(id int64) (chats.ChatSnapshot, bool) {
	s, ok := c.states[id]
	return s, ok
}

func (c *chatFixture) Present() []chats.ChatRef { return c.refs }

func (c *chatFixture) OwnedBy(userID int64) []chats.ChatRef {
	owned := []chats.ChatRef{}
	for _, ref := range c.refs {
		if ref.OwnerID == userID && !c.gone[userID] {
			owned = append(owned, ref)
		}
	}
	return owned
}

func (c *chatFixture) Evict(id int64) {
	c.evicted = append(c.evicted, id)
	if c.onEvict != nil {
		c.onEvict(id)
	}
}

type settingsFixture struct{ rendered []int64 }

func (s *settingsFixture) Render(id int64, lang string) settings.Schema {
	s.rendered = append(s.rendered, id)
	return settings.Schema{SchemaVersion: 1, Specs: []settings.RenderedSpec{{
		Feature: "guard", Title: "Guard (" + lang + ")", ETag: "current",
		Groups: []settings.RenderedGroup{}, Fields: []settings.RenderedField{},
		Values: map[string]json.RawMessage{"enabled": json.RawMessage("true")},
	}}}
}

type recordedLog struct {
	mu      sync.Mutex
	records []string
}

func (l *recordedLog) Log(_ context.Context, level slog.Level, message string, attrs ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.records = append(l.records, fmt.Sprint(level, " ", message, " ", attrs))
}

func requireStatus(t *testing.T, got *httptest.ResponseRecorder, status int) {
	t.Helper()
	if got.Code != status {
		t.Fatalf("response = %d %s, want %d", got.Code, got.Body, status)
	}
}

func assertJSON(t *testing.T, got *httptest.ResponseRecorder, status int, body string) {
	t.Helper()
	requireStatus(t, got, status)
	actual := decodeJSON[any](t, got)
	var expected any
	if err := json.Unmarshal([]byte(body), &expected); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(actual, expected) {
		t.Fatalf("response = %s, want %s", got.Body, body)
	}
}

func decodeJSON[T any](t *testing.T, got *httptest.ResponseRecorder) T {
	t.Helper()
	var value T
	if err := json.Unmarshal(got.Body.Bytes(), &value); err != nil {
		t.Fatalf("invalid JSON response %q: %v", got.Body.String(), err)
	}
	return value
}

func assertError(t *testing.T, got *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	requireStatus(t, got, status)
	body := decodeJSON[struct {
		Error api.ErrorBody `json:"error"`
	}](t, got)
	if body.Error.Code != code || body.Error.Message == "" {
		t.Fatalf("response = %s, want localized %s error", got.Body, code)
	}
}

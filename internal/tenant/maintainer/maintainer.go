package maintainer

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/VictoriaMetrics/metrics"

	"github.com/INKCR0W/yabot/internal/platform/i18n"
	"github.com/INKCR0W/yabot/internal/platform/miniapp/api"
	"github.com/INKCR0W/yabot/internal/platform/sender"
	"github.com/INKCR0W/yabot/internal/platform/store"
	"github.com/INKCR0W/yabot/internal/tenant/chats"
	"github.com/INKCR0W/yabot/internal/tenant/peerlist"
	"github.com/INKCR0W/yabot/internal/tenant/settings"
)

type Deps struct {
	// Maintainers are the configured maintainer user IDs. They authorize requests and receive alerts.
	// The slice is read concurrently and must not be modified after New.
	Maintainers []int64
	Store       interface {
		Read() *sql.DB
		Write(store.Op, func(error)) error
	}
	Chats interface {
		State(chatID int64) (chats.ChatSnapshot, bool)
		Present() []chats.ChatRef
		OwnedBy(userID int64) []chats.ChatRef
		Evict(chatID int64)
	}
	Lists interface {
		Page(ctx context.Context, kind peerlist.Kind, chatID, after int64) ([]peerlist.Entry, int64, bool, error)
		Listed(kind peerlist.Kind, chatID, peerID int64) bool
		Add(ctx context.Context, kind peerlist.Kind, chatID, peerID int64, valid func() bool) error
		Remove(ctx context.Context, kind peerlist.Kind, chatID, peerID int64, valid func() bool) (bool, error)
	}
	Settings interface {
		Render(chatID int64, lang string) settings.Schema
	}
	Sender  interface{ Enqueue(sender.Request) error }
	Catalog interface {
		Register(string, fs.FS) error
		T(string, string, i18n.Args) string
		HTML(string, string, i18n.Args) string
	}
	// UserLanguage returns a maintainer's raw preference, or an empty string when none is set.
	UserLanguage func(userID int64) string
	API          interface {
		Error(http.ResponseWriter, *http.Request, int, string)
		WriteJSON(http.ResponseWriter, int, any)
	}
	Log interface {
		Log(context.Context, slog.Level, string, ...any)
	}
	Metrics interface{ GetOrCreateCounter(string) *metrics.Counter }
	Now     func() time.Time
	Version string   // Version of the running program.
	Updates *Updates // Nil turns updates off.
	// Classifier is nil without a classifier service, which leaves out its routes.
	Classifier Classifier
}

//go:embed en.toml zh-Hans.toml
var translations embed.FS

type Maintainer struct {
	deps           Deps
	alerts         atomic.Pointer[alertSettings]
	updateSettings atomic.Pointer[updateSettings]
	queue          chan alertJob
	notices        chan notice
	stop           chan struct{}
	updates        sync.WaitGroup
	failedRelease  string // Never installed automatically. Set before the first OfferUpdate.

	mu           sync.Mutex
	running      bool
	failures     map[string]*verifierFailures
	announcement *announcementProgress
	service      context.Context // Canceled when shutdown begins. Set by Start.
	isUpdating   bool            // Set while the only update slot is taken.
}

// New creates the maintainer API. Call Start before serving routes mounted on the shared Mini App API.
// With Deps.Updates it must run before the Router freezes and the dispatcher starts.
func New(deps Deps) (*Maintainer, error) {
	if deps.Store == nil || deps.Chats == nil || deps.Lists == nil || deps.Settings == nil || deps.Sender == nil ||
		deps.Catalog == nil || deps.UserLanguage == nil || deps.API == nil || deps.Log == nil || deps.Metrics == nil {
		return nil, errors.New("maintainer: store, chats, lists, settings, sender, catalog, user language, API, logger and metrics are required")
	}
	if deps.Updates != nil && !deps.Updates.isComplete() {
		return nil, errors.New("maintainer: updates need a router, dispatcher, updater, readiness, update check, switch and releases page")
	}
	if err := deps.Catalog.Register("maintainer", translations); err != nil {
		return nil, fmt.Errorf("register maintainer translations: %w", err)
	}
	if deps.Now == nil {
		deps.Now = time.Now
	}
	m := &Maintainer{
		deps: deps, queue: make(chan alertJob, alertQueueSize), notices: make(chan notice, noticeQueueSize),
		stop: make(chan struct{}), failures: make(map[string]*verifierFailures),
	}
	if deps.Updates != nil {
		m.registerUpdates()
	}
	return m, nil
}

func (*Maintainer) Name() string { return "maintainer" }

func (m *Maintainer) Routes() []api.Route {
	routes := []api.Route{
		{Method: http.MethodGet, Path: "/maintainer/chats", Handler: m.authorize(m.listChats)},
		{Method: http.MethodGet, Path: "/maintainer/chats/{id}/settings", Handler: m.authorize(m.readSettings)},
		{Method: http.MethodGet, Path: "/maintainer/blacklist", Handler: m.authorize(m.readBlacklist)},
		{Method: http.MethodGet, Path: "/maintainer/peers/{ref}", Handler: m.authorize(m.previewPeer)},
		{Method: http.MethodGet, Path: "/maintainer/names", Handler: m.authorize(m.readNames)},
		{Method: http.MethodPut, Path: "/maintainer/blacklist/{id}", Handler: m.authorize(m.editBlacklist)},
		{Method: http.MethodDelete, Path: "/maintainer/blacklist/{id}", Handler: m.authorize(m.editBlacklist)},
		{Method: http.MethodGet, Path: "/maintainer/alerts", Handler: m.authorize(m.readAlerts)},
		{Method: http.MethodPut, Path: "/maintainer/alerts", Handler: m.authorize(m.writeAlerts)},
		{Method: http.MethodGet, Path: "/maintainer/updates", Handler: m.authorize(m.readUpdates)},
		{Method: http.MethodPut, Path: "/maintainer/updates", Handler: m.authorize(m.writeUpdates)},
		{Method: http.MethodGet, Path: "/maintainer/announcements", Handler: m.authorize(m.readAnnouncement)},
		{Method: http.MethodPost, Path: "/maintainer/announcements", Handler: m.authorize(m.announce)},
	}
	if m.deps.Classifier != nil {
		routes = append(routes,
			api.Route{Method: http.MethodGet, Path: "/maintainer/classifier", Handler: m.authorize(m.readClassifier)},
			api.Route{Method: http.MethodPost, Path: "/maintainer/classifier/test", Handler: m.authorize(m.testClassifier)})
	}
	return routes
}

func (m *Maintainer) authorize(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		identity, ok := api.IdentityFrom(r.Context())
		if !ok {
			m.deps.API.Error(w, r, http.StatusUnauthorized, api.CodeUnauthorized)
			return
		}
		if !m.IsMaintainer(identity.UserID) {
			m.countFailure(api.CodeForbidden)
			m.deps.API.Error(w, r, http.StatusForbidden, api.CodeForbidden)
			return
		}
		next(w, r)
	}
}

// IsMaintainer reports whether userID is a configured maintainer. It is safe for concurrent use.
func (m *Maintainer) IsMaintainer(userID int64) bool {
	return slices.Contains(m.deps.Maintainers, userID)
}

func (m *Maintainer) countFailure(code string) {
	m.deps.Metrics.GetOrCreateCounter(fmt.Sprintf(`yabot_maintainer_errors_total{outcome=%q}`, code)).Inc()
}

func (m *Maintainer) fail(w http.ResponseWriter, r *http.Request, status int, code string, level slog.Level, attrs ...any) {
	identity, _ := api.IdentityFrom(r.Context())
	m.deps.Log.Log(r.Context(), level, "maintainer request failed",
		append([]any{"user_id", identity.UserID, "outcome", code}, attrs...)...)
	m.countFailure(code)
	m.deps.API.Error(w, r, status, code)
}

func (m *Maintainer) badRequest(w http.ResponseWriter, r *http.Request) {
	m.fail(w, r, http.StatusBadRequest, api.CodeBadRequest, slog.LevelInfo)
}

func (m *Maintainer) storeFailure(w http.ResponseWriter, r *http.Request, err error) {
	level := slog.LevelError
	switch {
	case errors.Is(err, store.ErrAborted), errors.Is(err, store.ErrFaulted):
		// The writer already logs the failure that caused the abort or fault.
		m.countFailure(api.CodeBusy)
		m.deps.API.Error(w, r, http.StatusServiceUnavailable, api.CodeBusy)
		return
	case errors.Is(err, store.ErrBusy), errors.Is(err, store.ErrClosed),
		errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		level = slog.LevelInfo
	}
	m.fail(w, r, http.StatusServiceUnavailable, api.CodeBusy, level, "error_type", fmt.Sprintf("%T", err))
}

// Stop ends the alert, notice and announcement goroutines without waiting for the request in flight,
// which the sender finishes. Verifier results that arrive later are ignored.
// It does wait for an update, which can take minutes unless the context given to Start has been canceled.
func (m *Maintainer) Stop(ctx context.Context) error {
	m.mu.Lock()
	m.running = false
	if !m.stopping() {
		close(m.stop)
	}
	m.mu.Unlock()
	done := make(chan struct{})
	go func() {
		m.updates.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (m *Maintainer) stopping() bool {
	select {
	case <-m.stop:
		return true
	default:
		return false
	}
}

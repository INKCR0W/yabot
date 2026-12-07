package maintainer

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/VictoriaMetrics/metrics"

	"github.com/INKCR0W/yabot/internal/platform/miniapp/api"
	"github.com/INKCR0W/yabot/internal/platform/sender"
	"github.com/INKCR0W/yabot/internal/platform/store"
	"github.com/INKCR0W/yabot/internal/tenant/chats"
	"github.com/INKCR0W/yabot/internal/tenant/peerlist"
	"github.com/INKCR0W/yabot/internal/tenant/settings"
)

type Deps struct {
	IsMaintainer func(userID int64) bool
	Store        interface {
		Read() *sql.DB
		Write(store.Op, func(error)) error
	}
	Chats interface {
		State(chatID int64) (chats.ChatSnapshot, bool)
		Present() []chats.ChatRef
		Evict(chatID int64)
	}
	Lists interface {
		Page(ctx context.Context, kind peerlist.Kind, chatID, after int64) ([]peerlist.Entry, int64, bool, error)
		Add(ctx context.Context, kind peerlist.Kind, chatID, peerID int64, valid func() bool) error
		Remove(ctx context.Context, kind peerlist.Kind, chatID, peerID int64, valid func() bool) (bool, error)
	}
	Settings interface {
		Render(chatID int64, lang string) settings.Schema
	}
	Sender interface{ Enqueue(sender.Request) error }
	API    interface {
		Error(http.ResponseWriter, *http.Request, int, string)
		WriteJSON(http.ResponseWriter, int, any)
	}
	Log interface {
		Log(context.Context, slog.Level, string, ...any)
	}
	Metrics interface{ GetOrCreateCounter(string) *metrics.Counter }
	Now     func() time.Time
}

type Maintainer struct {
	deps   Deps
	alerts atomic.Pointer[alertSettings]
}

// New creates the maintainer API. Call Start before serving routes mounted on the shared Mini App API.
func New(deps Deps) (*Maintainer, error) {
	if deps.IsMaintainer == nil || deps.Store == nil || deps.Chats == nil || deps.Lists == nil ||
		deps.Settings == nil || deps.Sender == nil || deps.API == nil || deps.Log == nil || deps.Metrics == nil {
		return nil, errors.New("maintainer: authorization, store, chats, lists, settings, sender, API, logger and metrics are required")
	}
	if deps.Now == nil {
		deps.Now = time.Now
	}
	return &Maintainer{deps: deps}, nil
}

func (m *Maintainer) Routes() []api.Route {
	return []api.Route{
		{Method: http.MethodGet, Path: "/maintainer/chats", Handler: m.authorize(m.listChats)},
		{Method: http.MethodGet, Path: "/maintainer/chats/{id}/settings", Handler: m.authorize(m.readSettings)},
		{Method: http.MethodGet, Path: "/maintainer/blacklist", Handler: m.authorize(m.readBlacklist)},
		{Method: http.MethodPut, Path: "/maintainer/blacklist/{id}", Handler: m.authorize(m.editBlacklist)},
		{Method: http.MethodDelete, Path: "/maintainer/blacklist/{id}", Handler: m.authorize(m.editBlacklist)},
		{Method: http.MethodGet, Path: "/maintainer/alerts", Handler: m.authorize(m.readAlerts)},
		{Method: http.MethodPut, Path: "/maintainer/alerts", Handler: m.authorize(m.writeAlerts)},
	}
}

func (m *Maintainer) authorize(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		identity, ok := api.IdentityFrom(r.Context())
		if !ok {
			m.deps.API.Error(w, r, http.StatusUnauthorized, api.CodeUnauthorized)
			return
		}
		if !m.deps.IsMaintainer(identity.UserID) {
			m.countFailure(api.CodeForbidden)
			m.deps.API.Error(w, r, http.StatusForbidden, api.CodeForbidden)
			return
		}
		next(w, r)
	}
}

func (m *Maintainer) countFailure(code string) {
	m.deps.Metrics.GetOrCreateCounter(fmt.Sprintf(`yabot_maintainer_errors_total{outcome=%q}`, code)).Inc()
}

func (m *Maintainer) fail(w http.ResponseWriter, r *http.Request, status int, code string, level slog.Level, attrs ...any) {
	m.deps.Log.Log(r.Context(), level, "maintainer request failed", append([]any{"outcome", code}, attrs...)...)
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

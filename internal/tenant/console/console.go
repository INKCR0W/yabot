package console

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"slices"

	"github.com/VictoriaMetrics/metrics"

	"github.com/INKCR0W/yabot/internal/platform/miniapp/api"
	"github.com/INKCR0W/yabot/internal/tenant/authz"
	"github.com/INKCR0W/yabot/internal/tenant/chats"
	"github.com/INKCR0W/yabot/internal/tenant/contract"
	"github.com/INKCR0W/yabot/internal/tenant/settings"
)

type Deps struct {
	API interface {
		Mount(api.Routes)
		Error(http.ResponseWriter, *http.Request, int, string)
		ErrorFor(*http.Request, string) api.ErrorBody
		WriteJSON(http.ResponseWriter, int, any)
	}
	Authz interface {
		Authorize(context.Context, int64, int64, string, authz.Op) (authz.Grant, error)
		ChatsOf(userID int64) []authz.ChatRef
	}
	Chats interface {
		State(chatID int64) (chats.ChatSnapshot, bool)
		Purge(ctx context.Context, chatID int64) error
	}
	Settings interface {
		Render(chatID int64, lang string) settings.Schema
		PermGroup(feature string) (string, bool)
		Patch(ctx context.Context, feature string, chatID int64, actor settings.Actor, patch map[string]json.RawMessage, ifMatch string) (settings.PatchResult, error)
		LocalizeFields(lang string, result settings.PatchResult) map[string]settings.LocalizedFieldResult
	}
	Summarizers []contract.Summarizer
	UserErasers []contract.UserEraser
	PolicyURL   string
	Data        []string
	Log         interface {
		Log(context.Context, slog.Level, string, ...any)
	}
	Metrics interface{ GetOrCreateCounter(string) *metrics.Counter }
}

type Console struct {
	deps Deps
}

// New mounts the console on the shared Mini App API before the HTTP server starts.
func New(deps Deps) (*Console, error) {
	if deps.API == nil || deps.Authz == nil || deps.Chats == nil || deps.Settings == nil ||
		deps.Log == nil || deps.Metrics == nil {
		return nil, errors.New("console: API, authz, chats, settings, logger and metrics are required")
	}
	deps.Summarizers = slices.Clone(deps.Summarizers)
	deps.UserErasers = slices.Clone(deps.UserErasers)
	deps.Data = append(make([]string, 0, len(deps.Data)), deps.Data...)
	c := &Console{deps: deps}
	deps.API.Mount(c)
	return c, nil
}

// Routes supplies relative paths and handlers to the Mini App authentication middleware.
func (c *Console) Routes() []api.Route {
	return []api.Route{
		{Method: http.MethodGet, Path: "/me/chats", Handler: http.HandlerFunc(c.listChats)},
		{Method: http.MethodGet, Path: "/chats/{id}", Handler: c.withView(c.chatDetail)},
		{Method: http.MethodGet, Path: "/chats/{id}/settings", Handler: c.withView(c.chatSettings)},
		{Method: http.MethodPut, Path: "/chats/{id}/settings/{feature}", Handler: http.HandlerFunc(c.patchSettings)},
		{Method: http.MethodPost, Path: "/chats/{id}/purge", Handler: http.HandlerFunc(c.purgeChat)},
		{Method: http.MethodGet, Path: "/me/privacy", Handler: http.HandlerFunc(c.privacy)},
		{Method: http.MethodPost, Path: "/me/delete", Handler: http.HandlerFunc(c.deleteUser)},
	}
}

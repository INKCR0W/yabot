package console

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"time"

	"github.com/VictoriaMetrics/metrics"
	"github.com/go-telegram/bot/models"

	"github.com/INKCR0W/yabot/internal/platform/httpx"
	"github.com/INKCR0W/yabot/internal/platform/miniapp/api"
	"github.com/INKCR0W/yabot/internal/platform/sender"
	"github.com/INKCR0W/yabot/internal/tenant/access"
	"github.com/INKCR0W/yabot/internal/tenant/authz"
	"github.com/INKCR0W/yabot/internal/tenant/chats"
	"github.com/INKCR0W/yabot/internal/tenant/contract"
	"github.com/INKCR0W/yabot/internal/tenant/erasure"
	"github.com/INKCR0W/yabot/internal/tenant/moderation"
	"github.com/INKCR0W/yabot/internal/tenant/peerlist"
	"github.com/INKCR0W/yabot/internal/tenant/settings"
)

type peerLists interface {
	Page(ctx context.Context, kind peerlist.Kind, chatID, after int64) ([]peerlist.Entry, int64, bool, error)
	Listed(kind peerlist.Kind, chatID, peerID int64) bool
	Count(kind peerlist.Kind, chatID int64) int
	Add(ctx context.Context, kind peerlist.Kind, chatID, peerID int64, valid func() bool) error
	Remove(ctx context.Context, kind peerlist.Kind, chatID, peerID int64, valid func() bool) (bool, error)
}

type Deps struct {
	API interface {
		Error(http.ResponseWriter, *http.Request, int, string)
		ErrorFor(*http.Request, string) api.ErrorBody
		WriteJSON(http.ResponseWriter, int, any)
	}
	Authz interface {
		Authorize(context.Context, int64, int64, string, authz.Op) (authz.Grant, error)
		Recheck(ctx context.Context, userID, chatID int64, op authz.Op, basis access.Basis) (authz.Grant, error)
		ChatsOf(userID int64) []authz.ChatRef
		SharedWith(userID int64) []authz.ChatRef
		ConfirmOwner(ctx context.Context, userID, chatID int64) (creator, anonymous bool, err error)
	}
	Chats interface {
		State(chatID int64) (chats.ChatSnapshot, bool)
		ReportMigrated(oldID, newID int64)
		Purge(ctx context.Context, chatID, userID int64, epoch uint64) error
		ClaimToken(userID, chatID int64) (chats.ClaimToken, error)
		SetOwner(ctx context.Context, chatID, userID int64, token chats.ClaimToken) error
		// RefreshForView waits a bounded time for a fresh Probe and reports nothing.
		RefreshForView(ctx context.Context, chatID int64)
		// RefreshAdmins does the same without a rate limit.
		RefreshAdmins(ctx context.Context, chatID int64)
	}
	Settings interface {
		Render(chatID int64, lang string) settings.Schema
		PermGroup(feature string) (string, bool)
		Patch(ctx context.Context, feature string, chatID int64, actor settings.Actor, patch map[string]json.RawMessage, ifMatch string, valid func() bool) (settings.PatchResult, error)
		Copy(ctx context.Context, fromChat, toChat int64, actor settings.Actor, valid func() bool) error
		LocalizeFields(lang string, result settings.PatchResult) map[string]settings.LocalizedFieldResult
	}
	Lists      peerLists
	Moderation interface {
		Block(ctx context.Context, chatID, userID int64, valid func() bool) error
		Ban(ctx context.Context, chatID int64, chatType models.ChatType, userID int64, valid func() bool) (moderation.Outcome, error)
	}
	Sender interface{ Enqueue(sender.Request) error }
	Prefs  interface {
		Language(userID int64) string
		SetLanguage(ctx context.Context, userID int64, lang string) error
	}
	// Erasure must be shared with the modules that write user identities.
	Erasure     *erasure.Gate
	Summarizers []contract.Summarizer
	// Applications may be called concurrently.
	Applications contract.ApplicationLog
	// Ads is nil without a classifier service, which leaves out its routes. It may be called concurrently.
	Ads         contract.AdLog
	Stats       contract.StatsReader
	UserErasers []contract.UserEraser
	// Maintainer is the maintainer service's IsMaintainer; it may be called concurrently.
	Maintainer func(userID int64) bool
	// HasClassifier shows maintainers the page for testing the classifier service.
	HasClassifier bool
	Log           interface {
		Log(context.Context, slog.Level, string, ...any)
	}
	Metrics interface{ GetOrCreateCounter(string) *metrics.Counter }
	Now     func() time.Time
}

type Console struct {
	deps              Deps
	claimByUser       *httpx.KeyedLimiter[int64]
	claimRequests     *httpx.KeyedLimiter[int64]
	claimSubmissions  *httpx.KeyedLimiter[int64]
	claimWindowOrigin time.Time
}

// New requires at least one user eraser. The caller mounts the result on the shared Mini App API before the server starts.
func New(deps Deps) (*Console, error) {
	if deps.API == nil || deps.Authz == nil || deps.Chats == nil || deps.Settings == nil || deps.Lists == nil || deps.Moderation == nil ||
		deps.Sender == nil || deps.Prefs == nil || deps.Erasure == nil || deps.Maintainer == nil || deps.Applications == nil ||
		deps.Stats == nil || deps.Log == nil || deps.Metrics == nil {
		return nil, errors.New("console: API, authz, chats, settings, lists, moderation, sender, preferences, erasure gate, maintainer, applications, statistics, logger and metrics are required")
	}
	if len(deps.UserErasers) == 0 {
		return nil, errors.New("console: at least one user eraser is required")
	}
	deps.Summarizers = slices.Clone(deps.Summarizers)
	deps.UserErasers = slices.Clone(deps.UserErasers)
	if deps.Now == nil {
		deps.Now = time.Now
	}
	const (
		claimLimiterCapacity = 10_000
		requestsPerMinute    = 10
		secondsPerMinute     = float64(time.Minute / time.Second)
	)
	return &Console{
		deps:              deps,
		claimWindowOrigin: deps.Now(),
		claimByUser: httpx.NewKeyedLimiter[int64](1/secondsPerMinute, 1, claimLimiterCapacity,
			deps.Metrics.GetOrCreateCounter(`yabot_console_claim_limiter_evictions_total{scope="user"}`).Inc),
		claimRequests: httpx.NewKeyedLimiter[int64](requestsPerMinute/secondsPerMinute, requestsPerMinute, claimLimiterCapacity,
			deps.Metrics.GetOrCreateCounter(`yabot_console_claim_limiter_evictions_total{scope="chat_request"}`).Inc),
		claimSubmissions: httpx.NewKeyedLimiter[int64](1/secondsPerMinute, 1, claimLimiterCapacity,
			deps.Metrics.GetOrCreateCounter(`yabot_console_claim_limiter_evictions_total{scope="chat_submission"}`).Inc),
	}, nil
}

func (c *Console) Routes() []api.Route {
	routes := []api.Route{
		{Method: http.MethodGet, Path: "/me/chats", Handler: http.HandlerFunc(c.listChats)},
		{Method: http.MethodPut, Path: "/me/language", Handler: http.HandlerFunc(c.setLanguage)},
		{Method: http.MethodPost, Path: "/chats/{id}/claim", Handler: http.HandlerFunc(c.claimChat)},
		{Method: http.MethodGet, Path: "/chats/{id}", Handler: c.serveView(authz.Read, c.chatDetail, true)},
		{Method: http.MethodGet, Path: "/chats/{id}/settings", Handler: c.withView(authz.View, c.chatSettings)},
		{Method: http.MethodPut, Path: "/chats/{id}/settings/{feature}", Handler: http.HandlerFunc(c.patchSettings)},
		{Method: http.MethodPost, Path: "/chats/{id}/settings/copy", Handler: http.HandlerFunc(c.copySettings)},
		{Method: http.MethodPost, Path: "/chats/{id}/applicants/{user_id}/ban", Handler: http.HandlerFunc(c.banUser)},
		{Method: http.MethodPost, Path: "/chats/{id}/purge", Handler: http.HandlerFunc(c.purgeChat)},
		{Method: http.MethodPost, Path: "/me/delete", Handler: http.HandlerFunc(c.deleteUser)},
		{Method: http.MethodGet, Path: "/chats/{id}/peers/{user_id}", Handler: c.withView(authz.Read, c.previewPeer)},
		{Method: http.MethodGet, Path: "/chats/{id}/applications", Handler: c.withView(authz.Read, c.readApplications)},
		{Method: http.MethodGet, Path: "/chats/{id}/names", Handler: c.withView(authz.Read, c.readNames)},
		{Method: http.MethodGet, Path: "/chats/{id}/applicants/{user_id}", Handler: c.withView(authz.Read, c.readApplicant)},
		{Method: http.MethodGet, Path: "/chats/{id}/members", Handler: c.withView(authz.Read, c.readMembers)},
		{Method: http.MethodGet, Path: "/chats/{id}/admins", Handler: c.withView(authz.View, c.readAdmins)},
	}
	if c.deps.Ads != nil {
		routes = append(routes,
			api.Route{Method: http.MethodGet, Path: "/chats/{id}/ads", Handler: c.withView(authz.Read, c.readAds)},
			api.Route{Method: http.MethodGet, Path: "/chats/{id}/ads/{ad_id}", Handler: c.withView(authz.Read, c.readAd)},
			api.Route{Method: http.MethodPost, Path: "/chats/{id}/ads/{ad_id}/delete", Handler: c.handleAd(contract.DeleteAd)},
			api.Route{Method: http.MethodPost, Path: "/chats/{id}/ads/{ad_id}/ban", Handler: c.handleAd(contract.BanAdSender)},
			api.Route{Method: http.MethodPost, Path: "/chats/{id}/ads/{ad_id}/dismiss", Handler: c.handleAd(contract.DismissAd)})
	}
	for _, list := range [...]struct {
		kind       peerlist.Kind
		read, edit authz.Op
	}{
		{peerlist.Blacklist, authz.Read, authz.Moderate},
		{peerlist.Operators, authz.View, authz.Edit},
		{peerlist.Managers, authz.View, authz.Edit},
	} {
		path := "/chats/{id}/" + string(list.kind)
		edit := c.editList(list.kind, list.edit)
		routes = append(routes,
			api.Route{Method: http.MethodGet, Path: path, Handler: c.withView(list.read, c.readList(list.kind))},
			api.Route{Method: http.MethodPut, Path: path + "/{user_id}", Handler: edit},
			api.Route{Method: http.MethodDelete, Path: path + "/{user_id}", Handler: edit},
		)
	}
	return routes
}

package guard

import (
	"context"
	"database/sql"
	"errors"
	"io/fs"
	"log/slog"
	"strings"
	"time"

	"github.com/VictoriaMetrics/metrics"
	"github.com/go-telegram/bot/models"

	"github.com/INKCR0W/yabot/internal/platform/dispatch"
	"github.com/INKCR0W/yabot/internal/platform/i18n"
	"github.com/INKCR0W/yabot/internal/platform/miniapp/api"
	"github.com/INKCR0W/yabot/internal/platform/sender"
	"github.com/INKCR0W/yabot/internal/platform/store"
	"github.com/INKCR0W/yabot/internal/tenant/chats"
	"github.com/INKCR0W/yabot/internal/tenant/erasure"
	"github.com/INKCR0W/yabot/internal/tenant/notify"
	"github.com/INKCR0W/yabot/internal/tenant/settings"
	"github.com/INKCR0W/yabot/internal/verifier"
)

const SpaceGuard dispatch.Space = 2

const joinRoute = "chat_join_request"

type guardStore interface {
	Statement(string) *store.Statement
	Read() *sql.DB
	Write(store.Op, func(error)) error
	WriteWait(context.Context, store.Op) error
}

type requestSender interface {
	Enqueue(sender.Request) error
	WouldMiss(sender.Class, int64, string, time.Time) bool
	SetChatWeight(int64, float64, time.Time)
}

type taskScheduler interface {
	At(time.Time, dispatch.Key, dispatch.Task)
}
type chatReporter interface {
	ReportUnknown(int64)
	ReportPermissionLost(int64)
	ReportMigrated(int64, int64)
}

type Deps struct {
	API        *api.API
	Dispatcher *dispatch.Dispatcher
	Router     interface{ Register(dispatch.Route) }
	Store      guardStore
	Sender     requestSender
	Scheduler  taskScheduler
	Chats      chats.View
	Reporter   chatReporter
	Notifier   interface{ Send(notify.Notice) }
	// UserLanguage returns a user's raw preference, or an empty string when none is set.
	UserLanguage func(userID int64) string
	Settings     *settings.Registry
	Verifiers    *verifier.Registry
	Catalog      interface {
		Register(string, fs.FS) error
		T(string, string, i18n.Args) string
		HTML(string, string, i18n.Args) string
	}
	Janitor interface {
		Register(string, time.Duration, func(context.Context) (int, error))
	}
	Skew interface {
		Age(time.Time, int64) time.Duration
	}
	Now           func() time.Time
	StatsLocation *time.Location
	Log           *slog.Logger
	Metrics       *metrics.Set
	Blacklisted   func(chatID, userID int64) bool
	PublicBaseURL string
	BotUsername   string
	// HMACKey signs private verification links; it must be 32 bytes.
	HMACKey          []byte
	PresentBudget    time.Duration
	BacklogCutoff    time.Duration
	MaxActivePerChat int
	MaxActiveTotal   int
	RaidWeight       float64

	// ServiceResult, when set, hears whether a verifier or the classifier worked. It must return quickly.
	ServiceResult func(kind string, ok bool)
	// Classifier is nil without a classifier service, which leaves out the check of names and bios.
	Classifier Classifier
	Erasure    *erasure.Gate
}

type Guard struct {
	deps     Deps
	writes   sessionWrites
	webApp   string
	settings *settings.Handle[Settings]
	shards   *dispatch.Local[*shardState]
	quota    sessionQuota
	raid     *raidMeter
	metrics  guardMetrics
}

// New must run before settings are frozen and before the dispatcher, Mini App server, and janitor start.
func New(d Deps) (*Guard, error) {
	if d.API == nil || d.Dispatcher == nil || d.Router == nil || d.Store == nil || d.Sender == nil || d.Scheduler == nil ||
		d.Chats == nil || d.Reporter == nil || d.Settings == nil || d.Verifiers == nil || d.Catalog == nil ||
		d.Notifier == nil || d.UserLanguage == nil || d.Janitor == nil || d.Skew == nil || d.Now == nil || d.PublicBaseURL == "" ||
		d.BotUsername == "" || d.Erasure == nil {
		return nil, errors.New("guard: missing required dependency")
	}
	if d.StatsLocation == nil {
		return nil, errors.New("guard: missing statistics time zone")
	}
	if len(d.HMACKey) != 32 {
		return nil, errors.New("guard: HMAC key must be 32 bytes")
	}
	if d.Log == nil {
		d.Log = slog.New(slog.DiscardHandler)
	}
	kinds := d.Verifiers.Kinds()
	if len(kinds) == 0 {
		return nil, errors.New("guard: at least one verifier is required")
	}
	if err := d.Catalog.Register("guard", guardTranslations); err != nil {
		return nil, err
	}
	handle, err := registerSettings(d.Settings, kinds, d.Classifier != nil)
	if err != nil {
		return nil, err
	}
	g := &Guard{deps: d, writes: prepareSessionWrites(d.Store, d.StatsLocation), settings: handle, webApp: strings.TrimSuffix(d.PublicBaseURL, "/") + "/v/",
		shards: dispatch.NewLocal(d.Dispatcher, newShardState), raid: newRaidMeter(d.Now),
		quota: sessionQuota{maxChat: d.MaxActivePerChat, maxTotal: d.MaxActiveTotal, chats: make(map[int64]int)},
	}
	g.metrics = newGuardMetrics(d.Metrics, func() float64 {
		return float64(g.raid.active(func(chat int64) int { return g.chatSettings(chat, g.chatState(chat)).RaidRate }))
	})
	d.Dispatcher.RegisterSpace("guard", SpaceGuard)
	d.Dispatcher.OnTick(g.reconcileChats)
	d.Dispatcher.OnTick(func(_ context.Context, sh *dispatch.Shard) {
		if sh.Index() == 0 {
			for _, record := range g.raid.sweep() {
				g.sendRaidSummary(record)
			}
		}
	})
	d.Router.Register(dispatch.Route{
		Name: joinRoute, Kinds: dispatch.KindChatJoinRequest.Mask(), Critical: true,
		Key: func(u *models.Update) dispatch.Key {
			return keyOf(u.ChatJoinRequest.Chat.ID, u.ChatJoinRequest.From.ID)
		},
		Handle: g.handleApplication,
	})
	g.mountAPI()
	d.Janitor.Register("guard_history", time.Hour, g.historySweeper())
	return g, nil
}

func keyOf(chat, user int64) dispatch.Key { return dispatch.Key{Space: SpaceGuard, A: chat, B: user} }

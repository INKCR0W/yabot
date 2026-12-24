package chats

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/VictoriaMetrics/metrics"
	"github.com/go-telegram/bot/models"

	"github.com/INKCR0W/yabot/internal/platform/dispatch"
	"github.com/INKCR0W/yabot/internal/platform/i18n"
	"github.com/INKCR0W/yabot/internal/platform/sender"
	"github.com/INKCR0W/yabot/internal/platform/store"
	"github.com/INKCR0W/yabot/internal/tenant/contract"
	"github.com/INKCR0W/yabot/internal/tenant/erasure"
	"github.com/INKCR0W/yabot/internal/tenant/notify"
)

const SpaceChat dispatch.Space = 1

const (
	ErrBusy              chatError = "chats: capacity exhausted"
	ErrForbidden         chatError = "chats: forbidden"
	ErrMembershipChanged chatError = "chats: bot membership changed"

	memberRoute = "my_chat_member"
	adminRoute  = "chat_member"
)

type chatError string

func (e chatError) Error() string { return string(e) }

type Store interface {
	Read() *sql.DB
	Write(store.Op, func(error)) error
}

type Dispatcher interface {
	RegisterSpace(string, dispatch.Space)
	OnTick(func(context.Context, *dispatch.Shard))
	Submit(dispatch.Key, dispatch.Task) error
	RunOnAll(context.Context, dispatch.AsyncTask) error
}

type Router interface {
	Register(dispatch.Route)
}

type Sender interface {
	Enqueue(sender.Request) error
}

type Notifier interface {
	Send(notify.Notice)
}

type Janitor interface {
	Register(string, time.Duration, func(context.Context) (int, error))
}

type Catalog interface {
	Register(string, fs.FS) error
	T(string, string, i18n.Args) string
	HTML(string, string, i18n.Args) string
}

type Deps struct {
	Store      Store
	Dispatcher Dispatcher
	Router     Router
	Sender     Sender
	Notifier   Notifier
	Banned     func(chatID int64) bool // Required and safe to call concurrently.
	Janitor    Janitor
	Purgers    []contract.ChatPurger
	Catalog    Catalog
	// ObserveAdmins gets the administrators with permission to ban, without the owner and bots, from each Probe that
	// read them. It runs on sender goroutines and must not block. valid reports whether the bot stayed in the chat.
	ObserveAdmins    func(chatID int64, admins []int64, mark erasure.Mark, valid func() bool)
	UserLanguage     func(userID int64) string // Returns an empty string when the user has no preference.
	Erasure          *erasure.Gate
	Log              *slog.Logger
	Metrics          *metrics.Set
	Now              func() time.Time
	BotID            int64
	BotUsername      string
	AsksToDelete     bool // Also ask groups for the right to delete messages.
	AcceptNewChats   bool
	RemovedRetention time.Duration
	IdleLeaveAfter   time.Duration
	// PurgeLeaveEvery defaults to five minutes when zero, otherwise it must be at least one second.
	PurgeLeaveEvery time.Duration
}

type Chats struct {
	view
	maintenance
	store         Store
	dispatch      Dispatcher
	sender        Sender
	notifier      Notifier
	banned        func(int64) bool
	purgers       []contract.ChatPurger
	catalog       Catalog
	userLanguage  func(int64) string
	observeAdmins func(int64, []int64, erasure.Mark, func() bool)
	erasure       *erasure.Gate
	log           *slog.Logger
	metrics       *metrics.Set
	now           func() time.Time
	botID         int64
	botUsername   string
	asksToDelete  bool
	policy        Policy
	shards        sync.Map
	ready         atomic.Bool
	reports       reportQueue
}

var (
	_ View                = (*Chats)(nil)
	_ Reporter            = (*Chats)(nil)
	_ contract.UserEraser = (*Chats)(nil)
)

//go:embed en.toml zh-Hans.toml
var chatTranslations embed.FS

const periodicProbeInterval = 24 * time.Hour

func New(d Deps) (*Chats, error) {
	if d.Store == nil || d.Dispatcher == nil || d.Router == nil || d.Sender == nil || d.Notifier == nil ||
		d.Janitor == nil || d.Catalog == nil || d.UserLanguage == nil || d.Erasure == nil {
		return nil, errors.New("chats: store, dispatcher, router, sender, notifier, janitor, catalog, user language and erasure gate are required")
	}
	if d.Banned == nil {
		return nil, errors.New("chats: banned lookup is required")
	}
	if d.BotID <= 0 || !validUsername(d.BotUsername) {
		return nil, errors.New("chats: a bot ID and username are required")
	}
	removed, idle := d.RemovedRetention, d.IdleLeaveAfter
	if removed == 0 {
		removed = 30 * 24 * time.Hour
	}
	if idle == 0 {
		idle = 7 * 24 * time.Hour
	}
	if removed < time.Second || idle < time.Second {
		return nil, errors.New("chats: retention and idle intervals must be at least one second")
	}
	purgeLeaveEvery := d.PurgeLeaveEvery
	if purgeLeaveEvery == 0 {
		purgeLeaveEvery = 5 * time.Minute
	}
	if purgeLeaveEvery < time.Second {
		return nil, errors.New("chats: purge leave interval must be at least one second")
	}
	if d.Now == nil {
		d.Now = time.Now
	}
	if d.Log == nil {
		d.Log = slog.New(slog.DiscardHandler)
	}
	if err := d.Catalog.Register("chats", chatTranslations); err != nil {
		return nil, fmt.Errorf("register chats translations: %w", err)
	}
	c := &Chats{
		store: d.Store, dispatch: d.Dispatcher, sender: d.Sender, notifier: d.Notifier, catalog: d.Catalog, erasure: d.Erasure,
		banned: d.Banned, userLanguage: d.UserLanguage, observeAdmins: d.ObserveAdmins,
		purgers: append([]contract.ChatPurger(nil), d.Purgers...),
		log:     d.Log, metrics: d.Metrics, now: d.Now, botID: d.BotID, botUsername: d.BotUsername, asksToDelete: d.AsksToDelete,
		policy:  Policy{AcceptNewChats: d.AcceptNewChats, RemovedRetention: removed, IdleLeaveAfter: idle},
		reports: reportQueue{entries: make(map[reportKey]reportEntry)},
	}
	c.view.init(d.Metrics)
	if d.Metrics != nil {
		c.reports.dropped = d.Metrics.GetOrCreateCounter(`yabot_chats_reports_dropped_total{reason="capacity"}`)
	}
	d.Dispatcher.RegisterSpace("chat", SpaceChat)
	d.Dispatcher.OnTick(c.tick)
	d.Router.Register(dispatch.Route{
		Name: memberRoute, Kinds: dispatch.KindMyChatMember.Mask(), Critical: true,
		Match: func(u *models.Update) bool {
			_, ok := MemberUpdateOf(u)
			return ok
		},
		Key:    func(u *models.Update) dispatch.Key { return keyOf(u.MyChatMember.Chat.ID) },
		Handle: c.handleMemberUpdate,
	})
	// Telegram sends every membership change of every group; Match drops the ones that change no administrator.
	d.Router.Register(dispatch.Route{
		Name: adminRoute, Kinds: dispatch.KindChatMember.Mask(), Match: changesAdmins,
		Key:    func(u *models.Update) dispatch.Key { return keyOf(u.ChatMember.Chat.ID) },
		Handle: c.handleAdminChange,
	})
	d.Janitor.Register("chats_probe", 5*time.Second, c.periodicProbe)
	d.Janitor.Register("chats_idle", time.Hour, c.idleSweep)
	d.Janitor.Register("chats_purge", time.Minute, c.purgeSweep)
	d.Janitor.Register("chats_purge_leave", purgeLeaveEvery, c.purgeLeaveSweep)
	return c, nil
}

func validUsername(name string) bool {
	if name == "" {
		return false
	}
	for _, ch := range name {
		if !(ch >= 'a' && ch <= 'z' || ch >= 'A' && ch <= 'Z' || ch >= '0' && ch <= '9' || ch == '_') {
			return false
		}
	}
	return true
}

func keyOf(id int64) dispatch.Key { return dispatch.Key{Space: SpaceChat, A: id} }

func (c *Chats) Name() string { return "chats" }

// Start requires a running store and dispatcher and a migrated schema.
func (c *Chats) Start(ctx context.Context) error {
	err := readRecords(ctx, c.store.Read(), func(row Record) error {
		return c.submitPreload(ctx, row)
	})
	if err == nil {
		// The barrier is behind all keyed preload tasks in each shard's inbox.
		err = c.dispatch.RunOnAll(ctx, func(_ context.Context, sh *dispatch.Shard, done func(error)) {
			local := c.local(sh)
			for _, entity := range local.records {
				local.epoch++
				entity.state.MemberEpoch = local.epoch
				c.publish(entity)
			}
			done(nil)
		})
	}
	if err != nil {
		c.count("yabot_chats_load_errors_total")
		c.log.Error("chats preload failed", "error", err)
		return fmt.Errorf("preload chats: %w", err)
	}
	c.ready.Store(true)
	return nil
}

func (c *Chats) submitPreload(ctx context.Context, row Record) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := c.dispatch.Submit(keyOf(row.ChatID), func(_ context.Context, sh *dispatch.Shard) {
			c.local(sh).records[row.ChatID] = &chatEntity{state: State{Record: row}}
		})
		if !errors.Is(err, dispatch.ErrBusy) {
			return err
		}
		c.count("yabot_chats_preload_busy_total")
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Millisecond):
		}
	}
}

func (c *Chats) Stop(context.Context) error {
	c.ready.Store(false)
	return nil
}

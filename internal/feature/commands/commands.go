package commands

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"runtime/debug"
	"strings"
	"time"

	"github.com/VictoriaMetrics/metrics"
	"github.com/go-telegram/bot/models"

	"github.com/INKCR0W/yabot/internal/platform/dispatch"
	"github.com/INKCR0W/yabot/internal/platform/i18n"
	"github.com/INKCR0W/yabot/internal/platform/sender"
	"github.com/INKCR0W/yabot/internal/tenant/authz"
	"github.com/INKCR0W/yabot/internal/tenant/chats"
	"github.com/INKCR0W/yabot/internal/tenant/moderation"
	"github.com/INKCR0W/yabot/internal/tenant/peerlist"
	"github.com/INKCR0W/yabot/internal/tenant/settings"
)

const (
	SpaceCommand   dispatch.Space = 3
	feature                       = "commands"
	buttonRoute                   = "commands_button"
	commandTimeout                = 130 * time.Second
	// Replies, edits and deletes share the send rate with removals, so a burst of bans can queue for about a minute.
	outboundTimeout = 60 * time.Second
	// Button answers skip the send rate.
	answerTimeout = 5 * time.Second
)

type Deps struct {
	Router     interface{ Register(dispatch.Route) }
	Dispatcher interface{ RegisterSpace(string, dispatch.Space) }
	Sender     interface{ Enqueue(sender.Request) error }
	Chats      interface {
		State(chatID int64) (chats.ChatSnapshot, bool)
		ReportMigrated(oldID, newID int64)
	}
	Authz interface {
		Authorize(ctx context.Context, userID, chatID int64, group string, op authz.Op) (authz.Grant, error)
		Member(ctx context.Context, userID, chatID int64) (authz.Member, error)
	}
	Lists interface {
		Operator(chatID, userID int64) bool
		Remove(ctx context.Context, kind peerlist.Kind, chatID, peerID int64, valid func() bool) (bool, error)
	}
	Moderation interface {
		Ban(ctx context.Context, chatID int64, chatType models.ChatType, userID int64, valid func() bool) (moderation.Outcome, error)
	}
	Settings *settings.Registry
	Catalog  interface {
		Register(string, fs.FS) error
		T(string, string, i18n.Args) string
		HTML(string, string, i18n.Args) string
	}
	UserLanguage  func(userID int64) string
	BotID         int64
	BotUsername   string
	PublicBaseURL string
	// Log may be called on the shard goroutine and must return promptly.
	Log interface {
		Log(context.Context, slog.Level, string, ...any)
	}
	Metrics interface{ GetOrCreateCounter(string) *metrics.Counter }
	Now     func() time.Time
}

type Commands struct {
	deps     Deps
	settings interface{ Get(int64) commandSettings }
	webApp   string
}

// New must run before the Router's first AllowedUpdates or Accept call, before
// the dispatcher starts, and before the settings registry's Freeze call.
func New(d Deps) (*Commands, error) {
	if d.Router == nil || d.Dispatcher == nil || d.Sender == nil || d.Chats == nil ||
		d.Authz == nil || d.Lists == nil || d.Moderation == nil || d.Settings == nil || d.Catalog == nil ||
		d.UserLanguage == nil ||
		d.BotID <= 0 || d.BotUsername == "" || d.PublicBaseURL == "" {
		return nil, errors.New("commands: missing required dependency")
	}
	if d.Now == nil {
		d.Now = time.Now
	}
	if d.Log == nil {
		d.Log = slog.New(slog.DiscardHandler)
	}
	if err := d.Catalog.Register(feature, translations); err != nil {
		return nil, err
	}
	c := &Commands{
		deps: d, settings: registerSettings(d.Settings),
		webApp: strings.TrimSuffix(d.PublicBaseURL, "/") + "/s/",
	}
	d.Dispatcher.RegisterSpace(feature, SpaceCommand)
	d.Router.Register(dispatch.Route{
		Name: feature, Kinds: dispatch.KindMessage.Mask(),
		Match: func(u *models.Update) bool {
			_, ok := parse(u.Message, d.BotUsername)
			return ok
		},
		Key:    func(u *models.Update) dispatch.Key { return commandKey(u.Message.Chat.ID) },
		Handle: c.handleMessage,
	})
	d.Router.Register(dispatch.Route{
		Name: buttonRoute, Kinds: dispatch.KindCallbackQuery.Mask(),
		Match: func(u *models.Update) bool {
			_, ok := parseButton(u.CallbackQuery)
			return ok
		},
		Key: func(u *models.Update) dispatch.Key {
			b, _ := parseButton(u.CallbackQuery)
			return commandKey(b.chatID)
		},
		Handle: c.handleButton,
	})
	return c, nil
}

func (c *Commands) enabled(chatID int64) bool { return c.settings.Get(chatID).Enabled }

func commandKey(chatID int64) dispatch.Key { return dispatch.Key{Space: SpaceCommand, A: chatID} }

func (c *Commands) handleMessage(ctx context.Context, sh *dispatch.Shard, u *models.Update, _ time.Time, _ dispatch.Ack) {
	m, _ := parse(u.Message, c.deps.BotUsername)
	c.enqueue(ctx, sh, m.chatID, m.name, func(ctx context.Context, epoch uint64) string {
		return c.process(ctx, m, epoch)
	})
}

func (c *Commands) handleButton(ctx context.Context, sh *dispatch.Shard, u *models.Update, _ time.Time, _ dispatch.Ack) {
	b, _ := parseButton(u.CallbackQuery)
	c.enqueue(ctx, sh, b.chatID, b.name(), func(ctx context.Context, epoch uint64) string {
		return c.processButton(ctx, b, epoch)
	})
}

func (c *Commands) enqueue(ctx context.Context, sh *dispatch.Shard, chatID int64, name commandName, process func(context.Context, uint64) string) {
	// Checked when the update arrives and again at dequeue, so a command sent while switched off never runs.
	if !c.enabled(chatID) {
		return
	}
	key := commandKey(chatID)
	var epoch uint64
	if name != startCommand {
		snapshot, _ := c.deps.Chats.State(chatID)
		epoch = snapshot.MemberEpoch
	}

	item := dispatch.Item{
		Name: feature,
		Run: func(ctx context.Context, sh *dispatch.Shard) {
			// Items queued behind a running command see a later switch-off here.
			// Private chats never have stored settings, so /start always passes.
			if !c.enabled(chatID) {
				return
			}
			if ctx.Err() != nil {
				c.drop(ctx, chatID, name)
				return
			}
			ticket, ok := sh.AdmitDeferrable()
			if !ok {
				c.drop(ctx, chatID, name)
				return
			}
			sh.Hold(key)
			ctx, cancel := context.WithTimeout(ctx, commandTimeout)
			go c.run(ctx, cancel, ticket, key, name, func() string { return process(ctx, epoch) })
		},
		Abort: func(error) { c.drop(ctx, chatID, name) },
	}
	if !sh.Defer(key, item) {
		c.drop(ctx, chatID, name)
	}
}

func (c *Commands) run(ctx context.Context, cancel context.CancelFunc, ticket dispatch.Ticket, key dispatch.Key, name commandName, process func() string) {
	defer ticket.Complete(func(_ context.Context, sh *dispatch.Shard) { sh.Release(key) })
	defer cancel()
	outcome := "panic"
	defer func() {
		if value := recover(); value != nil {
			c.log(ctx, slog.LevelError, fmt.Sprintf("command panicked (%T)\n%s", value, debug.Stack()), key.A, name, outcome)
		}
		c.count(name, outcome)
	}()
	outcome = process()
}

func (c *Commands) drop(ctx context.Context, chatID int64, name commandName) {
	c.count(name, "dropped")
	c.log(ctx, slog.LevelInfo, "command dropped", chatID, name, "dropped")
}

func (c *Commands) count(name commandName, outcome string) {
	if c.deps.Metrics != nil {
		c.deps.Metrics.GetOrCreateCounter(fmt.Sprintf(`yabot_commands_total{command=%q,outcome=%q}`, name, outcome)).Inc()
	}
}

func (c *Commands) log(ctx context.Context, level slog.Level, message string, chatID int64, name commandName, outcome string) {
	c.deps.Log.Log(ctx, level, message, "chat_id", chatID, "command", string(name), "outcome", outcome)
}

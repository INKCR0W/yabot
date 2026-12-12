package notify

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"sync"
	"time"

	"github.com/VictoriaMetrics/metrics"
	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"

	"github.com/INKCR0W/yabot/internal/platform/sender"
	"github.com/INKCR0W/yabot/internal/platform/telegram"
)

type Notice struct {
	ChatID, OwnerID int64
	Channel         bool
	// Kind is a fixed metric label and scopes cooldown within a chat.
	Kind     string
	Cooldown time.Duration
	// Text is escaped HTML.
	Text string
	// Buttons may contain only URL buttons and are shared by private and group messages. Do not modify them after Send.
	Buttons [][]models.InlineKeyboardButton
}

// Sender accepts requests without waiting for delivery. It calls Done once on success and never on admission error.
type Sender interface {
	Enqueue(sender.Request) error
}

type Deps struct {
	Sender Sender
	// Log runs on shard and sender goroutines, so its handler must return promptly.
	Log     *slog.Logger
	Metrics *metrics.Set
	Now     func() time.Time
}

type Notifier struct {
	sender  Sender
	log     *slog.Logger
	metrics *metrics.Set
	now     func() time.Time

	mu        sync.Mutex
	cooldowns map[cooldownKey]time.Time
}

type cooldownKey struct {
	chatID int64
	kind   string
}

func New(d Deps) (*Notifier, error) {
	if d.Sender == nil {
		return nil, errors.New("notify: sender is required")
	}
	if d.Log == nil {
		d.Log = slog.New(slog.DiscardHandler)
	}
	if d.Now == nil {
		d.Now = time.Now
	}
	return &Notifier{
		sender: d.Sender, log: d.Log, metrics: d.Metrics, now: d.Now,
		cooldowns: make(map[cooldownKey]time.Time),
	}, nil
}

// Send may be called concurrently and returns without waiting for delivery.
func (n *Notifier) Send(notice Notice) {
	if !n.reserveCooldown(notice) {
		n.count(notice.Kind, "cooldown")
		return
	}
	if notice.OwnerID == 0 && notice.Channel {
		n.finishWithLog(notice, "undeliverable", slog.LevelInfo)
		return
	}
	if notice.OwnerID == 0 {
		n.sendGroup(notice)
		return
	}
	n.enqueue(notice, notice.OwnerID, false, func(result sender.Result) {
		if result.Dropped != 0 {
			n.fail(notice, result)
			return
		}
		switch {
		case result.Outcome.Class == telegram.OK:
			n.count(notice.Kind, "private")
		case result.Outcome.Class == telegram.Forbidden,
			result.Outcome.Class == telegram.Done && result.Outcome.Reason == telegram.ChatGone:
			if notice.Channel {
				n.finishWithLog(notice, "undeliverable", slog.LevelInfo)
			} else {
				n.sendGroup(notice)
			}
		default:
			n.fail(notice, result)
		}
	})
}

func (n *Notifier) reserveCooldown(notice Notice) bool {
	if notice.Cooldown == 0 {
		return true
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	now := n.now()
	key := cooldownKey{chatID: notice.ChatID, kind: notice.Kind}
	if now.Before(n.cooldowns[key]) {
		return false
	}
	maps.DeleteFunc(n.cooldowns, func(_ cooldownKey, until time.Time) bool { return !now.Before(until) })
	n.cooldowns[key] = now.Add(notice.Cooldown)
	return true
}

func (n *Notifier) sendGroup(notice Notice) {
	n.enqueue(notice, notice.ChatID, true, func(result sender.Result) {
		if result.Dropped == 0 && result.Outcome.Class == telegram.OK {
			n.count(notice.Kind, "group")
			return
		}
		n.fail(notice, result)
	})
}

func (n *Notifier) enqueue(notice Notice, targetID int64, silent bool, done func(sender.Result)) {
	params := bot.SendMessageParams{
		ChatID: targetID, Text: notice.Text, ParseMode: models.ParseModeHTML, DisableNotification: silent,
		LinkPreviewOptions: &models.LinkPreviewOptions{IsDisabled: new(true)},
	}
	if len(notice.Buttons) != 0 {
		params.ReplyMarkup = models.InlineKeyboardMarkup{InlineKeyboard: notice.Buttons}
	}
	err := n.sender.Enqueue(sender.Request{
		Class: sender.Background, ChatID: targetID, Method: "sendMessage", NoRetry: true,
		Do: func(ctx context.Context, b *bot.Bot) error {
			_, err := b.SendMessage(ctx, &params)
			return telegram.SafeError(err, b.Token())
		},
		Done: done,
	})
	if err != nil {
		n.finishWithLog(notice, "failed", slog.LevelInfo)
	}
}

func (n *Notifier) fail(notice Notice, result sender.Result) {
	if result.Dropped != 0 {
		n.finishWithLog(notice, "failed", slog.LevelInfo)
		return
	}
	switch result.Outcome.Class {
	case telegram.Retry, telegram.Fatal:
		n.count(notice.Kind, "failed")
	case telegram.Forbidden, telegram.Permission, telegram.Migrated, telegram.Done:
		n.finishWithLog(notice, "failed", slog.LevelInfo)
	default:
		n.finishWithLog(notice, "failed", slog.LevelError)
	}
}

func (n *Notifier) finishWithLog(notice Notice, outcome string, level slog.Level) {
	n.count(notice.Kind, outcome)
	n.log.Log(context.Background(), level, "chat notice not delivered", "chat_id", notice.ChatID, "kind", notice.Kind, "outcome", outcome)
}

func (n *Notifier) count(kind, outcome string) {
	if n.metrics != nil {
		n.metrics.GetOrCreateCounter(fmt.Sprintf(`yabot_notify_total{kind=%q,outcome=%q}`, kind, outcome)).Inc()
	}
}

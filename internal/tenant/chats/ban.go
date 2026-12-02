package chats

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/go-telegram/bot"

	"github.com/INKCR0W/yabot/internal/platform/dispatch"
	"github.com/INKCR0W/yabot/internal/platform/sender"
	"github.com/INKCR0W/yabot/internal/platform/telegram"
)

const errBannedLeaveCanceled chatError = "banned chat leave canceled before execution"

func (c *Chats) chatPolicy(chatID int64) Policy {
	policy := c.policy
	policy.Banned = c.banned(chatID)
	return policy
}

func (s *step) applyBan(acceptedMembership bool) {
	if !s.policy.Banned || !s.next.Record.State.isPresent() {
		return
	}
	s.effects = slices.DeleteFunc(s.effects, func(effect Effect) bool {
		switch effect.(type) {
		case OnboardingMessage, DowngradeMessage:
			return true
		default:
			return false
		}
	})
	if acceptedMembership {
		s.effects = append(s.effects, LeaveChat{Source: LeaveBanned})
	}
}

// Evict submits a best-effort leave without waiting for the shard or Telegram.
func (c *Chats) Evict(chatID int64) {
	key := keyOf(chatID)
	if err := c.dispatch.Submit(key, func(_ context.Context, sh *dispatch.Shard) {
		c.sendBannedLeave(sh, key)
	}); err != nil {
		c.count(`yabot_chats_evictions_dropped_total{reason="dispatch_rejected"}`)
		c.log.Info("banned chat eviction could not be submitted", "chat_id", chatID)
	}
}

func (c *Chats) sendBannedLeave(sh *dispatch.Shard, key dispatch.Key) {
	ticket, ok := sh.Admit()
	if !ok {
		c.observeBannedLeave(key.A, sender.DroppedResult(sender.Busy, ErrBusy))
		return
	}
	request := sender.Request{
		Class: sender.Background, ChatID: key.A, Method: "leaveChat",
		Do: func(ctx context.Context, b *bot.Bot) error {
			if !c.banned(key.A) {
				return &telegram.Error{Outcome: telegram.Outcome{Class: telegram.Unknown}, Err: errBannedLeaveCanceled}
			}
			return leaveChat(ctx, b, key.A)
		},
		Done: func(result sender.Result) {
			ticket.Complete(func(_ context.Context, sh *dispatch.Shard) {
				c.enqueueMigrationResult(sh, key, result)
				c.observeBannedLeave(key.A, result)
			})
		},
	}
	if err := c.sender.Enqueue(request); err != nil {
		ticket.Cancel()
		result := sender.Result{Outcome: telegram.Outcome{Class: telegram.Fatal}, Err: err}
		switch {
		case errors.Is(err, sender.ErrBusy):
			result = sender.DroppedResult(sender.Busy, err)
		case errors.Is(err, sender.ErrClosed):
			result = sender.DroppedResult(sender.Shutdown, err)
		}
		c.observeBannedLeave(key.A, result)
	}
}

func (c *Chats) observeBannedLeave(chatID int64, result sender.Result) {
	outcome := outcomeLabel(result.Outcome, result.Dropped)
	if errors.Is(result.Err, errBannedLeaveCanceled) {
		outcome = "canceled"
	}
	c.count(fmt.Sprintf(`yabot_chats_banned_leave_total{outcome=%q}`, outcome))
	switch {
	case outcome == "canceled":
		c.log.Info(errBannedLeaveCanceled.Error(), "chat_id", chatID)
	case result.Outcome.Class == telegram.Fatal && result.Attempts > 0:
		// Sender logs fatal attempts.
	case unexpectedOutcome(result):
		c.log.Error("banned chat leave failed", "chat_id", chatID, "outcome", outcome)
	default:
		c.log.Info("banned chat leave result", "chat_id", chatID, "outcome", outcome)
	}
}

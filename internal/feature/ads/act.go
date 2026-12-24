package ads

import (
	"cmp"
	"context"
	"fmt"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"

	"github.com/INKCR0W/yabot/internal/platform/sender"
	"github.com/INKCR0W/yabot/internal/platform/telegram"
	"github.com/INKCR0W/yabot/internal/tenant/moderation"
)

// Deletions and removals share the send rate with messages, so in a flood they can queue for about a minute.
const actTimeout = time.Minute

// act does what the settings of the group say now; they may have changed during the check.
func (a *Ads) act(j job, found kind) handled {
	done := handled{messageKept, memberUntouched}
	cfg := a.settings.Get(j.chatID)
	chat, ok := a.chatOf(j)
	chosen := cfg.actionFor(found)
	if !ok || !cfg.Enabled || chosen != deleteMessage && chosen != banSender {
		return done
	}
	ctx, cancel := context.WithTimeout(a.ctx, actTimeout)
	defer cancel()
	// The ban comes first because it finds out whether the sender is an administrator now.
	if chosen == banSender {
		outcome, err := a.ban(ctx, j.chatID, chat.Type, j.userID, func() bool {
			_, ok := a.chatOf(j)
			return ok
		})
		if err != nil {
			a.deps.Log.Warn("sender of an advertisement could not be banned", "chat_id", j.chatID, "error", err)
		}
		if outcome == moderation.TargetAdmin {
			return done
		}
		done.member = memberStateOf(outcome)
	}
	done.message = a.deleteMessage(ctx, j.chatID, j.id)
	return done
}

func (a *Ads) deleteMessage(ctx context.Context, chatID int64, messageID int) messageState {
	deadline, _ := ctx.Deadline()
	result := sender.CallContext(ctx, a.deps.Sender, sender.Request{
		Class: sender.Interactive, ChatID: chatID, Method: "deleteMessage", Deadline: deadline,
		Do: func(ctx context.Context, b *bot.Bot) error {
			_, err := b.DeleteMessage(ctx, &bot.DeleteMessageParams{ChatID: chatID, MessageID: messageID})
			return telegram.SafeError(err, b.Token())
		},
	})
	if result.Outcome.Class == telegram.OK || result.Outcome.Reason == telegram.MessageGone {
		a.countAction(deleteMessage, "ok")
		return messageDeleted
	}
	a.countAction(deleteMessage, "failed")
	return messageNotDeleted
}

func (a *Ads) ban(ctx context.Context, chatID int64, chatType models.ChatType, userID int64, valid func() bool) (moderation.Outcome, error) {
	outcome, err := a.deps.Moderation.Ban(ctx, chatID, chatType, userID, valid)
	a.countAction(banSender, cmp.Or(string(outcome), "error"))
	return outcome, err
}

func memberStateOf(outcome moderation.Outcome) memberState {
	if outcome == moderation.Removed || outcome == moderation.Absent {
		return memberBanned
	}
	return memberNotBanned
}

func (a *Ads) countAction(done, outcome string) {
	a.count(fmt.Sprintf(`yabot_ads_actions_total{action=%q,outcome=%q}`, done, outcome))
}

package maintainer

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"

	"github.com/INKCR0W/yabot/internal/platform/miniapp/api"
	"github.com/INKCR0W/yabot/internal/platform/sender"
	"github.com/INKCR0W/yabot/internal/platform/telegram"
)

const channelCheckTimeout = 5 * time.Second

func (m *Maintainer) verifyChannel(w http.ResponseWriter, r *http.Request, target any) (int64, bool) {
	deadline := m.deps.Now().Add(channelCheckTimeout)
	requestChatID, _ := target.(int64)
	var chat *models.ChatFullInfo
	result := sender.Call(m.deps.Sender, sender.Request{
		Class: sender.Interactive, ChatID: requestChatID, Method: "getChat", Deadline: deadline,
		Do: func(ctx context.Context, b *bot.Bot) error {
			var err error
			chat, err = b.GetChat(ctx, &bot.GetChatParams{ChatID: target})
			if err != nil {
				return withoutDescription(err, b.Token())
			}
			if chat == nil || chat.ID == 0 {
				return errors.New("getChat returned no chat ID")
			}
			return nil
		},
	})
	if !m.channelLookupOK(w, r, "getChat", result) {
		return 0, false
	}
	if chat.Type != models.ChatTypeChannel {
		m.channelUnavailable(w, r, "not_channel")
		return 0, false
	}

	var canUseChannel bool
	result = sender.Call(m.deps.Sender, sender.Request{
		Class: sender.Interactive, ChatID: chat.ID, Method: "getChatMember", Deadline: deadline,
		Do: func(ctx context.Context, b *bot.Bot) error {
			member, err := b.GetChatMember(ctx, &bot.GetChatMemberParams{ChatID: chat.ID, UserID: b.ID()})
			if err != nil {
				return withoutDescription(err, b.Token())
			}
			if member == nil {
				return errors.New("getChatMember returned no member")
			}
			admin := member.Administrator
			canUseChannel = member.Type == models.ChatMemberTypeAdministrator && admin != nil &&
				admin.CanPostMessages && admin.CanInviteUsers
			return nil
		},
	})
	if !m.channelLookupOK(w, r, "getChatMember", result) {
		return 0, false
	}
	if !canUseChannel {
		m.channelUnavailable(w, r, "insufficient_permissions")
		return 0, false
	}
	return chat.ID, true
}

// withoutDescription keeps the classification of a Telegram error without the API description,
// because the sender logs errors.
func withoutDescription(err error, token string) error {
	if err == nil {
		return nil
	}
	safe := telegram.SafeError(err, token)
	return &telegram.Error{Outcome: telegram.Classify(safe)}
}

func (m *Maintainer) channelLookupOK(w http.ResponseWriter, r *http.Request, method string, result sender.Result) bool {
	class := result.Outcome.Class
	reason := result.Outcome.Reason
	if result.Dropped == 0 {
		switch {
		case class == telegram.OK:
			return true
		case class == telegram.Permission, class == telegram.Forbidden,
			class == telegram.Done && (reason == telegram.ChatGone || reason == telegram.UserMissing):
			m.channelUnavailable(w, r, "channel_inaccessible")
			return false
		case class == telegram.Fatal && result.Attempts > 0:
			// The sender logs fatal attempts at Error level.
			m.countFailure(api.CodeBusy)
			m.deps.API.Error(w, r, http.StatusServiceUnavailable, api.CodeBusy)
			return false
		}
	}
	level := slog.LevelError
	if result.Dropped != 0 || class == telegram.Retry {
		level = slog.LevelInfo
	}
	m.fail(w, r, http.StatusServiceUnavailable, api.CodeBusy, level, "method", method, "reason", class.String())
	return false
}

func (m *Maintainer) channelUnavailable(w http.ResponseWriter, r *http.Request, reason string) {
	m.fail(w, r, http.StatusUnprocessableEntity, api.CodeChannelUnavailable, slog.LevelInfo, "reason", reason)
}

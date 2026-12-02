package commands

import (
	"context"
	"log/slog"
	"strconv"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"

	"github.com/INKCR0W/yabot/internal/platform/i18n"
	"github.com/INKCR0W/yabot/internal/platform/sender"
	"github.com/INKCR0W/yabot/internal/platform/telegram"
)

type commandResult string

const (
	resultDenied              commandResult = "denied"
	resultUsage               commandResult = "usage"
	resultIdentityUnavailable commandResult = "identity_unavailable"
	resultTargetAdmin         commandResult = "target_admin"
	resultFull                commandResult = "full"
	resultUnavailable         commandResult = "unavailable"
	resultBanRemoved          commandResult = "ban_removed"
	resultBanAbsent           commandResult = "ban_absent"
	resultBanNotRemoved       commandResult = "ban_not_removed"
	resultBanNoPermission     commandResult = "ban_no_permission"
	resultUnbanRemoved        commandResult = "unban_removed"
	resultNotListed           commandResult = "not_listed"
)

func (r commandResult) outcome() string {
	switch r {
	case resultUsage, resultIdentityUnavailable:
		return "usage"
	case resultBanRemoved, resultBanAbsent, resultUnbanRemoved:
		return "ok"
	case resultBanNotRemoved, resultBanNoPermission:
		return "not_removed"
	default:
		return string(r)
	}
}

func (c *Commands) process(ctx context.Context, m messageCommand, epoch uint64) string {
	if m.name == startCommand {
		if c.welcome(ctx, m) {
			return "ok"
		}
		return "unavailable"
	}
	basis, ok := c.authorize(ctx, m.chatID, m.userID, epoch)
	if !ok {
		return "denied"
	}

	targetID, result := m.target()
	if result == "" {
		if m.name == banCommand {
			result = c.execBan(ctx, basis, m.chatType, targetID)
		} else {
			result = c.execUnban(ctx, basis, targetID)
		}
	}
	outcome := result.outcome()
	switch result {
	case resultDenied:
		return outcome
	case resultUsage, resultIdentityUnavailable, resultTargetAdmin, resultFull, resultNotListed:
		c.log(ctx, slog.LevelInfo, "command could not be applied", m.chatID, m.name, outcome)
	}
	lang := i18n.Resolve(c.deps.Language(m.chatID), m.userLanguage)
	text := c.renderResult(lang, m.name, result, targetID)
	c.reply(ctx, m, text, nil)
	return outcome
}

func (c *Commands) renderResult(lang string, name commandName, result commandResult, targetID int64) string {
	key := feature + ".result." + string(result)
	switch result {
	case resultUsage:
		key += "_" + string(name)
		return c.deps.Catalog.HTML(lang, key, i18n.Args{"username": c.deps.BotUsername})
	case resultIdentityUnavailable, resultFull, resultUnavailable:
		return c.deps.Catalog.HTML(lang, key, nil)
	default:
		return c.deps.Catalog.HTML(lang, key, i18n.Args{"id": strconv.FormatInt(targetID, 10)})
	}
}

func (c *Commands) welcome(ctx context.Context, m messageCommand) bool {
	lang := i18n.Resolve(m.userLanguage)
	text := c.deps.Catalog.HTML(lang, "commands.start.welcome", nil)
	button := models.InlineKeyboardButton{
		Text: c.deps.Catalog.T(lang, "commands.start.settings", nil), WebApp: &models.WebAppInfo{URL: c.webApp},
	}
	return c.reply(ctx, m, text, models.InlineKeyboardMarkup{InlineKeyboard: [][]models.InlineKeyboardButton{{button}}})
}

func (c *Commands) outboundDeadline(ctx context.Context) (time.Time, bool) {
	if ctx.Err() != nil {
		return time.Time{}, false
	}
	now := c.deps.Now()
	deadline := now.Add(requestTimeout)
	if end, ok := ctx.Deadline(); ok && end.Before(deadline) {
		deadline = end
	}
	return deadline, now.Before(deadline)
}

func (c *Commands) reply(ctx context.Context, m messageCommand, text string, markup models.ReplyMarkup) bool {
	deadline, ok := c.outboundDeadline(ctx)
	if !ok {
		return false
	}
	params := bot.SendMessageParams{
		ChatID: m.chatID, Text: text, MessageThreadID: m.threadID,
		ParseMode: models.ParseModeHTML, DisableNotification: true, ReplyMarkup: markup,
		ReplyParameters: &models.ReplyParameters{MessageID: m.messageID, AllowSendingWithoutReply: true},
	}
	result := sender.Call(c.deps.Sender, sender.Request{
		Class: sender.Interactive, ChatID: m.chatID, Method: "sendMessage", Deadline: deadline, NoRetry: true,
		Do: func(ctx context.Context, b *bot.Bot) error {
			_, err := b.SendMessage(ctx, &params)
			return telegram.SafeError(err, b.Token())
		},
	})
	return result.Outcome.Class == telegram.OK
}

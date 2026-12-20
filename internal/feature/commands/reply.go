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
	resultBanUnconfirmed      commandResult = "ban_unconfirmed"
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
	case resultBanNotRemoved, resultBanUnconfirmed, resultBanNoPermission:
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
	if m.anonymous {
		return c.confirmAnonymous(ctx, m, epoch)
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
	if result == resultDenied {
		return result.outcome()
	}
	lang := i18n.Resolve(c.deps.UserLanguage(m.userID), m.userLanguage)
	return c.replyResult(ctx, m, lang, result, targetID)
}

func (c *Commands) confirmAnonymous(ctx context.Context, m messageCommand, epoch uint64) string {
	snapshot, ok := c.deps.Chats.State(m.chatID)
	if !ok || !usableChat(snapshot, epoch) {
		return "denied"
	}
	targetID, result := m.target()
	if result == "" && !c.validTarget(targetID) {
		result = resultUsage
	}
	// Anonymous admins have no user to ask, so the confirmation follows the owner.
	lang := i18n.Resolve(c.deps.UserLanguage(snapshot.OwnerID))
	if result != "" {
		return c.replyResult(ctx, m, lang, result, targetID)
	}
	text := c.deps.Catalog.HTML(lang, feature+".confirm."+string(m.name), targetArgs(targetID))
	markup := inlineKeyboard(
		c.callbackButton(lang, "confirm", targetButtonData(m.name, targetID)),
		c.callbackButton(lang, "cancel", string(closeCommand)),
	)
	if c.reply(ctx, m, text, markup) {
		return "confirming"
	}
	return "unavailable"
}

func (c *Commands) replyResult(ctx context.Context, m messageCommand, lang string, result commandResult, targetID int64) string {
	outcome := c.resultOutcome(ctx, m.chatID, m.name, result)
	c.reply(ctx, m, c.renderResult(lang, m.name, result, targetID), c.resultMarkup(lang, result, targetID, false))
	return outcome
}

func (c *Commands) resultOutcome(ctx context.Context, chatID int64, name commandName, result commandResult) string {
	outcome := result.outcome()
	switch result {
	case resultUsage, resultIdentityUnavailable, resultTargetAdmin, resultFull, resultNotListed:
		c.log(ctx, slog.LevelInfo, "command could not be applied", chatID, name, outcome)
	}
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
		return c.deps.Catalog.HTML(lang, key, targetArgs(targetID))
	}
}

func targetArgs(targetID int64) i18n.Args {
	return i18n.Args{"id": strconv.FormatInt(targetID, 10)}
}

func (c *Commands) resultMarkup(lang string, result commandResult, targetID int64, fromButton bool) models.ReplyMarkup {
	switch result {
	case resultIdentityUnavailable:
		return nil
	case resultUsage:
		if !fromButton {
			return nil
		}
	}
	closeButton := c.callbackButton(lang, "ok", string(closeCommand))
	switch result {
	case resultBanRemoved, resultBanAbsent, resultBanNotRemoved, resultBanUnconfirmed, resultBanNoPermission:
		return inlineKeyboard(c.callbackButton(lang, "remove", targetButtonData(unbanCommand, targetID)), closeButton)
	default:
		return inlineKeyboard(closeButton)
	}
}

func (c *Commands) callbackButton(lang, label, data string) models.InlineKeyboardButton {
	return models.InlineKeyboardButton{Text: c.deps.Catalog.T(lang, feature+".button."+label, nil), CallbackData: data}
}

func inlineKeyboard(buttons ...models.InlineKeyboardButton) models.InlineKeyboardMarkup {
	return models.InlineKeyboardMarkup{InlineKeyboard: [][]models.InlineKeyboardButton{buttons}}
}

func targetButtonData(action commandName, targetID int64) string {
	return string(action) + ":" + strconv.FormatInt(targetID, 10)
}

func (c *Commands) welcome(ctx context.Context, m messageCommand) bool {
	lang := i18n.Resolve(c.deps.UserLanguage(m.userID), m.userLanguage)
	text := c.deps.Catalog.HTML(lang, "commands.start.welcome", nil)
	button := models.InlineKeyboardButton{
		Text: c.deps.Catalog.T(lang, "commands.start.settings", nil), WebApp: &models.WebAppInfo{URL: c.webApp},
	}
	return c.reply(ctx, m, text, inlineKeyboard(button))
}

func (c *Commands) outboundDeadline(ctx context.Context, timeout time.Duration) (time.Time, bool) {
	if ctx.Err() != nil {
		return time.Time{}, false
	}
	now := c.deps.Now()
	deadline := now.Add(timeout)
	if end, ok := ctx.Deadline(); ok && end.Before(deadline) {
		deadline = end
	}
	return deadline, now.Before(deadline)
}

func (c *Commands) reply(ctx context.Context, m messageCommand, text string, markup models.ReplyMarkup) bool {
	params := bot.SendMessageParams{
		ChatID: m.chatID, Text: text, MessageThreadID: m.threadID,
		ParseMode: models.ParseModeHTML, DisableNotification: true, ReplyMarkup: markup,
		ReplyParameters: &models.ReplyParameters{MessageID: m.messageID, AllowSendingWithoutReply: true},
	}
	result := c.interactive(ctx, m.chatID, "sendMessage", func(ctx context.Context, b *bot.Bot) error {
		_, err := b.SendMessage(ctx, &params)
		return err
	})
	return result.Outcome.Class == telegram.OK
}

func (c *Commands) interactive(ctx context.Context, chatID int64, method string, call func(context.Context, *bot.Bot) error) sender.Result {
	timeout := outboundTimeout
	if method == "answerCallbackQuery" {
		timeout = answerTimeout
	}
	deadline, ok := c.outboundDeadline(ctx, timeout)
	if !ok {
		return sender.Result{Outcome: telegram.Outcome{Class: telegram.Retry}}
	}
	result := sender.Call(c.deps.Sender, sender.Request{
		Class: sender.Interactive, ChatID: chatID, Method: method, Deadline: deadline, NoRetry: true,
		Do: func(ctx context.Context, b *bot.Bot) error {
			return telegram.SafeError(call(ctx, b), b.Token())
		},
	})
	if result.Dropped == 0 && result.Outcome.Class == telegram.Migrated {
		c.deps.Chats.ReportMigrated(chatID, result.Outcome.MigrateTo)
	}
	return result
}

package commands

import (
	"context"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"

	"github.com/INKCR0W/yabot/internal/platform/i18n"
)

func (b buttonCommand) name() commandName {
	return b.action + "_button"
}

func (c *Commands) processButton(ctx context.Context, b buttonCommand, epoch uint64) string {
	basis, allowed := c.authorize(ctx, b.chatID, b.userID, epoch)
	if !allowed {
		lang := i18n.Resolve(c.deps.UserLanguage(b.userID), b.userLanguage)
		c.answerButton(ctx, b, c.deps.Catalog.T(lang, feature+".button.denied", nil))
		return "denied"
	}
	c.answerButton(ctx, b, "")
	if b.action == closeCommand {
		c.deleteButtonMessage(ctx, b)
		return "ok"
	}

	var result commandResult
	if b.action == banCommand {
		result = c.execBan(ctx, basis, b.chatType, b.targetID)
	} else {
		result = c.execUnban(ctx, basis, b.targetID)
	}
	outcome := c.resultOutcome(ctx, b.chatID, b.name(), result)
	if result != resultDenied {
		lang := i18n.Resolve(c.deps.UserLanguage(b.userID), b.userLanguage)
		text, markup := c.renderResult(lang, b.action, result, b.targetID), c.resultMarkup(lang, result, b.targetID, true)
		if b.isInaccessible {
			c.reply(ctx, messageCommand{chatID: b.chatID, messageID: b.messageID}, text, markup)
		} else {
			c.editButtonMessage(ctx, b, text, markup)
		}
	}
	return outcome
}

func (c *Commands) answerButton(ctx context.Context, button buttonCommand, text string) {
	params := bot.AnswerCallbackQueryParams{CallbackQueryID: button.callbackID, Text: text, ShowAlert: text != ""}
	c.interactive(ctx, button.chatID, "answerCallbackQuery", func(ctx context.Context, b *bot.Bot) error {
		_, err := b.AnswerCallbackQuery(ctx, &params)
		return err
	})
}

func (c *Commands) editButtonMessage(ctx context.Context, button buttonCommand, text string, markup models.ReplyMarkup) {
	params := bot.EditMessageTextParams{
		ChatID: button.chatID, MessageID: button.messageID,
		Text: text, ParseMode: models.ParseModeHTML, ReplyMarkup: markup,
	}
	c.interactive(ctx, button.chatID, "editMessageText", func(ctx context.Context, b *bot.Bot) error {
		_, err := b.EditMessageText(ctx, &params)
		return err
	})
}

func (c *Commands) deleteButtonMessage(ctx context.Context, button buttonCommand) {
	params := bot.DeleteMessageParams{ChatID: button.chatID, MessageID: button.messageID}
	c.interactive(ctx, button.chatID, "deleteMessage", func(ctx context.Context, b *bot.Bot) error {
		_, err := b.DeleteMessage(ctx, &params)
		return err
	})
}

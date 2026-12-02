package commands

import (
	"context"
	"errors"
	"fmt"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"

	"github.com/INKCR0W/yabot/internal/platform/i18n"
	"github.com/INKCR0W/yabot/internal/platform/telegram"
)

// SyncMenu sets or deletes the four command menus during startup.
// When enabled, the catalog must already contain the commands translations.
func SyncMenu(ctx context.Context, b *bot.Bot, catalog interface {
	T(string, string, i18n.Args) string
}, enabled bool) error {
	menus := []struct {
		scope models.BotCommandScope
		names []commandName
	}{
		{scope: &models.BotCommandScopeAllPrivateChats{}, names: []commandName{startCommand}},
		{scope: &models.BotCommandScopeAllChatAdministrators{}, names: []commandName{banCommand, unbanCommand}},
	}
	languages := []struct{ code, lang string }{{lang: i18n.En}, {code: "zh", lang: i18n.ZhHans}}
	var failures []error
	for _, menu := range menus {
		for _, language := range languages {
			var ok bool
			var err error
			if enabled {
				items := make([]models.BotCommand, 0, len(menu.names))
				for _, name := range menu.names {
					items = append(items, models.BotCommand{
						Command: string(name), Description: catalog.T(language.lang, "commands.menu."+string(name), nil),
					})
				}
				ok, err = b.SetMyCommands(ctx, &bot.SetMyCommandsParams{
					Scope: menu.scope, LanguageCode: language.code, Commands: items,
				})
			} else {
				ok, err = b.DeleteMyCommands(ctx, &bot.DeleteMyCommandsParams{Scope: menu.scope, LanguageCode: language.code})
			}
			if err != nil {
				failures = append(failures, fmt.Errorf("sync command menu for %T (%s): %w",
					menu.scope, language.lang, telegram.SafeError(err, b.Token())))
			} else if !ok {
				failures = append(failures, fmt.Errorf("telegram did not confirm command menu for %T (%s)", menu.scope, language.lang))
			}
		}
	}
	return errors.Join(failures...)
}

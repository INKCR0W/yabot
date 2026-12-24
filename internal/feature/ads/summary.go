package ads

import (
	"context"

	"github.com/INKCR0W/yabot/internal/tenant/chats"
	"github.com/INKCR0W/yabot/internal/tenant/contract"
)

var _ contract.Summarizer = (*Ads)(nil)

func (a *Ads) Summary(_ context.Context, chatID int64, lang string) (contract.Summary, bool) {
	if a.settings == nil {
		return contract.Summary{}, false
	}
	line := feature + ".summary.disabled"
	if cfg := a.settings.Get(chatID); cfg.Enabled {
		line = feature + ".summary." + cfg.OnAd
		if chat, _ := a.deps.Chats.State(chatID); cfg.deletes() && chat.BotRights&chats.DeleteMessages == 0 {
			line = feature + ".summary.missing_right"
		}
	}
	translate := a.deps.Catalog.T
	return contract.Summary{
		Feature: feature, Title: translate(lang, feature+".settings.title", nil), Lines: []string{translate(lang, line, nil)},
	}, true
}

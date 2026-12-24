package ads

import (
	"context"

	"github.com/INKCR0W/yabot/internal/tenant/contract"
)

var _ contract.Summarizer = (*Ads)(nil)

func (a *Ads) Summary(_ context.Context, chatID int64, lang string) (contract.Summary, bool) {
	if a.settings == nil {
		return contract.Summary{}, false
	}
	line := feature + ".summary.disabled"
	if a.settings.Get(chatID).Enabled {
		line = feature + ".summary.record"
	}
	translate := a.deps.Catalog.T
	return contract.Summary{
		Feature: feature, Title: translate(lang, feature+".settings.title", nil), Lines: []string{translate(lang, line, nil)},
	}, true
}

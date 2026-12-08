package commands

import (
	"context"

	"github.com/INKCR0W/yabot/internal/tenant/contract"
)

var _ contract.Summarizer = (*Commands)(nil)

func (c *Commands) Summary(_ context.Context, chatID int64, lang string) (contract.Summary, bool) {
	cfg := c.settings.Get(chatID)
	line := feature + ".summary.disabled"
	if cfg.Enabled {
		line = feature + ".settings." + cfg.Access
	}
	translate := c.deps.Catalog.T
	return contract.Summary{
		Feature: feature,
		Title:   translate(lang, feature+".settings.title", nil),
		Lines:   []string{translate(lang, line, nil)},
	}, true
}

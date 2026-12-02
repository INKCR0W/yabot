package guard

import (
	"context"
	"strconv"

	"github.com/INKCR0W/yabot/internal/platform/i18n"
	"github.com/INKCR0W/yabot/internal/tenant/contract"
)

var _ contract.Summarizer = (*Guard)(nil)

func (g *Guard) Summary(_ context.Context, chatID int64, lang string) (contract.Summary, bool) {
	chat, ok := g.deps.Chats.State(chatID)
	if !ok {
		return contract.Summary{}, false
	}
	cfg := g.chatSettings(chatID, chat.State)
	translate := g.deps.Catalog.T
	status := "guard.summary.disabled"
	if cfg.Enabled {
		status = "guard.summary.enabled"
	}
	summary := contract.Summary{
		Feature: "guard",
		Title:   translate(lang, "guard.settings.title", nil),
		Lines: []string{
			translate(lang, status, nil),
			translate(lang, "guard.summary.verifying", i18n.Args{"count": strconv.Itoa(g.quota.chatCount(chatID))}),
		},
	}
	if g.raid.isActive(chatID, cfg.RaidRate) {
		summary.Lines = append(summary.Lines, translate(lang, "guard.summary.raid", nil))
	}
	return summary, true
}

func (q *sessionQuota) chatCount(chatID int64) int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.chats[chatID]
}

package guard

import (
	"context"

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
		Lines:   []string{translate(lang, status, nil)},
	}
	if g.raid.isActive(chatID, cfg.RaidRate) {
		summary.Lines = append(summary.Lines, translate(lang, "guard.summary.raid", nil))
	}
	return summary, true
}

func (g *Guard) Verifying(chatID int64) int {
	return g.quota.chatCount(chatID)
}

func (q *sessionQuota) chatCount(chatID int64) int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.chats[chatID]
}

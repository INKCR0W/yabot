package guard

import (
	"strconv"
	"time"

	"github.com/go-telegram/bot/models"

	"github.com/INKCR0W/yabot/internal/platform/i18n"
	"github.com/INKCR0W/yabot/internal/tenant/chats"
	"github.com/INKCR0W/yabot/internal/tenant/notify"
)

const (
	noticeUnassigned  = "guard_unassigned"
	noticeBypassed    = "guard_bypassed"
	noticeMissed      = "guard_missed"
	noticeRaidStarted = "raid_started"
	noticeRaidSummary = "raid_summary"
)

func (g *Guard) sendNotice(chatID int64, kind string, args i18n.Args) {
	chat, ok := g.deps.Chats.State(chatID)
	if !ok || chat.State != chats.Active {
		return
	}
	isChannel := chat.Type == models.ChatTypeChannel
	// Telegram lets only groups assign a bot to join requests, so a channel owner has nothing to fix.
	if isChannel && kind == noticeUnassigned {
		return
	}
	cfg := g.settings.Get(chatID)
	if !cfg.Enabled {
		return
	}
	key := "guard.notices." + kind
	var cooldown time.Duration
	switch kind {
	case noticeUnassigned, noticeBypassed:
		cooldown = 24 * time.Hour
	case noticeMissed:
		cooldown = time.Hour
	case noticeRaidStarted:
		key += "_" + cfg.RaidPolicy
	}
	if args == nil {
		args = i18n.Args{}
	}
	args["title"] = chat.Title
	lang := i18n.Resolve(g.deps.UserLanguage(chat.OwnerID))
	g.deps.Notifier.Send(notify.Notice{
		ChatID: chatID, OwnerID: chat.OwnerID, Channel: isChannel,
		Kind: kind, Cooldown: cooldown, Text: g.deps.Catalog.HTML(lang, key, args),
	})
}

func (g *Guard) sendRaidSummary(record *raidRecord) {
	if record == nil {
		return
	}
	duration := record.lastExceededAt.Sub(record.startedAt) + raidQuietPeriod
	g.sendNotice(record.chatID, noticeRaidSummary, i18n.Args{
		"minutes":      strconv.Itoa(int(duration.Round(time.Minute) / time.Minute)),
		"applications": strconv.Itoa(record.applications),
		"approved":     strconv.Itoa(record.approved),
		"declined":     strconv.Itoa(record.declined),
		"queued":       strconv.Itoa(record.queued),
	})
}

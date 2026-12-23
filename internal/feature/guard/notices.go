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

// guardedChat returns the chat if its owner is told about applications: an active group with verification on.
// Channel owners get no notices; a channel is kept only for the status channel name and idle cleanup.
func (g *Guard) guardedChat(chatID int64) (chats.ChatSnapshot, bool) {
	chat, ok := g.deps.Chats.State(chatID)
	ok = ok && chat.State == chats.Active && chat.Type != models.ChatTypeChannel && g.settings.Get(chatID).Enabled
	return chat, ok
}

func (g *Guard) sendNotice(chatID int64, kind string, args i18n.Args) {
	chat, ok := g.guardedChat(chatID)
	if !ok {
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
		key += "_" + g.settings.Get(chatID).RaidPolicy
	}
	if args == nil {
		args = i18n.Args{}
	}
	args["title"] = chat.Title
	lang := i18n.Resolve(g.deps.UserLanguage(chat.OwnerID))
	var buttons [][]models.InlineKeyboardButton
	if kind == noticeMissed || kind == noticeBypassed {
		buttons = [][]models.InlineKeyboardButton{{{
			Text: g.deps.Catalog.T(lang, "guard.notices.view_missed", nil),
			URL:  "https://t.me/" + g.deps.BotUsername + "?startapp=m" + strconv.FormatInt(chatID, 10),
		}}}
	}
	g.deps.Notifier.Send(notify.Notice{
		ChatID: chatID, OwnerID: chat.OwnerID,
		Kind: kind, Cooldown: cooldown, Text: g.deps.Catalog.HTML(lang, key, args), Buttons: buttons,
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

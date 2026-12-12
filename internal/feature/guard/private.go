package guard

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"

	"github.com/INKCR0W/yabot/internal/platform/i18n"
)

const privateQueryPrefix = "pm_"

func newPrivateQueryID() string {
	var b [16]byte
	rand.Read(b[:])
	return privateQueryPrefix + hex.EncodeToString(b[:])
}

// ticket names a private session in the verification link. Only the applicant can open it:
// the signature covers the user ID, which the API takes from initData.
func (g *Guard) ticket(chat, user int64, queryID string) string {
	session := strconv.FormatInt(chat, 10) + "|" + queryID
	return base64.RawURLEncoding.EncodeToString([]byte(session)) + "." + g.ticketMAC(chat, user, queryID)
}

func (g *Guard) ticketMAC(chat, user int64, queryID string) string {
	// The prefix keeps these signatures apart from Turnstile's, which start with the chat ID.
	mac := hmac.New(sha256.New, g.deps.HMACKey)
	fmt.Fprintf(mac, "pm|%d|%d|%s", chat, user, queryID)
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))[:22]
}

// openTicket returns the chat and query of a ticket issued to user.
func (g *Guard) openTicket(ticket string, user int64) (int64, string, bool) {
	encoded, signature, found := strings.Cut(ticket, ".")
	if !found {
		return 0, "", false
	}
	session, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		return 0, "", false
	}
	chatText, queryID, found := strings.Cut(string(session), "|")
	chat, err := strconv.ParseInt(chatText, 10, 64)
	if !found || err != nil || chat == 0 || !strings.HasPrefix(queryID, privateQueryPrefix) ||
		!hmac.Equal([]byte(signature), []byte(g.ticketMAC(chat, user, queryID))) {
		return 0, "", false
	}
	return chat, queryID, true
}

// privateMessage builds the verification message in the applicant's language.
func (g *Guard) privateMessage(s sendEffect, lang string) *bot.SendMessageParams {
	lang = i18n.Resolve(g.deps.UserLanguage(s.User), lang)
	chat, _ := g.deps.Chats.State(s.Chat)
	timeout := g.chatSettings(s.Chat, g.chatState(s.Chat)).Timeout.Duration()
	link := g.webApp + "?t=" + g.ticket(s.Chat, s.User, s.QueryID)
	return &bot.SendMessageParams{
		ChatID: s.UserChatID, ParseMode: models.ParseModeHTML,
		LinkPreviewOptions: &models.LinkPreviewOptions{IsDisabled: new(true)},
		Text:               g.deps.Catalog.HTML(lang, "guard.private.message", i18n.Args{"title": chat.Title, "minutes": strconv.Itoa(ceilMinutes(timeout))}),
		ReplyMarkup: models.InlineKeyboardMarkup{InlineKeyboard: [][]models.InlineKeyboardButton{{
			{Text: g.deps.Catalog.T(lang, "guard.private.button", nil), WebApp: &models.WebAppInfo{URL: link}},
		}}},
	}
}

func (g *Guard) cooldownMessage(s sendEffect, lang string) *bot.SendMessageParams {
	chat, _ := g.deps.Chats.State(s.Chat)
	return &bot.SendMessageParams{
		ChatID: s.UserChatID, ParseMode: models.ParseModeHTML,
		LinkPreviewOptions: &models.LinkPreviewOptions{IsDisabled: new(true)},
		Text: g.deps.Catalog.HTML(i18n.Resolve(g.deps.UserLanguage(s.User), lang), "guard.private.cooldown",
			i18n.Args{"title": chat.Title, "minutes": strconv.Itoa(int(s.RetryMinutes))}),
	}
}

func ceilMinutes(d time.Duration) int {
	return int((d + time.Minute - 1) / time.Minute)
}

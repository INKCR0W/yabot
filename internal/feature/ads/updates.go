package ads

import (
	"strings"
	"time"

	"github.com/go-telegram/bot/models"

	"github.com/INKCR0W/yabot/internal/tenant/peerlist"
)

func joinedOrLeft(change *models.ChatMemberUpdated) bool {
	return isGroup(change.Chat.Type) && memberOf(change) != nil && isPresent(&change.OldChatMember) != isPresent(&change.NewChatMember)
}

func isGroup(t models.ChatType) bool {
	return t == models.ChatTypeGroup || t == models.ChatTypeSupergroup
}

func isPresent(m *models.ChatMember) bool {
	switch m.Type {
	case models.ChatMemberTypeOwner, models.ChatMemberTypeAdministrator, models.ChatMemberTypeMember:
		return true
	case models.ChatMemberTypeRestricted:
		return m.Restricted.IsMember
	default:
		return false
	}
}

// message holds what a check needs, so that the update is not kept while it waits.
type message struct {
	chatID, userID int64
	id             int
	sentAt         time.Time
	name, username string
	text           string
}

func messageOf(m *models.Message) message {
	return message{
		chatID: m.Chat.ID, userID: m.From.ID, id: m.ID, sentAt: time.Unix(int64(m.Date), 0),
		name: strings.TrimSpace(m.From.FirstName + " " + m.From.LastName), username: m.From.Username, text: textOf(m),
	}
}

func textOf(m *models.Message) string {
	if m.Text != "" {
		return m.Text
	}
	return m.Caption
}

// isCheckable leaves out messages sent as a channel or as the group itself, which have no person to check.
func isCheckable(m *models.Message) bool {
	return m != nil && isGroup(m.Chat.Type) && m.From != nil && !m.From.IsBot && m.SenderChat == nil && textOf(m) != ""
}

func memberOf(change *models.ChatMemberUpdated) *models.User {
	return peerlist.MemberUser(&change.NewChatMember)
}

package commands

import (
	"strconv"
	"strings"
	"unicode/utf16"

	"github.com/go-telegram/bot/models"
)

type commandName string

const (
	startCommand commandName = "start"
	banCommand   commandName = "ban"
	unbanCommand commandName = "unban"
)

type messageCommand struct {
	chatID                   int64
	chatType                 models.ChatType
	userID                   int64
	userLanguage             string
	name                     commandName
	args                     string
	replyID                  int64
	replyIdentityUnavailable bool
	messageID                int
	threadID                 int
}

func parse(m *models.Message, botUsername string) (messageCommand, bool) {
	if m == nil || m.SenderChat != nil || m.From == nil || len(m.Entities) == 0 {
		return messageCommand{}, false
	}
	entity := m.Entities[0]
	if entity.Type != models.MessageEntityTypeBotCommand || entity.Offset != 0 {
		return messageCommand{}, false
	}
	end, ok := utf16PrefixEnd(m.Text, entity.Length)
	if !ok {
		return messageCommand{}, false
	}
	token, ok := strings.CutPrefix(m.Text[:end], "/")
	if !ok {
		return messageCommand{}, false
	}
	name, username, addressed := strings.Cut(token, "@")
	if addressed && (username == "" || !strings.EqualFold(username, botUsername)) {
		return messageCommand{}, false
	}
	cmd := commandName(strings.ToLower(name))
	switch m.Chat.Type {
	case models.ChatTypePrivate:
		if cmd != startCommand {
			return messageCommand{}, false
		}
	case models.ChatTypeGroup, models.ChatTypeSupergroup:
		if cmd != banCommand && cmd != unbanCommand {
			return messageCommand{}, false
		}
	default:
		return messageCommand{}, false
	}

	parsed := messageCommand{
		chatID: m.Chat.ID, chatType: m.Chat.Type,
		userID: m.From.ID, userLanguage: m.From.LanguageCode,
		name: cmd, args: strings.TrimSpace(m.Text[end:]),
		messageID: m.ID,
	}
	// Outside forum topics the thread ID names a reply thread, which sendMessage does not accept.
	if m.IsTopicMessage {
		parsed.threadID = m.MessageThreadID
	}
	if reply := m.ReplyToMessage; reply != nil && reply.ForumTopicCreated == nil {
		switch {
		case reply.SenderChat != nil:
			parsed.replyIdentityUnavailable = true
		case reply.From != nil:
			parsed.replyID = reply.From.ID
		}
	}
	return parsed, true
}

func utf16PrefixEnd(text string, units int) (int, bool) {
	if units <= 0 || units > len(text) {
		return 0, false
	}
	for offset, r := range text {
		if units <= 0 {
			return offset, units == 0
		}
		units -= utf16.RuneLen(r)
	}
	return len(text), units == 0
}

func (m messageCommand) target() (int64, commandResult) {
	if m.args != "" {
		id, err := strconv.ParseUint(m.args, 10, 63)
		if err != nil || id == 0 {
			return 0, resultUsage
		}
		return int64(id), ""
	}
	switch {
	case m.replyIdentityUnavailable:
		return 0, resultIdentityUnavailable
	case m.replyID == 0:
		return 0, resultUsage
	default:
		return m.replyID, ""
	}
}

package commands

import (
	"math"
	"testing"

	"github.com/go-telegram/bot/models"
)

func TestParseMessageCommand(t *testing.T) {
	const username = "OurBot"
	for _, tc := range []struct {
		name      string
		chatType  models.ChatType
		text      string
		length    int
		username  string
		edit      func(*models.Message)
		want      commandName
		args      string
		anonymous bool
	}{
		{name: "group ban without username", chatType: models.ChatTypeGroup, text: "/ban 12", length: 4, want: banCommand, args: "12"},
		{name: "supergroup unban with username", chatType: models.ChatTypeSupergroup, text: "/UNbAN@oURbOT  12 ", length: 13, want: unbanCommand, args: "12"},
		{name: "private start with payload", chatType: models.ChatTypePrivate, text: "/START@ourbot s_payload", length: 13, want: startCommand, args: "s_payload"},
		{name: "private start without payload", chatType: models.ChatTypePrivate, text: "/start", length: 6, want: startCommand},
		{name: "another bot", chatType: models.ChatTypeGroup, text: "/ban@OtherBot 12", length: 13},
		{name: "empty username suffix", chatType: models.ChatTypeGroup, text: "/ban@ 12", length: 5},
		{name: "unknown command", chatType: models.ChatTypeGroup, text: "/block 12", length: 6},
		{name: "private ban", chatType: models.ChatTypePrivate, text: "/ban 12", length: 4},
		{name: "private unban", chatType: models.ChatTypePrivate, text: "/unban 12", length: 6},
		{name: "group start", chatType: models.ChatTypeGroup, text: "/start", length: 6},
		{name: "supergroup start", chatType: models.ChatTypeSupergroup, text: "/start", length: 6},
		{name: "channel command", chatType: models.ChatTypeChannel, text: "/ban 12", length: 4},
		{name: "text without entity", chatType: models.ChatTypeGroup, text: "/ban 12", length: 4,
			edit: func(m *models.Message) { m.Entities = nil }},
		{name: "command entity outside start", chatType: models.ChatTypeGroup, text: "🙂 /ban 12", length: 4,
			edit: func(m *models.Message) { m.Entities[0].Offset = 3 }},
		{name: "first entity is not a command", chatType: models.ChatTypeGroup, text: "/ban 12", length: 4,
			edit: func(m *models.Message) {
				m.Entities = append([]models.MessageEntity{{Type: models.MessageEntityTypeBold, Length: 4}}, m.Entities...)
			}},
		{name: "command entity without slash", chatType: models.ChatTypeGroup, text: "ban 12", length: 3},
		{name: "zero length", chatType: models.ChatTypeGroup, text: "/ban 12"},
		{name: "negative length", chatType: models.ChatTypeGroup, text: "/ban 12", length: -1},
		{name: "entity past end", chatType: models.ChatTypeGroup, text: "/ban", length: 5},
		{name: "UTF-16 command length", chatType: models.ChatTypeGroup, username: "測🙂Bot", text: "/ban@測🙂Bot 12", length: 11, want: banCommand, args: "12"},
		{name: "entity ending inside surrogate pair", chatType: models.ChatTypeGroup, username: "測🙂Bot", text: "/ban@測🙂Bot 12", length: 7},
		{name: "sender absent", chatType: models.ChatTypeGroup, text: "/ban 12", length: 4,
			edit: func(m *models.Message) { m.From = nil }},
		{name: "anonymous administrator", chatType: models.ChatTypeSupergroup, text: "/ban 12", length: 4, want: banCommand, args: "12", anonymous: true,
			edit: func(m *models.Message) { m.SenderChat = &m.Chat }},
		{name: "anonymous administrator without From", chatType: models.ChatTypeGroup, text: "/unban 12", length: 6, want: unbanCommand, args: "12", anonymous: true,
			edit: func(m *models.Message) { m.SenderChat, m.From = &m.Chat, nil }},
		{name: "private sender chat", chatType: models.ChatTypePrivate, text: "/start", length: 6,
			edit: func(m *models.Message) { m.SenderChat = &m.Chat }},
		{name: "channel identity", chatType: models.ChatTypeSupergroup, text: "/ban 12", length: 4,
			edit: func(m *models.Message) { m.SenderChat = &models.Chat{ID: -200, Type: models.ChatTypeChannel} }},
		{name: "reply thread outside a forum", chatType: models.ChatTypeSupergroup, text: "/ban", length: 4, want: banCommand,
			edit: func(m *models.Message) { m.IsTopicMessage = false }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			message := commandInput(tc.chatType, tc.text, tc.length)
			if tc.edit != nil {
				tc.edit(message)
			}
			botUsername := username
			if tc.username != "" {
				botUsername = tc.username
			}
			got, ok := parse(message, botUsername)
			if wantMatch := tc.want != ""; ok != wantMatch {
				t.Fatalf("parse matched = %t, want %t", ok, wantMatch)
			}
			if !ok {
				return
			}
			want := messageCommand{
				chatID: -100, chatType: tc.chatType, userID: 23, userLanguage: "zh-CN",
				name: tc.want, args: tc.args, messageID: 9, anonymous: tc.anonymous,
			}
			if tc.anonymous {
				want.userID, want.userLanguage = 0, ""
			}
			if message.IsTopicMessage {
				want.threadID = message.MessageThreadID
			}
			if tc.chatType == models.ChatTypePrivate {
				want.chatID = 23
			}
			if got != want {
				t.Fatalf("parse = %+v, want %+v", got, want)
			}
		})
	}
}

func TestParseButton(t *testing.T) {
	for _, tc := range []struct {
		name, data string
		change     func(*models.CallbackQuery)
		action     commandName
		targetID   int64

		isInaccessible bool
	}{
		{name: "ban", data: "ban:1", action: banCommand, targetID: 1},
		{name: "unban", data: "unban:4503599627370495", action: unbanCommand, targetID: 4503599627370495},
		{name: "target validation follows authorization", data: "ban:4503599627370496", action: banCommand, targetID: 4503599627370496},
		{name: "overflow reaches target validation", data: "ban:9223372036854775808", action: banCommand, targetID: math.MaxInt64},
		{name: "ordinary group", data: "close", action: closeCommand,
			change: func(q *models.CallbackQuery) { q.Message.Message.Chat.Type = models.ChatTypeGroup }},
		{name: "blank"},
		{name: "unknown action", data: "kick:1"},
		{name: "uppercase action", data: "BAN:1"},
		{name: "missing separator", data: "ban1"},
		{name: "missing target", data: "ban:"},
		{name: "extra separator", data: "unban:1:2"},
		{name: "close with target", data: "close:1"},
		{name: "close with spaces", data: " close "},
		{name: "zero", data: "ban:0"},
		{name: "leading zero", data: "ban:01"},
		{name: "positive sign", data: "ban:+1"},
		{name: "negative sign", data: "unban:-1"},
		{name: "leading space", data: "ban: 1"},
		{name: "trailing newline", data: "ban:1\n"},
		{name: "decimal point", data: "ban:1.2"},
		{name: "non-ASCII digit", data: "ban:１"},
		{name: "overflow with invalid digit", data: "ban:9223372036854775808x"},
		{name: "old message", data: "unban:12", action: unbanCommand, targetID: 12, change: makeInaccessible, isInaccessible: true},
		{name: "old message in an ordinary group", data: "ban:12", action: banCommand, targetID: 12, isInaccessible: true,
			change: func(q *models.CallbackQuery) {
				q.Message.Message.Chat.Type = models.ChatTypeGroup
				makeInaccessible(q)
			}},
		{name: "old private message", data: "close", change: func(q *models.CallbackQuery) {
			q.Message.Message.Chat.Type = models.ChatTypePrivate
			makeInaccessible(q)
		}},
		{name: "absent message", data: "close",
			change: func(q *models.CallbackQuery) { q.Message.Message = nil }},
		{name: "inline", data: "ban:1", change: func(q *models.CallbackQuery) {
			q.InlineMessageID, q.Message = "inline-message", models.MaybeInaccessibleMessage{}
		}},
		{name: "private", data: "close",
			change: func(q *models.CallbackQuery) { q.Message.Message.Chat.Type = models.ChatTypePrivate }},
		{name: "channel", data: "close",
			change: func(q *models.CallbackQuery) { q.Message.Message.Chat.Type = models.ChatTypeChannel }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q := &models.CallbackQuery{ID: "click", Data: tc.data, From: models.User{ID: 23, LanguageCode: "zh-CN"},
				Message: models.MaybeInaccessibleMessage{Type: models.MaybeInaccessibleMessageTypeMessage,
					Message: &models.Message{ID: 9, Date: 1, Chat: models.Chat{ID: -100, Type: models.ChatTypeSupergroup}}},
			}
			if tc.change != nil {
				tc.change(q)
			}
			chatType := models.ChatTypeSupergroup
			if q.Message.Message != nil {
				chatType = q.Message.Message.Chat.Type
			} else if q.Message.InaccessibleMessage != nil {
				chatType = q.Message.InaccessibleMessage.Chat.Type
			}
			got, ok := parseButton(q)
			if accepted := tc.action != ""; ok != accepted {
				t.Fatalf("parseButton matched = %t, want %t", ok, accepted)
			}
			if !ok {
				return
			}
			want := buttonCommand{chatID: -100, chatType: chatType, messageID: 9, isInaccessible: tc.isInaccessible,
				callbackID: "click", userID: 23, userLanguage: "zh-CN", action: tc.action, targetID: tc.targetID}
			if got != want {
				t.Errorf("parseButton = %+v, want %+v", got, want)
			}
		})
	}
}

// makeInaccessible leaves out the content of the message, as Telegram does for old ones.
func makeInaccessible(q *models.CallbackQuery) {
	m := q.Message.Message
	q.Message = models.MaybeInaccessibleMessage{
		Type:                models.MaybeInaccessibleMessageTypeInaccessibleMessage,
		InaccessibleMessage: &models.InaccessibleMessage{Chat: m.Chat, MessageID: m.ID},
	}
}

func TestMessageCommandTarget(t *testing.T) {
	person := &models.User{ID: 21}
	channel := &models.Chat{ID: -200, Type: models.ChatTypeChannel}
	for _, tc := range []struct {
		name      string
		args      string
		reply     *models.Message
		wantID    int64
		wantError commandResult
	}{
		{name: "explicit ID", args: " 12 ", wantID: 12},
		{name: "reply to a user", reply: &models.Message{From: person}, wantID: 21},
		{name: "parameter wins over reply", args: "12", reply: &models.Message{From: person}, wantID: 12},
		{name: "parameter wins over unavailable identity", args: "12", reply: &models.Message{From: person, SenderChat: channel}, wantID: 12},
		{name: "no argument or reply", wantError: resultUsage},
		{name: "whitespace uses reply", args: " \t ", reply: &models.Message{From: person}, wantID: 21},
		{name: "invalid ID does not fall back", args: "12x", reply: &models.Message{From: person}, wantError: resultUsage},
		{name: "negative ID does not fall back", args: "-12", reply: &models.Message{From: person}, wantError: resultUsage},
		{name: "zero ID does not fall back", args: "0", reply: &models.Message{From: person}, wantError: resultUsage},
		{name: "more than one argument", args: "12 21", reply: &models.Message{From: person}, wantError: resultUsage},
		{name: "integer overflow does not fall back", args: "9223372036854775808", reply: &models.Message{From: person}, wantError: resultUsage},
		{name: "highest supported ID", args: "4503599627370495", wantID: 4503599627370495},
		{name: "topic creator is not a reply target", reply: &models.Message{From: person, ForumTopicCreated: &models.ForumTopicCreated{}}, wantError: resultUsage},
		{name: "explicit ID still works in new topic", args: "12", reply: &models.Message{From: person, ForumTopicCreated: &models.ForumTopicCreated{}}, wantID: 12},
		{name: "reply to channel identity", reply: &models.Message{From: person, SenderChat: channel}, wantError: resultIdentityUnavailable},
		{name: "reply to anonymous administrator", reply: &models.Message{From: person, SenderChat: &models.Chat{ID: -100, Type: models.ChatTypeSupergroup}}, wantError: resultIdentityUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			message := commandInput(models.ChatTypeSupergroup, "/ban "+tc.args, 4)
			message.ReplyToMessage = tc.reply
			command, ok := parse(message, "OurBot")
			if !ok {
				t.Fatal("expected a command so the caller can check permission before resolving the target")
			}
			id, result := command.target()
			if id != tc.wantID || result != tc.wantError {
				t.Fatalf("target = (%d, %q), want (%d, %q)", id, result, tc.wantID, tc.wantError)
			}
		})
	}
}

func commandInput(chatType models.ChatType, text string, length int) *models.Message {
	chatID, threadID := int64(-100), 0
	switch chatType {
	case models.ChatTypePrivate:
		chatID = 23
	case models.ChatTypeSupergroup:
		threadID = 7
	}
	return &models.Message{
		Chat: models.Chat{ID: chatID, Type: chatType},
		From: &models.User{ID: 23, LanguageCode: "zh-CN"},
		ID:   9, MessageThreadID: threadID, IsTopicMessage: threadID != 0,
		Text: text, Entities: []models.MessageEntity{{Type: models.MessageEntityTypeBotCommand, Length: length}},
	}
}

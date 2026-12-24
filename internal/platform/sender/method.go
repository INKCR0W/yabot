package sender

import "strings"

type methodClass uint8

// The most urgent class comes first. Messages and other writes are equally urgent.
const (
	methodJoinRequest methodClass = iota
	// methodQuery covers get* and answerCallbackQuery, which change nothing in a chat.
	methodQuery
	methodMessage
	// methodOther covers every other write, such as banChatMember.
	methodOther
	methodClassCount
)

// classifyMethod picks the 429 scope and per-chat buckets by prefix: send*, edit*, copyMessage*
// and forwardMessage* are messages, except the join-request methods.
func classifyMethod(method string) methodClass {
	switch method {
	case "sendChatJoinRequestWebApp", "answerChatJoinRequestQuery", "approveChatJoinRequest", "declineChatJoinRequest":
		return methodJoinRequest
	case "answerCallbackQuery":
		return methodQuery
	}
	if strings.HasPrefix(method, "get") {
		return methodQuery
	}
	for _, prefix := range [...]string{"send", "edit", "copyMessage", "forwardMessage"} {
		if strings.HasPrefix(method, prefix) {
			return methodMessage
		}
	}
	return methodOther
}

// rateLimited reports whether the methods run on the message scheduler and spend global message tokens.
// Telegram may count admin writes toward the same global limit as messages, but a button answer sends
// no message and would expire while queued behind them.
func (class methodClass) rateLimited() bool {
	return class >= methodMessage
}

// pauseRank is where a 429 of a chat begins to pause its requests. Higher ranks are paused too.
func (class methodClass) pauseRank() methodClass {
	return min(class, methodMessage)
}

// Unlisted methods use a bounded label regardless of their scheduling class.
func methodLabel(method string) string {
	switch method {
	case "sendChatJoinRequestWebApp", "answerChatJoinRequestQuery", "approveChatJoinRequest", "declineChatJoinRequest",
		"sendMessage", "editMessageText", "editMessageReplyMarkup", "editMessageCaption", "editMessageMedia",
		"sendPhoto", "sendDocument", "sendVideo", "sendAnimation", "sendAudio", "sendVoice", "sendSticker",
		"sendMediaGroup", "copyMessage", "forwardMessage",
		"getChat", "getChatMember", "getChatMemberCount", "getChatAdministrators", "leaveChat", "deleteMessage",
		"banChatMember", "unbanChatMember", "answerCallbackQuery":
		return method
	}
	return "other"
}

type chatBucketKind uint8

const (
	noChatBucket chatBucketKind = iota
	groupChatBucket
	privateChatBucket
)

func (class methodClass) bucketKind(chatID int64) chatBucketKind {
	switch {
	case class != methodMessage || chatID == 0:
		return noChatBucket
	case chatID < 0:
		return groupChatBucket
	default:
		return privateChatBucket
	}
}

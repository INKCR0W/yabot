package sender

import "strings"

type methodClass uint8

const (
	methodJoinRequest methodClass = iota
	methodMessage
	methodOther
	methodClassCount
)

// classifyMethod picks the 429 scope and per-chat buckets by prefix: send*, edit*, copyMessage*
// and forwardMessage* are messages, except the join-request methods.
func classifyMethod(method string) methodClass {
	switch method {
	case "sendChatJoinRequestWebApp", "answerChatJoinRequestQuery", "approveChatJoinRequest", "declineChatJoinRequest":
		return methodJoinRequest
	}
	for _, prefix := range [...]string{"send", "edit", "copyMessage", "forwardMessage"} {
		if strings.HasPrefix(method, prefix) {
			return methodMessage
		}
	}
	return methodOther
}

// rateLimited reports whether a method runs on the message scheduler and spends global message tokens.
// Join-request methods, answerCallbackQuery and get* queries are exempt: Telegram may count admin
// writes such as banChatMember toward the same global limit as messages, but a button answer sends
// no message and would expire while queued behind them.
func (class methodClass) rateLimited(method string) bool {
	return class != methodJoinRequest && method != "answerCallbackQuery" && !strings.HasPrefix(method, "get")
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

package sender

import "strings"

type methodClass uint8

const (
	methodJoinRequest methodClass = iota
	methodMessage
	methodOther
	methodClassCount
)

// classifyMethod picks the worker pool, rate limits and 429 scope by prefix: send*, edit*, copyMessage*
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

// methodInfo also returns the metric label. It names only the methods listed here, so an unlisted
// message method such as sendPoll is labeled other but still scheduled as a message.
func methodInfo(method string) (methodClass, string) {
	class := classifyMethod(method)
	switch method {
	case "sendChatJoinRequestWebApp", "answerChatJoinRequestQuery", "approveChatJoinRequest", "declineChatJoinRequest",
		"sendMessage", "editMessageText", "editMessageReplyMarkup", "editMessageCaption", "editMessageMedia",
		"sendPhoto", "sendDocument", "sendVideo", "sendAnimation", "sendAudio", "sendVoice", "sendSticker",
		"sendMediaGroup", "copyMessage", "forwardMessage",
		"getChat", "getChatMember", "getChatAdministrators", "leaveChat", "deleteMessage",
		"banChatMember", "unbanChatMember", "answerCallbackQuery":
		return class, method
	}
	return class, "other"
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

package sender

import (
	"bytes"
	"strings"
	"testing"

	"github.com/VictoriaMetrics/metrics"

	"github.com/INKCR0W/yabot/internal/platform/telegram"
)

func (class methodClass) String() string {
	switch class {
	case methodJoinRequest:
		return "join_request"
	case methodMessage:
		return "message"
	case methodQuery:
		return "query"
	case methodOther:
		return "other"
	default:
		return "unknown"
	}
}

func TestClassifyMethod(t *testing.T) {
	tests := []struct {
		class   methodClass
		label   string
		methods []string
	}{
		{methodJoinRequest, "join_request", []string{
			"sendChatJoinRequestWebApp", "answerChatJoinRequestQuery", "approveChatJoinRequest", "declineChatJoinRequest",
		}},
		{methodMessage, "message", []string{
			"sendMessage", "editMessageText", "editMessageReplyMarkup", "editMessageCaption", "editMessageMedia",
			"sendPhoto", "sendDocument", "sendVideo", "sendAnimation", "sendAudio", "sendVoice", "sendSticker",
			"sendMediaGroup", "copyMessage", "forwardMessage",
			"sendLocation", "sendPoll", "sendDice", "editMessageLiveLocation", "copyMessages", "forwardMessages",
		}},
		{methodQuery, "query", []string{
			"getChat", "getChatMember", "getChatMemberCount", "getChatAdministrators", "getMe", "answerCallbackQuery",
		}},
		{methodOther, "other", []string{
			"leaveChat", "deleteMessage", "banChatMember", "unbanChatMember", "unknownMethod", "SendMessage", "",
			"stopMessageLiveLocation", "stopPoll", "pinChatMessage", "setMyCommands",
		}},
	}
	for _, tt := range tests {
		t.Run(tt.label, func(t *testing.T) {
			for _, method := range tt.methods {
				class := classifyMethod(method)
				if class != tt.class {
					t.Errorf("classifyMethod(%q) = %s (%d), want %s (%d)", method, class, class, tt.label, tt.class)
				}
			}
		})
	}
}

func TestRateLimited(t *testing.T) {
	for _, method := range []string{
		"sendMessage", "editMessageText", "copyMessage", "forwardMessage", "sendPoll",
		"banChatMember", "unbanChatMember", "restrictChatMember", "deleteMessage",
		"leaveChat", "pinChatMessage", "setMyCommands", "unknownMethod",
	} {
		if !classifyMethod(method).rateLimited() {
			t.Errorf("rateLimited(%q) = false, want true", method)
		}
	}
	for _, method := range []string{
		"sendChatJoinRequestWebApp", "answerChatJoinRequestQuery", "approveChatJoinRequest", "declineChatJoinRequest",
		"answerCallbackQuery", "getChat", "getChatMember", "getChatMemberCount", "getChatAdministrators", "getMe",
	} {
		if classifyMethod(method).rateLimited() {
			t.Errorf("rateLimited(%q) = true, want false", method)
		}
	}
}

func TestMethodAttemptLabels(t *testing.T) {
	for _, tc := range []struct {
		method string
		label  string
	}{
		{"banChatMember", "banChatMember"},
		{"unbanChatMember", "unbanChatMember"},
		{"answerCallbackQuery", "answerCallbackQuery"},
		{"getChatMemberCount", "getChatMemberCount"},
		{"unknownMethod", "other"},
		{"sendPoll", "other"},
	} {
		t.Run(tc.method, func(t *testing.T) {
			set := metrics.NewSet()
			m := newSenderMetrics(set)
			m.countAttempt(Request{Method: tc.method, Class: Interactive}, telegram.OK)
			var b bytes.Buffer
			set.WritePrometheus(&b)
			want := `yabot_sender_requests_total{method="` + tc.label + `",class="interactive",outcome="ok"} 1`
			if !strings.Contains(b.String(), want+"\n") {
				t.Errorf("metrics missing %q", want)
			}
		})
	}
}

func TestMethodClassBucketKind(t *testing.T) {
	tests := []struct {
		class methodClass
		want  [3]chatBucketKind
	}{
		{methodJoinRequest, [3]chatBucketKind{noChatBucket, noChatBucket, noChatBucket}},
		{methodMessage, [3]chatBucketKind{groupChatBucket, noChatBucket, privateChatBucket}},
		{methodOther, [3]chatBucketKind{noChatBucket, noChatBucket, noChatBucket}},
	}
	for _, tt := range tests {
		t.Run(tt.class.String(), func(t *testing.T) {
			for i, chatID := range [...]int64{-42, 0, 42} {
				if got := tt.class.bucketKind(chatID); got != tt.want[i] {
					t.Errorf("bucketKind(%d) = %d, want %d", chatID, got, tt.want[i])
				}
			}
		})
	}
}

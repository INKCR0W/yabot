package commands

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/go-telegram/bot/models"

	"github.com/INKCR0W/yabot/internal/platform/sender"
	"github.com/INKCR0W/yabot/internal/platform/telegram"
)

type replyTestSender func(sender.Request) error

func (f replyTestSender) Enqueue(r sender.Request) error { return f(r) }

func TestGroupReplyLanguageAndAddress(t *testing.T) {
	for _, tc := range []struct {
		name, group, actor, wantText string
	}{
		{name: "group overrides actor", group: "zh-Hans", actor: "en", wantText: "请回复"},
		{name: "actor language", actor: "zh-CN", wantText: "请回复"},
		{name: "default language", actor: "es", wantText: "Reply to a user"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newModerationFixture(t)
			f.operator = true
			c := f.commands
			c.deps.Language = func(int64) string { return tc.group }
			c.deps.BotUsername = "bot<name>"
			replied := false
			upstream := newMenuTestBot(t, func(r *http.Request) string {
				if err := r.ParseMultipartForm(1 << 20); err != nil {
					t.Fatal(err)
				}
				gotText := r.PostForm.Get("text")
				if !strings.Contains(gotText, tc.wantText) || !strings.Contains(gotText, "/ban@bot&lt;name&gt;") {
					t.Errorf("reply text = %q", gotText)
				}
				var params models.ReplyParameters
				if err := json.Unmarshal([]byte(r.PostForm.Get("reply_parameters")), &params); err != nil {
					t.Fatal(err)
				}
				if params.MessageID != 17 || !params.AllowSendingWithoutReply ||
					r.PostForm.Get("message_thread_id") != "29" ||
					r.PostForm.Get("parse_mode") != "HTML" || r.PostForm.Get("disable_notification") != "true" ||
					r.PostForm.Has("reply_markup") {
					t.Errorf("unexpected reply fields: %v", r.PostForm)
				}
				replied = true
				return `{"ok":true,"result":{"message_id":500}}`
			})
			c.deps.Sender = replyTestSender(func(r sender.Request) error {
				err := r.Do(t.Context(), upstream)
				r.Done(sender.Result{Outcome: telegram.Classify(err), Err: err, Attempts: 1})
				return nil
			})
			n := messageCommand{
				chatID: moderationChatID, userID: moderationActorID, name: banCommand, userLanguage: tc.actor,
				messageID: 17, threadID: 29,
			}
			if got := c.process(t.Context(), n, moderationEpoch); got != "usage" || !replied {
				t.Errorf("outcome = %q, replied = %t", got, replied)
			}
		})
	}
}

func TestReplyFailureOutcome(t *testing.T) {
	for _, tc := range []struct {
		name         string
		result       sender.Result
		enqueueError error
	}{
		{name: "enqueue refused", enqueueError: sender.ErrBusy},
		{name: "permission failure", result: sender.Result{Outcome: telegram.Outcome{Class: telegram.Permission}, Attempts: 1}},
		{name: "retryable failure", result: sender.Result{Outcome: telegram.Outcome{Class: telegram.Retry}, Attempts: 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newModerationFixture(t)
			f.operator, f.blacklisted = true, true
			c := f.commands
			c.deps.Sender = replyTestSender(func(r sender.Request) error {
				if r.Method != "sendMessage" || !r.NoRetry || r.Class != sender.Interactive {
					t.Errorf("reply request = %+v", r)
				}
				if tc.enqueueError != nil {
					return tc.enqueueError
				}
				r.Done(tc.result)
				return nil
			})
			m := messageCommand{
				chatID: moderationChatID, userID: moderationActorID, name: unbanCommand, replyID: moderationTargetID,
			}
			if got := c.process(t.Context(), m, moderationEpoch); got != "ok" {
				t.Errorf("outcome = %q, want ok", got)
			}
			if f.blacklisted || !slices.Equal(f.events, []string{"remove"}) {
				t.Errorf("listed = %t, operations = %v", f.blacklisted, f.events)
			}
			f.checkAudit(t, "unban", moderationTargetID)
			m = messageCommand{chatID: moderationActorID, userID: moderationActorID, name: startCommand}
			if got := c.process(t.Context(), m, 0); got != "unavailable" {
				t.Errorf("start outcome = %q, want unavailable", got)
			}
		})
	}
}

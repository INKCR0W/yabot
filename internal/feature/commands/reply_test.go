package commands

import (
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

func TestGroupReplyLanguageAndHTMLEscaping(t *testing.T) {
	for _, tc := range []struct {
		name, preference, actor, wantText string
	}{
		{name: "operator preference overrides Telegram language", preference: "zh-Hans", actor: "en", wantText: "请回复"},
		{name: "actor language", actor: "zh-CN", wantText: "请回复"},
		{name: "default language", actor: "es", wantText: "Reply to a user"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newModerationFixture(t)
			f.operator = true
			c := f.commands
			c.deps.UserLanguage = func(id int64) string {
				if id == moderationActorID {
					return tc.preference
				}
				return "en"
			}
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
				replied = true
				return `{"ok":true,"result":{"message_id":500}}`
			})
			c.deps.Sender = replyTestSender(func(r sender.Request) error {
				err := r.Do(t.Context(), upstream)
				r.Done(sender.Result{Outcome: telegram.Classify(err), Err: err, Attempts: 1})
				return nil
			})
			m := messageCommand{
				chatID: moderationChatID, userID: moderationActorID, name: banCommand, userLanguage: tc.actor,
			}
			c.process(t.Context(), m, moderationEpoch)
			if !replied {
				t.Error("command did not reply")
			}
		})
	}
}

func TestResultMarkup(t *testing.T) {
	c := newModerationFixture(t).commands
	for _, tc := range []struct {
		result     commandResult
		fromButton bool
		want       []string
	}{
		{result: resultUsage},
		{result: resultUsage, fromButton: true, want: []string{"close"}},
		{result: resultIdentityUnavailable},
		{result: resultTargetAdmin, want: []string{"close"}},
		{result: resultFull, want: []string{"close"}},
		{result: resultUnavailable, want: []string{"close"}},
		{result: resultBanRemoved, want: []string{"unban:72", "close"}},
		{result: resultBanAbsent, want: []string{"unban:72", "close"}},
		{result: resultBanNotRemoved, want: []string{"unban:72", "close"}},
		{result: resultBanNoPermission, want: []string{"unban:72", "close"}},
		{result: resultUnbanRemoved, want: []string{"close"}},
		{result: resultNotListed, want: []string{"close"}},
	} {
		name := string(tc.result)
		if tc.fromButton {
			name += " from button"
		}
		t.Run(name, func(t *testing.T) {
			markup := c.resultMarkup("zh-Hans", tc.result, 72, tc.fromButton)
			var data, labels []string
			if markup != nil {
				keyboard, ok := markup.(models.InlineKeyboardMarkup)
				if !ok {
					t.Fatalf("reply markup has type %T", markup)
				}
				for _, row := range keyboard.InlineKeyboard {
					for _, button := range row {
						labels = append(labels, button.Text)
						data = append(data, button.CallbackData)
					}
				}
			}
			if !slices.Equal(data, tc.want) || (markup == nil) != (len(tc.want) == 0) {
				t.Errorf("buttons = %v, want %v", data, tc.want)
			}
			var wantLabels []string
			for _, button := range tc.want {
				if button == "close" {
					wantLabels = append(wantLabels, "好")
				} else {
					wantLabels = append(wantLabels, "移出黑名单")
				}
			}
			if !slices.Equal(labels, wantLabels) {
				t.Errorf("button labels = %v, want %v", labels, wantLabels)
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
			f.checkNoPeerLog(t, moderationTargetID)
			m = messageCommand{chatID: moderationActorID, userID: moderationActorID, name: startCommand}
			if got := c.process(t.Context(), m, 0); got != "unavailable" {
				t.Errorf("start outcome = %q, want unavailable", got)
			}
		})
	}
}

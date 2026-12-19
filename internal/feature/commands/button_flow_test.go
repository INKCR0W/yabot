package commands_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-telegram/bot/models"

	"github.com/INKCR0W/yabot/internal/feature/commands"
	"github.com/INKCR0W/yabot/internal/platform/store/storetest"
	"github.com/INKCR0W/yabot/internal/tenant/chats"
	"github.com/INKCR0W/yabot/internal/tenant/peerlist"
)

func TestButtonPermissionAcrossAccessModes(t *testing.T) {
	actors := []struct {
		name          string
		id            int64
		member        string
		admins, owner bool
		failure       bool
	}{
		{name: "owner", id: flowOperator, member: `"status":"creator","is_anonymous":true`, admins: true, owner: true},
		{name: "admin with ban permission", id: 42, member: `"status":"administrator","can_restrict_members":true`, admins: true},
		{name: "admin without ban permission", id: 43, member: `"status":"administrator"`},
		{name: "allowlisted member", id: 44, member: `"status":"member"`, admins: true, owner: true},
		{name: "ordinary member", id: 45, member: `"status":"member"`},
		{name: "owner lookup unavailable", id: flowOperator, failure: true},
	}
	for _, access := range []string{"admins", "owner"} {
		t.Run(access, func(t *testing.T) {
			dir := storetest.TempDir(t)
			synctest.Test(t, func(t *testing.T) {
				db, lists := newFlowDatabase(t, dir)
				view := newFlowView()
				memberResponses := make(map[string]string)
				s, calls := newFlowTelegram(t, func(_ *http.Request, call flowBotCall) (string, error) {
					if call.method == "getChatMember" {
						return memberResponses[call.form.Get("user_id")], nil
					}
					return "", nil
				})
				f := startCommandFlow(t, 1, db, commands.Deps{
					Chats: view, Sender: s, Authz: newFlowAuthz(t, view, s), Lists: lists,
				})
				f.setAccess(access)
				startFlowSender(t, s)
				const allowedUser = 44
				checkFlow(t, lists.Add(t.Context(), peerlist.Operators, flowChat, allowedUser, nil))
				outcomes := make(map[string]uint64)
				for i, actor := range actors {
					actorID := strconv.FormatInt(actor.id, 10)
					response := fmt.Sprintf(`{"ok":true,"result":{%s,"user":{"id":%s}}}`, actor.member, actorID)
					if actor.failure {
						response = `{"ok":false,"error_code":400,"description":"Bad Request: not enough rights"}`
					}
					memberResponses[actorID] = response
					checkFlow(t, lists.Add(t.Context(), peerlist.Blacklist, flowChat, flowTarget, nil))
					messageID := 200 + i
					queryID := fmt.Sprintf("query-%d", i)
					f.acceptButton(messageID, actor.id, queryID, "unban:72")
					if actor.id != allowedUser && (access == "admins" || actor.id == flowOperator) {
						assertFlowCall(t, takeFlow(t, calls), "getChatMember", actorID)
					}
					allowed := actor.admins && access == "admins" || actor.owner && access == "owner"
					assertButtonFlowAnswer(t, takeFlow(t, calls), queryID, !allowed)
					outcome := "denied"
					if allowed {
						assertButtonFlowEdit(t, takeFlow(t, calls), messageID, "移出本群黑名单", "close")
						outcome = "ok"
					}
					synctest.Wait()
					if got := lists.Blacklisted(flowChat, flowTarget); got == allowed {
						t.Errorf("%s: listed after click = %t, want %t", actor.name, got, !allowed)
					}
					assertNoFlowValue(t, calls)
					outcomes[flowMetric("unban_button", outcome)]++
				}
				f.acceptButton(250, 45, "close-denied", "close")
				if access == "admins" {
					assertFlowCall(t, takeFlow(t, calls), "getChatMember", "45")
				}
				assertButtonFlowAnswer(t, takeFlow(t, calls), "close-denied", true)
				synctest.Wait()
				assertNoFlowValue(t, calls)
				outcomes[flowMetric("close_button", "denied")]++
				f.assertOutcomes(outcomes)
			})
		})
	}
}

func TestAnonymousOwnerConfirmsBanAndRemovesItWithSQLite(t *testing.T) {
	dir := storetest.TempDir(t)
	synctest.Test(t, func(t *testing.T) {
		db, lists := newFlowDatabase(t, dir)
		view := newFlowView()
		s, calls := newFlowTelegram(t, func(_ *http.Request, call flowBotCall) (string, error) {
			if call.method == "getChatMember" && call.form.Get("user_id") == "41" {
				return `{"ok":true,"result":{"status":"creator","user":{"id":41},"is_anonymous":true}}`, nil
			}
			return "", nil
		})
		f := startCommandFlow(t, 1, db, commands.Deps{
			Chats: view, Sender: s, Authz: newFlowAuthz(t, view, s), Lists: lists,
		})
		f.setAccess("owner")
		startFlowSender(t, s)
		group := models.Chat{ID: flowChat, Type: models.ChatTypeSupergroup}
		f.acceptMessage(&models.Message{
			ID: 101, Chat: group, SenderChat: &group, From: &models.User{ID: 1087968824, LanguageCode: "zh-CN"},
			Text: "/ban 72", MessageThreadID: flowThread, IsTopicMessage: true,
			Entities: []models.MessageEntity{{Type: models.MessageEntityTypeBotCommand, Length: len("/ban")}},
		})
		text := assertFlowReply(t, takeFlow(t, calls), 101, "ban:72", "close")
		if !strings.Contains(text, "blacklist") {
			t.Errorf("anonymous confirmation did not use English: %q", text)
		}
		synctest.Wait()
		assertNoFlowValue(t, calls)
		assertFlowBlacklist(t, lists, false)
		f.assertOutcomes(map[string]uint64{flowMetric("ban", "confirming"): 1})

		f.acceptButton(200, flowOperator, "confirm", "ban:72")
		assertFlowCall(t, takeFlow(t, calls), "getChatMember", "41")
		assertButtonFlowAnswer(t, takeFlow(t, calls), "confirm", false)
		assertFlowCall(t, takeFlow(t, calls), "getChatMember", "72")
		assertFlowCall(t, takeFlow(t, calls), "unbanChatMember", "72")
		edit := takeFlow(t, calls)
		assertButtonFlowEdit(t, edit, 200, "加入黑名单并移出群", "unban:72", "close")
		assertFlowBlacklist(t, lists, true)

		f.acceptButton(200, flowOperator, "undo", "unban:72")
		assertFlowCall(t, takeFlow(t, calls), "getChatMember", "41")
		assertButtonFlowAnswer(t, takeFlow(t, calls), "undo", false)
		assertButtonFlowEdit(t, takeFlow(t, calls), 200, "移出本群黑名单", "close")
		assertFlowBlacklist(t, lists, false)

		f.acceptButton(200, flowOperator, "done", "close")
		assertFlowCall(t, takeFlow(t, calls), "getChatMember", "41")
		assertButtonFlowAnswer(t, takeFlow(t, calls), "done", false)
		assertButtonFlowDelete(t, takeFlow(t, calls), 200)
		synctest.Wait()
		assertNoFlowValue(t, calls)
		f.assertOutcomes(map[string]uint64{
			flowMetric("ban", "confirming"): 1, flowMetric("ban_button", "ok"): 1,
			flowMetric("unban_button", "ok"): 1, flowMetric("close_button", "ok"): 1,
		})
		f.assertTicketsReturned()
	})
}

func TestAnonymousCommandOnlyConfirmsValidTargetsInUsableGroups(t *testing.T) {
	for _, tc := range []struct {
		name, command, target   string
		state                   chats.ChatState
		channelReply, blocked   bool
		outcome, text, callback string
	}{
		{name: "degraded group", command: "/unban", target: "72", state: chats.Degraded,
			outcome: "confirming", text: "移出本群黑名单", callback: "unban:72"},
		{name: "invalid target", command: "/ban", target: "7x", outcome: "usage", text: "请回复用户的消息"},
		{name: "bot target", command: "/ban", target: "99", outcome: "usage", text: "请回复用户的消息"},
		{name: "oversized target", command: "/ban", target: "4503599627370496", outcome: "usage", text: "请回复用户的消息"},
		{name: "channel reply", command: "/ban", channelReply: true, outcome: "usage", text: "无法对频道或匿名身份使用"},
		{name: "confirmation not delivered", command: "/ban", target: "72", blocked: true,
			outcome: "unavailable", text: "加入黑名单并移出群", callback: "ban:72"},
		{name: "onboarding group", command: "/ban", target: "72", state: chats.Onboarding, outcome: "denied"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				view := newFlowView()
				if tc.state != "" {
					snapshot, _ := view.State(flowChat)
					snapshot.State = tc.state
					view.rows.Store(flowChat, snapshot)
				}
				s, calls := newFlowTelegram(t, func(_ *http.Request, call flowBotCall) (string, error) {
					if tc.blocked && call.method == "sendMessage" {
						return `{"ok":false,"error_code":400,"description":"Bad Request: not enough rights"}`, nil
					}
					return "", nil
				})
				f := startCommandFlow(t, 1, nil, commands.Deps{
					Chats: view, Sender: s, Authz: newFlowAuthz(t, view, s), Lists: &buttonFlowNoWrites{t: t},
					// Only the owner prefers Chinese; the anonymous sender's English must not win.
					UserLanguage: func(id int64) string {
						if id == flowOperator {
							return "zh-Hans"
						}
						return "en"
					},
				})
				startFlowSender(t, s)
				group := models.Chat{ID: flowChat, Type: models.ChatTypeSupergroup}
				message := &models.Message{
					ID: 101, Chat: group, SenderChat: &group, From: &models.User{LanguageCode: "en"},
					Text: tc.command + " " + tc.target, MessageThreadID: flowThread, IsTopicMessage: true,
					Entities: []models.MessageEntity{{Type: models.MessageEntityTypeBotCommand, Length: len(tc.command)}},
				}
				if tc.channelReply {
					message.ReplyToMessage = &models.Message{SenderChat: &models.Chat{ID: -10, Type: models.ChatTypeChannel}}
				}
				f.acceptMessage(message)
				if tc.text != "" {
					call := takeFlow(t, calls)
					assertFlowCall(t, call, "sendMessage", "")
					if !strings.Contains(call.form.Get("text"), tc.text) {
						t.Errorf("confirmation text = %q, want %q", call.form.Get("text"), tc.text)
					}
					if tc.callback != "" {
						assertFlowReply(t, call, 101, tc.callback, "close")
					} else if call.form.Has("reply_markup") {
						t.Errorf("invalid target reply had a keyboard: %v", call.form)
					}
				}
				synctest.Wait()
				assertNoFlowValue(t, calls)
				f.assertOutcomes(map[string]uint64{flowMetric(tc.command[1:], tc.outcome): 1})
			})
		})
	}
}

func TestButtonTargetValidationProducesUsageAndClose(t *testing.T) {
	for _, tc := range []struct {
		data   string
		metric string
	}{
		{data: "ban:99", metric: "ban_button"},
		{data: "unban:4503599627370496", metric: "unban_button"},
		{data: "ban:9223372036854775808", metric: "ban_button"},
	} {
		t.Run(tc.data, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, calls := newFlowTelegram(t, nil)
				view := newFlowView()
				f := startCommandFlow(t, 1, nil, commands.Deps{
					Chats: view, Sender: s, Authz: newFlowAuthz(t, view, s),
					Lists: &buttonFlowNoWrites{t: t},
				})
				startFlowSender(t, s)
				f.acceptButton(200, flowOperator, "forged", tc.data)
				assertFlowCall(t, takeFlow(t, calls), "getChatMember", "41")
				assertButtonFlowAnswer(t, takeFlow(t, calls), "forged", false)
				assertButtonFlowEdit(t, takeFlow(t, calls), 200, "请回复用户的消息", "close")
				synctest.Wait()
				assertNoFlowValue(t, calls)
				f.assertOutcomes(map[string]uint64{flowMetric(tc.metric, "usage"): 1})
			})
		})
	}
}

func TestButtonRepliesUseClickerLanguage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const outsider = 45
		s, calls := newFlowTelegram(t, nil)
		view := newFlowView()
		preferences := map[int64]string{outsider: "en"}
		f := startCommandFlow(t, 1, nil, commands.Deps{
			Chats: view, Sender: s, Authz: newFlowAuthz(t, view, s), Lists: &flowListStub{},
			UserLanguage: func(id int64) string { return preferences[id] },
		})
		startFlowSender(t, s)
		f.acceptButton(250, outsider, "outsider", "unban:72")
		assertFlowCall(t, takeFlow(t, calls), "getChatMember", "45")
		denied := takeFlow(t, calls)
		if text := denied.form.Get("text"); denied.method != "answerCallbackQuery" || text != "You don’t have permission." {
			t.Errorf("denied popup = %s %q, want the clicker's English", denied.method, text)
		}
		synctest.Wait()
		assertNoFlowValue(t, calls)

		preferences[flowOperator] = "en"
		f.acceptButton(200, flowOperator, "english", "unban:72")
		assertFlowCall(t, takeFlow(t, calls), "getChatMember", "41")
		assertButtonFlowAnswer(t, takeFlow(t, calls), "english", false)
		edit := takeFlow(t, calls)
		assertFlowCall(t, edit, "editMessageText", "")
		if text := edit.form.Get("text"); !strings.Contains(text, "blacklist") {
			t.Errorf("edit text = %q, want the clicker's English", text)
		}
		synctest.Wait()
		assertNoFlowValue(t, calls)
	})
}

func TestOldButtonsAnswerInNewMessage(t *testing.T) {
	dir := storetest.TempDir(t)
	synctest.Test(t, func(t *testing.T) {
		db, lists := newFlowDatabase(t, dir)
		const outsider = 45
		s, calls := newFlowTelegram(t, func(_ *http.Request, call flowBotCall) (string, error) {
			switch {
			case call.method == "editMessageText":
				return `{"ok":false,"error_code":400,"description":"Bad Request: message to edit not found"}`, nil
			case call.method == "deleteMessage":
				return `{"ok":false,"error_code":400,"description":"Bad Request: message can't be deleted"}`, nil
			case call.method == "getChatMember" && call.form.Get("user_id") == "72":
				return `{"ok":true,"result":{"status":"left","user":{"id":72}}}`, nil
			}
			return "", nil
		})
		view := newFlowView()
		// Many shards make a wrong key very likely to pick a wrong one.
		f := startShardedCommandFlow(t, 32, 1, db, commands.Deps{
			Chats: view, Sender: s, Authz: newFlowAuthz(t, view, s), Lists: lists,
		})
		startFlowSender(t, s)

		f.acceptOldButton(200, outsider, "outsider", "unban:72")
		assertFlowCall(t, takeFlow(t, calls), "getChatMember", "45")
		assertButtonFlowAnswer(t, takeFlow(t, calls), "outsider", true)

		f.acceptOldButton(200, flowOperator, "ban", "ban:72")
		assertFlowCall(t, takeFlow(t, calls), "getChatMember", "41")
		assertButtonFlowAnswer(t, takeFlow(t, calls), "ban", false)
		assertFlowCall(t, takeFlow(t, calls), "getChatMember", "72")
		text := assertFlowReplyInThread(t, takeFlow(t, calls), 200, "", "unban:72", "close")
		if !strings.Contains(text, "加入黑名单，该用户已不在群里") {
			t.Errorf("ban result = %q", text)
		}
		assertFlowBlacklist(t, lists, true)

		f.acceptOldButton(200, flowOperator, "unban", "unban:72")
		assertFlowCall(t, takeFlow(t, calls), "getChatMember", "41")
		assertButtonFlowAnswer(t, takeFlow(t, calls), "unban", false)
		text = assertFlowReplyInThread(t, takeFlow(t, calls), 200, "", "close")
		if !strings.Contains(text, "移出本群黑名单") {
			t.Errorf("unban result = %q", text)
		}
		assertFlowBlacklist(t, lists, false)

		f.acceptOldButton(200, flowOperator, "close", "close")
		assertFlowCall(t, takeFlow(t, calls), "getChatMember", "41")
		assertButtonFlowAnswer(t, takeFlow(t, calls), "close", false)
		assertButtonFlowDelete(t, takeFlow(t, calls), 200)
		synctest.Wait()
		assertNoFlowValue(t, calls)
		f.assertOutcomes(map[string]uint64{
			flowMetric("unban_button", "denied"): 1, flowMetric("unban_button", "ok"): 1,
			flowMetric("ban_button", "ok"): 1, flowMetric("close_button", "ok"): 1,
		})
		f.assertTicketsReturned()
	})
}

func TestCancelThenConfirmSurvivesExpiredAnswerAndDeletedMessage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		writes := make(chan struct{}, 1)
		deletes := 0
		s, calls := newFlowTelegram(t, func(_ *http.Request, call flowBotCall) (string, error) {
			switch call.method {
			case "getChatMember":
				switch call.form.Get("user_id") {
				case "42":
					return `{"ok":true,"result":{"status":"administrator","user":{"id":42},"can_restrict_members":true}}`, nil
				case "72":
					return `{"ok":true,"result":{"status":"left","user":{"id":72}}}`, nil
				}
			case "answerCallbackQuery":
				if call.form.Get("callback_query_id") == "expired" {
					return `{"ok":false,"error_code":400,"description":"Bad Request: query is too old"}`, nil
				}
			case "editMessageText":
				return `{"ok":false,"error_code":400,"description":"Bad Request: message to edit not found"}`, nil
			case "deleteMessage":
				deletes++
				if deletes > 1 {
					return `{"ok":false,"error_code":400,"description":"Bad Request: message to delete not found"}`, nil
				}
			}
			return "", nil
		})
		view := newFlowView()
		f := startCommandFlow(t, 1, nil, commands.Deps{
			Chats: view, Sender: s, Authz: newFlowAuthz(t, view, s),
			Lists: &flowListStub{onAdd: func(context.Context) { writes <- struct{}{} }},
		})
		startFlowSender(t, s)

		f.acceptButton(200, flowOperator, "cancel", "close")
		assertFlowCall(t, takeFlow(t, calls), "getChatMember", "41")
		assertButtonFlowAnswer(t, takeFlow(t, calls), "cancel", false)
		assertButtonFlowDelete(t, takeFlow(t, calls), 200)

		f.acceptButton(200, 42, "expired", "ban:72")
		assertFlowCall(t, takeFlow(t, calls), "getChatMember", "42")
		assertButtonFlowAnswer(t, takeFlow(t, calls), "expired", false)
		assertFlowCall(t, takeFlow(t, calls), "getChatMember", "72")
		takeFlow(t, writes)
		assertButtonFlowEdit(t, takeFlow(t, calls), 200, "该用户已不在群里", "unban:72", "close")

		f.acceptButton(200, 42, "already-deleted", "close")
		assertFlowCall(t, takeFlow(t, calls), "getChatMember", "42")
		assertButtonFlowAnswer(t, takeFlow(t, calls), "already-deleted", false)
		assertButtonFlowDelete(t, takeFlow(t, calls), 200)
		synctest.Wait()
		assertNoFlowValue(t, calls)
		assertNoFlowValue(t, writes)
		f.assertOutcomes(map[string]uint64{flowMetric("close_button", "ok"): 2, flowMetric("ban_button", "ok"): 1})
	})
}

func TestButtonStaleWriteKeepsConfirmationClickable(t *testing.T) {
	dir := storetest.TempDir(t)
	synctest.Test(t, func(t *testing.T) {
		db, lists := newFlowDatabase(t, dir)
		view := newFlowView()
		active, _ := view.State(flowChat)
		invalidate := true
		s, calls := newFlowTelegram(t, func(_ *http.Request, call flowBotCall) (string, error) {
			if call.method == "getChatMember" && call.form.Get("user_id") == "72" {
				if invalidate {
					changed := active
					changed.State = chats.Onboarding
					view.rows.Store(flowChat, changed)
					invalidate = false
				}
				return `{"ok":true,"result":{"status":"left","user":{"id":72}}}`, nil
			}
			return "", nil
		})
		f := startCommandFlow(t, 1, db, commands.Deps{
			Chats: view, Sender: s, Authz: newFlowAuthz(t, view, s), Lists: lists,
		})
		startFlowSender(t, s)
		f.acceptButton(200, flowOperator, "stale", "ban:72")
		assertFlowCall(t, takeFlow(t, calls), "getChatMember", "41")
		assertButtonFlowAnswer(t, takeFlow(t, calls), "stale", false)
		assertFlowCall(t, takeFlow(t, calls), "getChatMember", "72")
		synctest.Wait()
		assertNoFlowValue(t, calls)
		assertFlowBlacklist(t, lists, false)
		f.assertOutcomes(map[string]uint64{flowMetric("ban_button", "denied"): 1})

		view.rows.Store(flowChat, active)
		f.acceptButton(200, flowOperator, "try-again", "ban:72")
		assertFlowCall(t, takeFlow(t, calls), "getChatMember", "41")
		assertButtonFlowAnswer(t, takeFlow(t, calls), "try-again", false)
		assertFlowCall(t, takeFlow(t, calls), "getChatMember", "72")
		assertButtonFlowEdit(t, takeFlow(t, calls), 200, "该用户已不在群里", "unban:72", "close")
		synctest.Wait()
		assertNoFlowValue(t, calls)
		assertFlowBlacklist(t, lists, true)
		f.assertOutcomes(map[string]uint64{flowMetric("ban_button", "denied"): 1, flowMetric("ban_button", "ok"): 1})
	})
}

func TestButtonWaitsForEarlierCommandInSameChat(t *testing.T) {
	for _, test := range []struct {
		name     string
		newEpoch bool
	}{
		{name: "finishes in arrival order"},
		{name: "denied after bot rejoins", newEpoch: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				releaseKick := make(chan struct{})
				s, calls := newFlowSender(t, func(ctx context.Context) error {
					select {
					case <-releaseKick:
						return nil
					case <-ctx.Done():
						return ctx.Err()
					}
				})
				view := newFlowView()
				f := startCommandFlow(t, 2, nil, commands.Deps{
					Chats: view, Sender: s, Authz: newFlowAuthz(t, view, s), Lists: &flowListStub{},
				})
				startFlowSender(t, s)
				f.accept(flowChat, 101, "/ban 72")
				assertFlowCall(t, takeFlow(t, calls), "getChatMember", "41")
				assertFlowCall(t, takeFlow(t, calls), "getChatMember", "72")
				assertFlowCall(t, takeFlow(t, calls), "unbanChatMember", "72")

				f.acceptButton(200, flowOperator, "queued", "unban:72")
				f.barrier()
				synctest.Wait()
				assertNoFlowValue(t, calls)
				if test.newEpoch {
					snapshot, _ := view.State(flowChat)
					snapshot.State = chats.Removed
					view.rows.Store(flowChat, snapshot)
					snapshot.State = chats.Active
					snapshot.MemberEpoch++
					view.rows.Store(flowChat, snapshot)
				}
				close(releaseKick)
				assertFlowReply(t, takeFlow(t, calls), 101, "unban:72", "close")
				if !test.newEpoch {
					assertFlowCall(t, takeFlow(t, calls), "getChatMember", "41")
				}
				assertButtonFlowAnswer(t, takeFlow(t, calls), "queued", test.newEpoch)
				outcome := "denied"
				if !test.newEpoch {
					assertButtonFlowEdit(t, takeFlow(t, calls), 200, "移出本群黑名单", "close")
					outcome = "ok"
				}
				synctest.Wait()
				assertNoFlowValue(t, calls)
				f.assertOutcomes(map[string]uint64{flowMetric("ban", "ok"): 1, flowMetric("unban_button", outcome): 1})
				f.assertTicketsReturned()
			})
		})
	}
}

func (f *commandFlow) acceptButton(messageID int, actorID int64, callbackID, data string) {
	f.t.Helper()
	update := buttonUpdate(messageID, actorID, callbackID, data)
	checkFlow(f.t, f.router.Accept(update, time.Now()).Wait(flowWait))
}

// acceptOldButton clicks in a message whose content Telegram leaves out.
func (f *commandFlow) acceptOldButton(messageID int, actorID int64, callbackID, data string) {
	f.t.Helper()
	update := buttonUpdate(messageID, actorID, callbackID, data)
	update.CallbackQuery.Message = models.MaybeInaccessibleMessage{
		Type: models.MaybeInaccessibleMessageTypeInaccessibleMessage,
		InaccessibleMessage: &models.InaccessibleMessage{
			Chat: update.CallbackQuery.Message.Message.Chat, MessageID: messageID,
		},
	}
	checkFlow(f.t, f.router.Accept(update, time.Now()).Wait(flowWait))
}

func buttonUpdate(messageID int, actorID int64, callbackID, data string) *models.Update {
	return &models.Update{ID: int64(messageID), CallbackQuery: &models.CallbackQuery{
		ID: callbackID, From: models.User{ID: actorID, LanguageCode: "zh-CN"}, Data: data,
		Message: models.MaybeInaccessibleMessage{
			Type: models.MaybeInaccessibleMessageTypeMessage,
			Message: &models.Message{
				ID: messageID, Date: int(time.Now().Unix()), Chat: models.Chat{ID: flowChat, Type: models.ChatTypeSupergroup},
			},
		},
	}}
}

func assertButtonFlowAnswer(t *testing.T, call flowBotCall, callbackID string, denied bool) {
	t.Helper()
	if call.method != "answerCallbackQuery" || call.form.Get("callback_query_id") != callbackID {
		t.Fatalf("Telegram call = %s %v, want answer for %s", call.method, call.form, callbackID)
	}
	text, alert := call.form.Get("text"), call.form.Get("show_alert") == "true"
	if denied {
		if !alert || !strings.Contains(text, "没有权限") {
			t.Errorf("denied callback lacked permission alert: %v", call.form)
		}
	} else if text != "" || alert {
		t.Errorf("allowed callback showed an unexpected alert: %v", call.form)
	}
}

func assertButtonFlowEdit(t *testing.T, call flowBotCall, messageID int, wantText string, wantButtons ...string) {
	t.Helper()
	assertFlowCall(t, call, "editMessageText", "")
	if call.form.Get("message_id") != strconv.Itoa(messageID) || call.form.Get("parse_mode") != "HTML" ||
		!strings.Contains(call.form.Get("text"), wantText) {
		t.Errorf("edit of message %d missing HTML result %q: %v", messageID, wantText, call.form)
	}
	var markup models.InlineKeyboardMarkup
	checkFlow(t, json.Unmarshal([]byte(call.form.Get("reply_markup")), &markup))
	var got []string
	for _, row := range markup.InlineKeyboard {
		for _, button := range row {
			got = append(got, button.CallbackData)
			if button.CallbackData == "close" && button.Text != "好" || button.CallbackData == "unban:72" && button.Text != "移出黑名单" {
				t.Errorf("unexpected button label: %+v", button)
			}
		}
	}
	if !slices.Equal(got, wantButtons) {
		t.Errorf("edit keyboard = %v, want %v", got, wantButtons)
	}
}

func assertButtonFlowDelete(t *testing.T, call flowBotCall, messageID int) {
	t.Helper()
	assertFlowCall(t, call, "deleteMessage", "")
	if call.form.Get("message_id") != strconv.Itoa(messageID) {
		t.Errorf("deleted message = %q, want %d", call.form.Get("message_id"), messageID)
	}
}

type buttonFlowNoWrites struct {
	flowListStub
	t *testing.T
}

func (l *buttonFlowNoWrites) Add(context.Context, peerlist.Kind, int64, int64, func() bool) error {
	l.t.Error("invalid button target was added to a list")
	return nil
}

func (l *buttonFlowNoWrites) Remove(context.Context, peerlist.Kind, int64, int64, func() bool) (bool, error) {
	l.t.Error("invalid button target was removed from a list")
	return false, nil
}

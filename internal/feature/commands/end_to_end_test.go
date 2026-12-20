package commands_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-telegram/bot/models"

	"github.com/INKCR0W/yabot/internal/platform/store/storetest"
	"github.com/INKCR0W/yabot/internal/tenant/settings"
)

func TestEndToEndChatMessagesDoNotDelayJoinRequests(t *testing.T) {
	dir := storetest.TempDir(t)
	synctest.Test(t, func(t *testing.T) {
		h := startE2E(t, dir, e2eGroup)
		const query = "chat-and-join"
		received := h.feed(
			h.message(e2eGroup, 10, e2eUser(e2eMember), "hello everyone", ""),
			h.joinRequest(e2eGroup, 300, query),
		)
		present := h.tg.take(t, "sendChatJoinRequestWebApp", "chat_join_request_query_id", query)
		if got := present.form.Get("web_app_url"); got != e2eBaseURL+"v/" {
			t.Errorf("verification page = %q", got)
		}
		if waited := present.at.Sub(received); waited > 8*time.Second {
			t.Errorf("join request was presented after %v, want within the 8s budget", waited)
		}
		h.tg.idle(t)
		if got := h.counter("yabot_dispatch_unrouted_total"); got != 1 {
			t.Errorf("unrouted updates = %d, want 1", got)
		}
		if got := h.commandTotal(); got != 0 {
			t.Errorf("command outcomes = %d, want none", got)
		}
		if logs := h.logs.take(); len(logs) != 0 {
			t.Errorf("logs = %q, want none", logs)
		}
	})
}

func TestEndToEndBannedUserIsDeclinedOnNextJoinRequest(t *testing.T) {
	dir := storetest.TempDir(t)
	synctest.Test(t, func(t *testing.T) {
		h := startE2E(t, dir, e2eGroup)
		const target int64 = 72
		replied := fmt.Sprintf(`,"reply_to_message":{"message_id":90,"date":%d,"chat":%s,"from":%s,"text":"spam"}`,
			time.Now().Unix(), e2eChat(e2eGroup), e2eUser(target))
		h.feed(h.message(e2eGroup, 101, e2eUser(e2eOwner), "/ban", replied))
		h.tg.take(t, "getChatMember", "chat_id", "-1001", "user_id", "41")
		h.tg.take(t, "getChatMember", "chat_id", "-1001", "user_id", "72")
		h.tg.take(t, "unbanChatMember", "chat_id", "-1001", "user_id", "72")
		reply := h.tg.take(t, "sendMessage", "chat_id", "-1001")
		assertE2EReplyTo(t, reply, 101)
		assertE2EButtons(t, reply, "unban:72", "移出黑名单", "close", "好")
		h.tg.idle(t)
		h.assertBlacklist(e2eGroup, target, true)

		const query = "after-ban"
		h.feed(h.joinRequest(e2eGroup, target, query))
		h.tg.take(t, "answerChatJoinRequestQuery", "chat_join_request_query_id", query, "result", "decline")
		h.tg.idle(t)
		var result, reason string
		checkFlow(t, h.db.Read().QueryRowContext(t.Context(),
			`SELECT result, reason FROM guard_history WHERE chat_id = ? AND user_id = ?`, e2eGroup, target).Scan(&result, &reason))
		if result != "declined" || reason != "blacklisted" {
			t.Errorf("history = %s/%s, want declined/blacklisted", result, reason)
		}
	})
}

func TestEndToEndAnonymousBanNeedsConfirmationByAnAdmin(t *testing.T) {
	dir := storetest.TempDir(t)
	synctest.Test(t, func(t *testing.T) {
		h := startE2E(t, dir, e2eGroup)
		h.feed(h.message(e2eGroup, 101, e2eUser(e2eAnonymous), "/ban 123", `,"sender_chat":`+e2eChat(e2eGroup)))
		confirm := h.tg.take(t, "sendMessage", "chat_id", "-1001")
		assertE2EReplyTo(t, confirm, 101)
		assertE2EButtons(t, confirm, "ban:123", "", "close", "")
		h.tg.idle(t)
		h.assertBlacklist(e2eGroup, 123, false)

		h.feed(h.button(e2eGroup, e2eMember, "member-click", "ban:123"))
		h.tg.take(t, "getChatMember", "chat_id", "-1001", "user_id", "45")
		denied := h.tg.take(t, "answerCallbackQuery", "callback_query_id", "member-click", "show_alert", "true")
		if !strings.Contains(denied.form.Get("text"), "没有权限") {
			t.Errorf("denial text = %q", denied.form.Get("text"))
		}
		h.tg.idle(t)
		h.assertBlacklist(e2eGroup, 123, false)

		h.feed(h.button(e2eGroup, e2eAdmin, "admin-confirm", "ban:123"))
		h.tg.take(t, "getChatMember", "chat_id", "-1001", "user_id", "42")
		assertE2EAnswered(t, h.tg.take(t, "answerCallbackQuery", "callback_query_id", "admin-confirm"))
		h.tg.take(t, "getChatMember", "chat_id", "-1001", "user_id", "123")
		h.tg.take(t, "unbanChatMember", "chat_id", "-1001", "user_id", "123")
		result := h.tg.take(t, "editMessageText", "chat_id", "-1001", "message_id", strconv.Itoa(e2eMessageID))
		assertE2EButtons(t, result, "unban:123", "移出黑名单", "close", "好")
		h.tg.idle(t)
		h.assertBlacklist(e2eGroup, 123, true)

		h.feed(h.button(e2eGroup, e2eAdmin, "admin-undo", "unban:123"))
		h.tg.take(t, "getChatMember", "chat_id", "-1001", "user_id", "42")
		assertE2EAnswered(t, h.tg.take(t, "answerCallbackQuery", "callback_query_id", "admin-undo"))
		undone := h.tg.take(t, "editMessageText", "chat_id", "-1001", "message_id", strconv.Itoa(e2eMessageID))
		assertE2EButtons(t, undone, "close", "好")
		h.tg.idle(t)
		h.assertBlacklist(e2eGroup, 123, false)

		h.feed(h.button(e2eGroup, e2eAdmin, "admin-close", "close"))
		h.tg.take(t, "getChatMember", "chat_id", "-1001", "user_id", "42")
		assertE2EAnswered(t, h.tg.take(t, "answerCallbackQuery", "callback_query_id", "admin-close"))
		h.tg.take(t, "deleteMessage", "chat_id", "-1001", "message_id", strconv.Itoa(e2eMessageID))
		h.tg.idle(t)
	})
}

func assertE2EReplyTo(t *testing.T, call e2eCall, messageID int) {
	t.Helper()
	var reply models.ReplyParameters
	checkFlow(t, json.Unmarshal([]byte(call.form.Get("reply_parameters")), &reply))
	if reply.MessageID != messageID || call.form.Get("disable_notification") != "true" {
		t.Errorf("reply is not a silent reply to message %d: %v", messageID, call.form)
	}
}

// assertE2EButtons compares callback data and labels in order; an empty label is not checked.
func assertE2EButtons(t *testing.T, call e2eCall, want ...string) {
	t.Helper()
	var markup models.InlineKeyboardMarkup
	checkFlow(t, json.Unmarshal([]byte(call.form.Get("reply_markup")), &markup))
	var got []string
	for _, row := range markup.InlineKeyboard {
		for _, button := range row {
			got = append(got, button.CallbackData, button.Text)
		}
	}
	if len(got) != len(want) {
		t.Fatalf("buttons = %q, want %q", got, want)
	}
	for i := range want {
		if want[i] != "" && got[i] != want[i] {
			t.Errorf("buttons = %q, want %q", got, want)
			return
		}
	}
}

func assertE2EAnswered(t *testing.T, call e2eCall) {
	t.Helper()
	if call.form.Get("show_alert") == "true" || call.form.Get("text") != "" {
		t.Errorf("allowed click showed an alert: %v", call.form)
	}
}

func TestEndToEndBannedChatIsLeftAgainOnRejoin(t *testing.T) {
	dir := storetest.TempDir(t)
	synctest.Test(t, func(t *testing.T) {
		h := startE2E(t, dir, e2eOtherGroup)
		const chat = "-1002"
		blacklisted := "/api/v1/maintainer/blacklist/" + chat
		h.assertResponse(h.request(http.MethodPut, blacklisted, e2eMaintainer, "", nil), http.StatusOK, `{"ok":true}`)
		if !h.lists.Banned(e2eOtherGroup) {
			t.Error("chat is not banned after the maintainer request")
		}
		h.tg.take(t, "leaveChat", "chat_id", chat)
		h.tg.idle(t)
		h.feed(h.membership(e2eOtherGroup, e2eBotID, "administrator", "left"))
		h.tg.idle(t)

		h.feed(h.membership(e2eOtherGroup, e2eOwner, "left", "administrator"))
		h.tg.take(t, "leaveChat", "chat_id", chat)
		assertE2EOnly(t, h.tg.settle(), chat, "getChat", "getChatMember", "getChatAdministrators", "leaveChat")
		h.feed(h.membership(e2eOtherGroup, e2eBotID, "administrator", "left"))
		h.tg.idle(t)

		h.assertResponse(h.request(http.MethodDelete, blacklisted, e2eMaintainer, "", nil), http.StatusOK, `{"ok":true}`)
		if h.lists.Banned(e2eOtherGroup) {
			t.Error("chat is still banned after the maintainer removed it")
		}
		h.feed(h.membership(e2eOtherGroup, e2eOwner, "left", "administrator"))
		h.tg.take(t, "getChat", "chat_id", chat)
		h.tg.take(t, "getChatMember", "chat_id", chat, "user_id", strconv.FormatInt(e2eBotID, 10))
		h.tg.take(t, "getChatAdministrators", "chat_id", chat)
		h.tg.take(t, "sendMessage", "chat_id", chat)
		h.tg.idle(t)
	})
}

func TestEndToEndVerifierOutageAlertsAndRecovery(t *testing.T) {
	dir := storetest.TempDir(t)
	synctest.Test(t, func(t *testing.T) {
		h := startE2E(t, dir, e2eGroup)
		channel := strconv.FormatInt(e2eChannel, 10)
		h.assertResponse(h.request(http.MethodPut, "/api/v1/maintainer/alerts", e2eMaintainer,
			fmt.Sprintf(`{"maintainers":true,"status_channel":%q}`, channel), nil), http.StatusOK,
			`{"etag":"\"true:-1009\"","maintainers":true,"status_channel":{"id":-1009,"title":""}}`)
		h.tg.take(t, "getChat", "chat_id", channel)
		h.tg.take(t, "getChatMember", "chat_id", channel, "user_id", strconv.FormatInt(e2eBotID, 10))
		h.tg.idle(t)
		h.patchGuard(`{"max_attempts":1,"on_client_fail":"queue"}`)

		maintainer := strconv.FormatInt(e2eMaintainer, 10)
		h.site.set(true)
		var failing, posted e2eCall
		// The second failure is past the minute but below the count; the third meets both.
		for i, wait := range []time.Duration{0, 61 * time.Second, 30 * time.Second, 4 * time.Minute} {
			time.Sleep(wait)
			h.verify(int64(300+i), "queue", `{"result":"queued"}`)
			switch i {
			case 2:
				failing = h.tg.take(t, "sendMessage", "chat_id", maintainer)
			case 3:
				posted = h.tg.take(t, "sendMessage", "chat_id", channel)
			}
			h.tg.idle(t)
		}
		for _, alert := range []e2eCall{failing, posted} {
			if text := alert.form.Get("text"); !strings.Contains(text, "turnstile verification service is failing") {
				t.Errorf("outage alert = %q", text)
			}
		}

		time.Sleep(30 * time.Second)
		h.site.set(false)
		h.verify(310, "approve", `{"result":"approved"}`)
		for _, target := range []string{maintainer, channel} {
			recovered := h.tg.take(t, "sendMessage", "chat_id", target)
			if text := recovered.form.Get("text"); !strings.Contains(text, "has recovered") || recovered.seq < posted.seq {
				t.Errorf("recovery #%d to %s = %q, want after the outage alerts", recovered.seq, target, text)
			}
		}
		h.tg.idle(t)
		if failing.seq > posted.seq {
			t.Error("status channel was told before the maintainer")
		}
	})
}

// verify runs one join request through presentation, the page and a single check.
func (h *e2e) verify(user int64, answer, response string) {
	h.t.Helper()
	query := fmt.Sprintf("query-%d", user)
	h.feed(h.joinRequest(e2eGroup, user, query))
	h.tg.take(h.t, "sendChatJoinRequestWebApp", "chat_join_request_query_id", query)
	opened := h.guardRequest("open", e2eGroup, user, query, `{}`)
	var page struct {
		Challenge struct {
			Public struct {
				CData string `json:"cdata"`
			} `json:"public"`
		} `json:"challenge"`
	}
	if err := json.Unmarshal(opened.Body.Bytes(), &page); err != nil || opened.Code != http.StatusOK || page.Challenge.Public.CData == "" {
		h.t.Fatalf("open = %d %s", opened.Code, opened.Body)
	}
	submitted := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		submitted <- h.guardRequest("submit", e2eGroup, user, query,
			fmt.Sprintf(`{"attempt":1,"payload":{"token":%q}}`, page.Challenge.Public.CData))
	}()
	h.tg.take(h.t, "answerChatJoinRequestQuery", "chat_join_request_query_id", query, "result", answer)
	h.assertResponse(takeFlow(h.t, submitted), http.StatusOK, response)
}

func (h *e2e) patchGuard(patch string) {
	h.t.Helper()
	var values map[string]json.RawMessage
	checkFlow(h.t, json.Unmarshal([]byte(patch), &values))
	for _, spec := range h.registry.Render(e2eGroup, "en").Specs {
		if spec.Feature == "guard" {
			_, err := h.registry.Patch(h.t.Context(), spec.Feature, e2eGroup, settings.Actor{}, values, spec.ETag,
				func() bool { return true })
			checkFlow(h.t, err)
			return
		}
	}
	h.t.Fatal("guard settings are unavailable")
}

// assertE2EOnly checks that the remaining requests all went to chat and used the given methods.
func assertE2EOnly(t *testing.T, calls []e2eCall, chat string, methods ...string) {
	t.Helper()
	for _, call := range calls {
		if call.form.Get("chat_id") != chat || !slices.Contains(methods, call.method) {
			t.Errorf("unexpected Bot API request %v", call)
		}
	}
}

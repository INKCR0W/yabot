package guard

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"

	"github.com/a0love/yabot/internal/platform/dispatch"
	"github.com/a0love/yabot/internal/platform/sender"
	"github.com/a0love/yabot/internal/platform/telegram"
	"github.com/a0love/yabot/internal/tenant/chats"
	"github.com/a0love/yabot/internal/tenant/contract"
	"github.com/a0love/yabot/internal/tenant/notify"
	"github.com/a0love/yabot/internal/verifier"
)

const privateTitle = "<ops> & team"

type privateChats struct {
	flowChatView
	unassigned *atomic.Bool
}

func (c privateChats) State(chat int64) (chats.ChatSnapshot, bool) {
	return chats.ChatSnapshot{ChatID: chat, State: chats.Active, Title: privateTitle, OwnerID: 41, GuardKnown: true, GuardAssigned: !c.unassigned.Load()}, true
}

type privateRuntime struct {
	*runtimeHarness
	db         *recoverMatrixStore
	notices    chan notify.Notice
	unassigned atomic.Bool
}

func newPrivateRuntime(t *testing.T, configure func(*Deps)) *privateRuntime {
	t.Helper()
	p := &privateRuntime{db: newRecoverMatrixStore(t), notices: make(chan notify.Notice, 8)}
	p.runtimeHarness = newRuntime(t, func(d *Deps, _ *dispatch.Deps) {
		d.Store = p.db
		d.Chats = privateChats{unassigned: &p.unassigned}
		d.Verifiers = guardVerifierRegistry(t, apiVerifier{})
		d.Notifier = noticeSink(func(n notify.Notice) { p.notices <- n })
		if configure != nil {
			configure(d)
		}
	})
	return p
}

// apply delivers a join request without a query, received age after Telegram dated it.
func (p *privateRuntime) apply(user, update int64, age time.Duration, lang string) dispatch.Receipt {
	now := p.clock.Now()
	return p.router.Accept(&models.Update{ID: update, ChatJoinRequest: &models.ChatJoinRequest{
		Chat: models.Chat{ID: apiChat}, From: models.User{ID: user, LanguageCode: lang}, UserChatID: user,
		Date: int(now.Add(-age).Unix()),
	}}, now)
}

func (p *privateRuntime) request(endpoint string, user int64, body string) *httptest.ResponseRecorder {
	ctx, cancel := context.WithTimeout(p.t.Context(), runtimeWait)
	defer cancel()
	return p.guardRequestFor(ctx, endpoint, 0, user, "", p.clock.Now(), body)
}

func (p *privateRuntime) startRequest(endpoint string, user int64, body string) <-chan *httptest.ResponseRecorder {
	out := make(chan *httptest.ResponseRecorder, 1)
	go func() { out <- p.request(endpoint, user, body) }()
	return out
}

// history returns the record written last.
func (p *privateRuntime) history(t *testing.T) (result Result, reason Reason, mode string) {
	t.Helper()
	err := p.db.Read().QueryRowContext(t.Context(), `SELECT result, reason, mode FROM guard_history ORDER BY id DESC LIMIT 1`).Scan(&result, &reason, &mode)
	if err != nil {
		t.Fatal(err)
	}
	return result, reason, mode
}

func (p *privateRuntime) assertQuotaFree(t *testing.T) {
	t.Helper()
	p.g.quota.mu.Lock()
	total, chat := p.g.quota.total, p.g.quota.chats[apiChat]
	p.g.quota.mu.Unlock()
	if total != 0 || chat != 0 {
		t.Fatalf("session quota after closure = %d total, %d in chat", total, chat)
	}
}

// presentPrivate delivers the verification message for update 1 and returns its ticket.
func (p *privateRuntime) presentPrivate(t *testing.T) string {
	t.Helper()
	receipt := p.apply(apiUser, 1, time.Second, "")
	p.db.awaitCommit(t)
	assertApplicationsAck(t, receipt)
	p0 := p.send()
	ticket := callPrivateMessage(t, p0).ticket
	p0.Done(flowResult(telegram.OK, telegram.ReasonNone))
	p.db.awaitCommit(t)
	return ticket
}

// applyMissed delivers a later request too old to message the applicant, which stays with the administrators.
func (p *privateRuntime) applyMissed(t *testing.T, update int64) {
	t.Helper()
	assertApplicationsAck(t, p.apply(apiUser, update, privateWindow, ""))
	if n := takeRuntime(t, p.notices); n.Kind != noticeBypassed {
		t.Fatalf("notice = %+v, want the bypassed notice", n)
	}
	p.db.awaitCommit(t)
	if result, _, mode := p.history(t); result != ResultMissed || mode != "private" {
		t.Fatalf("history = %s %s, want the missed application", result, mode)
	}
}

type privateMessageCall struct {
	chatID, text, parseMode, button, ticket string
}

// callPrivateMessage runs a private verification request against a fake Telegram and returns what it sent.
func callPrivateMessage(t *testing.T, req sender.Request) privateMessageCall {
	t.Helper()
	if req.Method != sendMessageMethod {
		t.Fatalf("request method = %s, want %s", req.Method, sendMessageMethod)
	}
	var call privateMessageCall
	transport := flowTransport(func(request *http.Request) (*http.Response, error) {
		if err := errors.Join(request.ParseMultipartForm(1<<12), request.Body.Close()); err != nil {
			return nil, err
		}
		if path.Base(request.URL.Path) != "sendMessage" {
			t.Errorf("Telegram call = %s, want sendMessage", request.URL.Path)
		}
		form := request.MultipartForm.Value
		if got := request.Form.Get("link_preview_options"); got != `{"is_disabled":true}` {
			t.Errorf("verification link_preview_options = %q, want previews disabled", got)
		}
		call.chatID, call.text, call.parseMode = form["chat_id"][0], form["text"][0], form["parse_mode"][0]
		var markup models.InlineKeyboardMarkup
		if err := json.Unmarshal([]byte(form["reply_markup"][0]), &markup); err != nil {
			return nil, err
		}
		if len(markup.InlineKeyboard) != 1 || len(markup.InlineKeyboard[0]) != 1 || markup.InlineKeyboard[0][0].WebApp == nil {
			t.Errorf("reply markup = %+v, want one web app button", markup)
		} else {
			button := markup.InlineKeyboard[0][0]
			ticket, ok := strings.CutPrefix(button.WebApp.URL, "https://guard.example/v/?t=")
			if !ok {
				t.Errorf("button URL = %q", button.WebApp.URL)
			}
			call.button, call.ticket = button.Text, ticket
		}
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(
			`{"ok":true,"result":{"message_id":1,"date":1,"chat":{"id":70,"type":"private"}}}`))}, nil
	})
	upstream, err := bot.New("123456:fake", bot.WithSkipGetMe(), bot.WithServerURL("https://telegram.test"),
		bot.WithHTTPClient(runtimeWait, &http.Client{Transport: transport}))
	if err != nil {
		t.Fatal(err)
	}
	if err := req.Do(t.Context(), upstream); err != nil {
		t.Fatal(err)
	}
	return call
}

func ticketBody(ticket string) string { return `{"ticket":"` + ticket + `"}` }

func TestPrivateVerificationApprovesThroughTheLinkedPage(t *testing.T) {
	p := newPrivateRuntime(t, func(d *Deps) {
		d.Verifiers = guardVerifierRegistry(t, apiVerifier{check: func(context.Context, verifier.CheckInput) (verifier.Outcome, error) {
			return verifier.Pass, nil
		}})
	})
	k := keyOf(apiChat, apiUser)
	start := p.clock.Now()
	receipt := p.apply(apiUser, 1, time.Second, "zh-hans")
	p.db.awaitCommit(t)
	assertApplicationsAck(t, receipt)

	p0 := p.send()
	if p0.Class != sender.Deadline || p0.ChatID != apiUser || !p0.Deadline.Equal(start.Add(240*time.Second)) {
		t.Fatalf("private message request = %v chat %d deadline %v", p0.Class, p0.ChatID, p0.Deadline)
	}
	msg := callPrivateMessage(t, p0)
	want := privateMessageCall{chatID: "70", parseMode: "HTML", button: "开始验证", ticket: msg.ticket,
		text: "你正在申请加入 <b>&lt;ops&gt; &amp; team</b>。\n请在 5 分钟内点击下方按钮完成验证，通过后会自动处理。"}
	if msg != want {
		t.Fatalf("private message = %+v, want %+v", msg, want)
	}
	p0.Done(flowResult(telegram.OK, telegram.ReasonNone))
	p.db.awaitCommit(t)
	sessions := readGuardSessions(t, p.db.Store)
	if len(sessions) != 1 || sessions[0].Mode != ModePrivate || sessions[0].UserChatID != apiUser ||
		!strings.HasPrefix(sessions[0].QueryID, privateQueryPrefix) || len(sessions[0].QueryID) != len(privateQueryPrefix)+32 ||
		sessions[0].State != StatePresented {
		t.Fatalf("stored sessions = %+v", sessions)
	}
	if entries, _, err := p.g.Applications(t.Context(), apiChat, contract.ApplicationQuery{Limit: 50}); err != nil || len(entries) != 1 ||
		entries[0].Status != statusVerifying || entries[0].Mode != "private" {
		t.Fatalf("active applications = %+v, %v", entries, err)
	}

	opened := p.request("open", apiUser, ticketBody(msg.ticket))
	p.db.awaitCommit(t)
	assertGuardJSON(t, opened, http.StatusOK, openJSON(StatePresented, "null", privateTitle, 300, 1, 3, guardTestChallengeJSON))

	submitted := p.startRequest("submit", apiUser, `{"attempt":1,"payload":{"token":"t"},"ticket":"`+msg.ticket+`"}`)
	p.db.awaitCommit(t)
	approval := p.send()
	assertFlowRequest(t, approval, "approveChatJoinRequest", sender.Decision, apiChat, time.Time{},
		map[string][]string{"chat_id": {"-109"}, "user_id": {"70"}})
	approval.Done(flowResult(telegram.OK, telegram.ReasonNone))
	p.db.awaitCommit(t)
	assertGuardJSON(t, takeRuntime(t, submitted), http.StatusOK, `{"result":"approved"}`)
	p.flush(k)

	if result, reason, mode := p.history(t); result != ResultApproved || reason != ReasonVerified || mode != "private" {
		t.Fatalf("history = %s %s %s", result, reason, mode)
	}
	if _, err := p.db.Read().ExecContext(t.Context(), `SELECT user_chat_id FROM guard_history`); err == nil {
		t.Fatal("history keeps the applicant's private chat")
	}
	entries, _, err := p.g.Applications(t.Context(), apiChat, contract.ApplicationQuery{Limit: 50})
	if err != nil || len(entries) != 1 || entries[0].Status != "approved" || entries[0].Mode != "private" {
		t.Fatalf("applications = %+v, %v", entries, err)
	}
	// The link keeps working after closure and shows the result.
	assertGuardJSON(t, p.request("open", apiUser, ticketBody(msg.ticket)), http.StatusOK,
		openJSON(StateClosed, `"approved"`, privateTitle, 0, 0, 3, ""))
}

func TestPrivateApplicationOutcomes(t *testing.T) {
	for _, tc := range []struct {
		name      string
		configure func(*Deps)
		setting   [2]string
		age       time.Duration
		busy      bool
		method    string
		result    Result
		reason    Reason
	}{
		{name: "blacklisted applicants are declined without a deadline", age: time.Second,
			configure: func(d *Deps) { d.Blacklisted = func(int64, int64) bool { return true } },
			method:    declineMethod, result: ResultDeclined, reason: ReasonBlacklisted},
		{name: "disabled verification leaves the request without sending anything", age: time.Second,
			setting: [2]string{"enabled", "false"}, result: ResultQueued, reason: ReasonDisabled},
		{name: "a request near the messaging window is missed", age: privateWindow, result: ResultMissed},
		{name: "a busy write is missed", age: time.Second, busy: true, result: ResultMissed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newPrivateRuntime(t, tc.configure)
			if tc.setting[0] != "" {
				patchRuntimeSettings(t, p.runtimeHarness, apiChat, tc.setting[0], tc.setting[1])
			}
			p.db.failFirst.Store(tc.busy)
			receipt := p.apply(apiUser, 1, tc.age, "")
			if tc.result != ResultMissed {
				p.db.awaitCommit(t)
			}
			assertApplicationsAck(t, receipt)
			if tc.method != "" {
				answer := p.send()
				assertFlowRequest(t, answer, tc.method, sender.Decision, apiChat, time.Time{},
					map[string][]string{"chat_id": {"-109"}, "user_id": {"70"}})
				answer.Done(flowResult(telegram.OK, telegram.ReasonNone))
				p.db.awaitCommit(t)
			}
			p.flush(keyOf(apiChat, apiUser))
			assertFlowEmpty(t, p.sends)
			if got := p.metrics.GetOrCreateCounter(metricLabel("yabot_guard_closed_total", "result", string(tc.result))).Get(); got != 1 {
				t.Fatalf("closed %s = %d, want 1", tc.result, got)
			}
			if tc.result == ResultMissed {
				p.db.awaitCommit(t)
				if result, reason, mode := p.history(t); result != ResultMissed || reason != "" || mode != "private" {
					t.Fatalf("history = %s %s %s, want missed", result, reason, mode)
				}
				if n := takeRuntime(t, p.notices); n.Kind != noticeBypassed {
					t.Fatalf("notice = %+v, want the bypassed notice", n)
				}
				return
			}
			assertFlowEmpty(t, p.notices)
			if result, reason, mode := p.history(t); result != tc.result || reason != tc.reason || mode != "private" {
				t.Fatalf("history = %s %s %s", result, reason, mode)
			}
			if got := readGuardSessions(t, p.db.Store); len(got) != 0 {
				t.Fatalf("sessions after closure = %+v", got)
			}
			if got := p.metrics.GetOrCreateGauge("yabot_guard_sessions_active", nil).Get(); got != 0 {
				t.Fatalf("active sessions = %v", got)
			}
			p.assertQuotaFree(t)
		})
	}
}

func TestPrivateApplicationUsesTheLongerMessagingWindow(t *testing.T) {
	p := newPrivateRuntime(t, nil)
	start := p.clock.Now()
	receipt := p.apply(apiUser, 1, 100*time.Second, "")
	p.db.awaitCommit(t)
	assertApplicationsAck(t, receipt)
	p0 := p.send()
	if !p0.Deadline.Equal(start.Add(privateWindow - 100*time.Second)) {
		t.Fatalf("private message deadline = %v, want %v", p0.Deadline, start.Add(170*time.Second))
	}
	p0.Done(runtimeShutdownResult())
}

func TestPrivateUserDecisionsKeepTheDisplayDelayAndQueueWithoutRequests(t *testing.T) {
	for _, onFail := range []string{"decline", "queue"} {
		t.Run(onFail, func(t *testing.T) {
			p := newPrivateRuntime(t, func(d *Deps) {
				d.Verifiers = guardVerifierRegistry(t, apiVerifier{check: func(context.Context, verifier.CheckInput) (verifier.Outcome, error) {
					return verifier.Fail, nil
				}})
			})
			patchRuntimeSettings(t, p.runtimeHarness, apiChat, "on_fail", `"`+onFail+`"`)
			receipt := p.apply(apiUser, 1, time.Second, "")
			p.db.awaitCommit(t)
			assertApplicationsAck(t, receipt)
			p0 := p.send()
			ticket := callPrivateMessage(t, p0).ticket
			p0.Done(flowResult(telegram.OK, telegram.ReasonNone))
			p.db.awaitCommit(t)

			submitted := p.startRequest("submit", apiUser, `{"attempt":1,"payload":{},"ticket":"`+ticket+`"}`)
			p.db.awaitCommit(t)
			assertGuardJSON(t, takeRuntime(t, submitted), http.StatusOK, `{"result":"`+map[string]string{"decline": "declined", "queue": "queued"}[onFail]+`"}`)
			if onFail == "queue" {
				p.flush(keyOf(apiChat, apiUser))
				assertFlowEmpty(t, p.sends)
				if result, _, _ := p.history(t); result != ResultQueued {
					t.Fatalf("history result = %s, want queued", result)
				}
				return
			}
			passDisplayDelay(t, p.runtimeHarness)
			decline := p.send()
			assertFlowRequest(t, decline, declineMethod, sender.Decision, apiChat, time.Time{},
				map[string][]string{"chat_id": {"-109"}, "user_id": {"70"}})
			decline.Done(flowResult(telegram.OK, telegram.ReasonNone))
			p.db.awaitCommit(t)
			if result, reason, _ := p.history(t); result != ResultDeclined || reason != ReasonVerifyFailed {
				t.Fatalf("history = %s %s", result, reason)
			}
		})
	}
}

func TestPrivateMessageFailures(t *testing.T) {
	for _, tc := range []struct {
		name      string
		outcome   sender.Result
		presented bool
	}{
		{"blocked bot", flowResult(telegram.Forbidden, telegram.BotBlocked), false},
		{"unknown chat", flowResult(telegram.Done, telegram.ChatGone), false},
		{"blocked after an ambiguous attempt", sender.Result{Outcome: telegram.Outcome{Class: telegram.Forbidden}, Ambiguous: true}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newPrivateRuntime(t, nil)
			receipt := p.apply(apiUser, 1, time.Second, "")
			p.db.awaitCommit(t)
			assertApplicationsAck(t, receipt)
			p.send().Done(tc.outcome)
			p.db.awaitCommit(t)
			p.flush(keyOf(apiChat, apiUser))
			assertFlowEmpty(t, p.reports)
			if tc.presented {
				if got := readGuardSessions(t, p.db.Store); len(got) != 1 || got[0].State != StatePresented || !got[0].P0Ambiguous {
					t.Fatalf("sessions = %+v, want an ambiguous presented session", got)
				}
				assertFlowEmpty(t, p.notices)
				return
			}
			if result, _, mode := p.history(t); result != ResultMissed || mode != "private" {
				t.Fatalf("history = %s %s, want a missed private application", result, mode)
			}
			if n := takeRuntime(t, p.notices); n.Kind != noticeBypassed || !strings.Contains(n.Text, "could not verify the applicants in a private chat") {
				t.Fatalf("notice = %+v, want the bypassed notice", n)
			}
		})
	}
}

func TestPrivateTicketOpensOnlyTheApplicantsSession(t *testing.T) {
	p := newPrivateRuntime(t, nil)
	receipt := p.apply(apiUser, 1, time.Second, "")
	p.db.awaitCommit(t)
	assertApplicationsAck(t, receipt)
	p0 := p.send()
	ticket := callPrivateMessage(t, p0).ticket
	p0.Done(flowResult(telegram.OK, telegram.ReasonNone))
	p.db.awaitCommit(t)
	query := readGuardSessions(t, p.db.Store)[0].QueryID

	encoded, signature, _ := strings.Cut(ticket, ".")
	flipped := []byte(signature)
	flipped[0] ^= 1
	for name, body := range map[string]string{
		"missing ticket":   `{}`,
		"forged signature": ticketBody(encoded + "." + string(flipped)),
		"unsigned ticket":  ticketBody(encoded),
		"other chat":       ticketBody(p.g.ticket(apiChat-1, apiUser, query)),
	} {
		if response := p.request("open", apiUser, body); response.Code != http.StatusNotFound {
			t.Errorf("%s: open = %d %s, want 404", name, response.Code, response.Body)
		}
	}
	if chat, got, ok := p.g.openTicket(ticket, apiUser); !ok || chat != apiChat || got != query {
		t.Errorf("applicant's ticket = %d %q %t, want the session", chat, got, ok)
	}
	if _, _, ok := p.g.openTicket(ticket, apiUser+1); ok {
		t.Error("another user opened the applicant's ticket")
	}
	if _, _, ok := p.g.openTicket(p.g.ticket(apiChat, apiUser, "join-query"), apiUser); ok {
		t.Error("a ticket opened a non-private query")
	}
	ctx, cancel := context.WithTimeout(t.Context(), runtimeWait)
	defer cancel()
	// A join request launch names its own session and ignores any ticket.
	if response := p.guardRequestFor(ctx, "open", apiChat, apiUser, "join-query", p.clock.Now(), ticketBody(ticket)); response.Code != http.StatusNotFound {
		t.Errorf("query launch with a ticket = %d, want 404", response.Code)
	}
	assertFlowEmpty(t, p.db.commits)
	opened := p.request("open", apiUser, ticketBody(ticket))
	p.db.awaitCommit(t)
	if opened.Code != http.StatusOK {
		t.Fatalf("applicant open = %d %s", opened.Code, opened.Body)
	}
}

func TestPrivateMessageUsesTheApplicantsLanguage(t *testing.T) {
	for _, tc := range []struct{ preference, telegram, text, button string }{
		{"en", "zh-hans", "You requested to join <b>&lt;ops&gt; &amp; team</b>.\nTap the button below within 5 min", "Verify"},
		{"", "zh-hans", "你正在申请加入", "开始验证"},
		{"", "", "You requested to join", "Verify"},
	} {
		t.Run(tc.preference+"/"+tc.telegram, func(t *testing.T) {
			p := newPrivateRuntime(t, func(d *Deps) {
				d.UserLanguage = func(user int64) string {
					if user == apiUser {
						return tc.preference
					}
					return "zh-hans"
				}
			})
			receipt := p.apply(apiUser, 1, time.Second, tc.telegram)
			p.db.awaitCommit(t)
			assertApplicationsAck(t, receipt)
			p0 := p.send()
			msg := callPrivateMessage(t, p0)
			p0.Done(runtimeShutdownResult())
			if !strings.HasPrefix(msg.text, tc.text) || msg.button != tc.button {
				t.Fatalf("message = %q button %q, want %q and %q", msg.text, msg.button, tc.text, tc.button)
			}
		})
	}
}

func TestPrivateSessionsRecover(t *testing.T) {
	p := newPrivateRuntime(t, nil)
	now := p.clock.Now()
	presenting := recoverMatrixSession(now, StatePresenting)
	presenting.Mode, presenting.UserChatID, presenting.QueryID = ModePrivate, 23, "pm_presenting"
	presenting.PresentBy = now.Add(time.Minute)
	declining := recoverMatrixSession(now, StateDeciding)
	declining.User, declining.Mode, declining.UserChatID, declining.QueryID = 24, ModePrivate, 24, "pm_declining"
	declining.Decision, declining.Reason, declining.DecidingSince = DecisionDecline, ReasonBlacklisted, now.Add(-time.Minute)
	declining.PresentBy = now.Add(-time.Second)
	writeGuardOp(t, p.db.Store, newSessionWrites(p.db.Store).upsertOp(presenting))
	writeGuardOp(t, p.db.Store, newSessionWrites(p.db.Store).upsertOp(declining))
	startGuardForTest(t, p.runtimeHarness)

	sent := map[string]sender.Request{}
	for range 2 {
		req := p.send()
		sent[req.Method] = req
	}
	resend := sent[sendMessageMethod]
	if resend.ChatID != 23 || resend.Class != sender.Deadline || !resend.Deadline.Equal(presenting.PresentBy) {
		t.Fatalf("recovered private message = %+v", resend)
	}
	if msg := callPrivateMessage(t, resend); msg.chatID != "23" || msg.ticket != p.g.ticket(presenting.Chat, presenting.User, presenting.QueryID) {
		t.Fatalf("recovered message = %+v", msg)
	}
	resend.Done(runtimeShutdownResult())
	decline := sent[declineMethod]
	assertFlowRequest(t, decline, declineMethod, sender.Decision, declining.Chat, time.Time{},
		map[string][]string{"chat_id": {"-101"}, "user_id": {"24"}})
	decline.Done(flowResult(telegram.OK, telegram.ReasonNone))
	p.db.awaitCommit(t)
	if result, reason, mode := p.history(t); result != ResultDeclined || reason != ReasonBlacklisted || mode != "private" {
		t.Fatalf("history = %s %s %s", result, reason, mode)
	}
}

func TestPrivateApplicationSupersedesAnActiveSession(t *testing.T) {
	p := newPrivateRuntime(t, nil)
	patchRuntimeSettings(t, p.runtimeHarness, apiChat, "enabled", "false")
	first := p.accept(apiChat, apiUser, 1, apiQuery)
	p.db.awaitCommit(t)
	assertApplicationsAck(t, first)
	answer := p.send()
	p.clock.Advance(5 * time.Second)
	k := keyOf(apiChat, apiUser)
	// The newer application waits in the mailbox, so it is handled later than it was received.
	p.onShard(k, func(sh *dispatch.Shard) { sh.Hold(k) })
	second := p.apply(apiUser, 2, 0, "")
	p.clock.Advance(250 * time.Millisecond)
	supersededAt := p.clock.Now().UnixMilli()
	p.onShard(k, func(sh *dispatch.Shard) { sh.Release(k) })
	p.db.awaitCommit(t)
	assertApplicationsAck(t, second)
	for _, s := range readGuardSessions(t, p.db.Store) {
		if s.Chat == apiChat && s.User == apiUser {
			t.Errorf("active session row left after the superseding close: %+v", s)
		}
	}
	answer.Done(flowResult(telegram.OK, telegram.ReasonNone))
	p.flush(k)
	assertFlowEmpty(t, p.sends)

	rows, err := p.db.Read().QueryContext(t.Context(), `SELECT result, mode, closed_at FROM guard_history ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var got []string
	for rows.Next() {
		var result, mode string
		var closedAt int64
		if err := rows.Scan(&result, &mode, &closedAt); err != nil {
			t.Fatal(err)
		}
		got = append(got, result+"/"+mode)
		if closedAt != supersededAt {
			t.Errorf("%s/%s closed_at = %d, want %d", result, mode, closedAt, supersededAt)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if strings.Join(got, ",") != "superseded/query,queued/private" {
		t.Fatalf("history = %v", got)
	}
	today := p.clock.Now().Unix() / 86400
	checkDaily(t, p.db.Store, dailyRow{apiChat, today, 0, 0, 1})
	if active := p.metrics.GetOrCreateGauge("yabot_guard_sessions_active", nil).Get(); active != 0 {
		t.Fatalf("active sessions = %v", active)
	}
}

func TestPrivateDecisionLeavesALaterApplicationAlone(t *testing.T) {
	p := newPrivateRuntime(t, nil)
	k := keyOf(apiChat, apiUser)
	first := p.apply(apiUser, 1, time.Second, "")
	p.db.awaitCommit(t)
	assertApplicationsAck(t, first)
	p.send().Done(flowResult(telegram.OK, telegram.ReasonNone))
	p.db.awaitCommit(t)
	deadline := p.clock.Now().Add(5 * time.Minute)

	// The later request arrives too late to message the applicant and stays with the administrators.
	p.applyMissed(t, 2)
	advanceFlowTimer(t, p.runtimeHarness, deadline)
	p.db.awaitCommit(t)
	p.db.awaitCommit(t)
	p.flush(k)
	assertFlowEmpty(t, p.sends)
	if result, reason, mode := p.history(t); result != ResultSuperseded || reason != ReasonTimeout || mode != "private" {
		t.Fatalf("history = %s %s %s", result, reason, mode)
	}
	if got := readGuardSessions(t, p.db.Store); len(got) != 0 {
		t.Fatalf("sessions = %+v", got)
	}
}

func TestQuerySessionsDoNotKeepThePrivateChat(t *testing.T) {
	p := newPrivateRuntime(t, nil)
	now := p.clock.Now()
	receipt := p.router.Accept(&models.Update{ID: 1, ChatJoinRequest: &models.ChatJoinRequest{
		Chat: models.Chat{ID: apiChat}, From: models.User{ID: apiUser}, UserChatID: apiUser, QueryID: apiQuery, Date: int(now.Unix()),
	}}, now)
	p.db.awaitCommit(t)
	assertApplicationsAck(t, receipt)
	p.send().Done(runtimeShutdownResult())
	if got := readGuardSessions(t, p.db.Store); len(got) != 1 || got[0].Mode != ModeQuery || got[0].UserChatID != 0 {
		t.Fatalf("sessions = %+v, want a query session without the private chat", got)
	}
}

func TestPrivateTimeoutQueuesWithoutRequests(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	s := Session{Chat: apiChat, User: apiUser, QueryID: "pm_q", Mode: ModePrivate, UserChatID: apiUser,
		State: StatePresented, ReqDate: now.Unix(), UpdateID: 1, RecvAt: now, Deadline: now, Seq: 2}
	next, effects := step(s, event{Kind: eventExpire, QueryID: s.QueryID, For: s.Deadline}, now,
		policy{Timeout: time.Minute, MaxAttempts: 3, OnTimeout: DecisionQueue})
	if next.State != StateClosed || next.Result != ResultQueued || next.Decision != DecisionQueue || next.Reason != ReasonTimeout {
		t.Fatalf("session = %+v, want closed as queued after the timeout", next)
	}
	for _, e := range effects {
		if e.Send != nil || e.ScheduleAt != nil {
			t.Fatalf("effects = %+v, want no request", effects)
		}
	}
}

func TestPrivateDecisionRetriesWhenTheSenderCannotDeliver(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	s := Session{Chat: apiChat, User: apiUser, QueryID: "pm_d", Mode: ModePrivate, UserChatID: apiUser,
		State: StateDeciding, ReqDate: now.Unix(), UpdateID: 1, RecvAt: now, PresentBy: now.Add(-time.Second),
		Decision: DecisionDecline, Reason: ReasonBlacklisted, DecidingSince: now, Seq: 2}
	for name, result := range map[string]sender.Result{
		"retry": flowResult(telegram.Retry, telegram.ReasonNone),
		"busy":  sender.RejectedResult(sender.ErrBusy),
	} {
		next, effects := step(s, event{Kind: eventFallbackResult, QueryID: s.QueryID, Seq: s.Seq, SendResult: result}, now, policy{})
		retry := scheduleAtEffect{Kind: eventResend, At: now.Add(decisionRetryDelay), QueryID: s.QueryID, Seq: s.Seq}
		if next != s || len(effects) == 0 || effects[0].ScheduleAt == nil || *effects[0].ScheduleAt != retry {
			t.Fatalf("%s: session %+v effects %+v, want a retry in 30 seconds", name, next, effects)
		}
	}
}

func TestPrivateBlacklistDeclineIsSentAgainAfterTheSenderCannotDeliver(t *testing.T) {
	for name, result := range map[string]sender.Result{
		"retry": flowResult(telegram.Retry, telegram.ReasonNone),
		"busy":  sender.RejectedResult(sender.ErrBusy),
	} {
		t.Run(name, func(t *testing.T) {
			p := newPrivateRuntime(t, func(d *Deps) { d.Blacklisted = func(int64, int64) bool { return true } })
			resend := p.clock.Now().Add(decisionRetryDelay)
			receipt := p.apply(apiUser, 1, time.Second, "")
			p.db.awaitCommit(t)
			assertApplicationsAck(t, receipt)
			fields := map[string][]string{"chat_id": {"-109"}, "user_id": {"70"}}
			first := p.send()
			assertFlowRequest(t, first, declineMethod, sender.Decision, apiChat, time.Time{}, fields)
			first.Done(result)

			advanceFlowTimer(t, p.runtimeHarness, resend)
			again := p.send()
			assertFlowRequest(t, again, declineMethod, sender.Decision, apiChat, time.Time{}, fields)
			again.Done(flowResult(telegram.OK, telegram.ReasonNone))
			p.db.awaitCommit(t)
			p.flush(keyOf(apiChat, apiUser))
			assertFlowEmpty(t, p.sends)
			if result, reason, mode := p.history(t); result != ResultDeclined || reason != ReasonBlacklisted || mode != "private" {
				t.Fatalf("history = %s %s %s, want declined private", result, reason, mode)
			}
			p.assertQuotaFree(t)
		})
	}
}

func TestPrivateApplicationForARemovedChatOnlyReportsIt(t *testing.T) {
	in, f := applicationFixture()
	in.mode, in.userChatID, in.active = ModePrivate, 70, nil
	f.chat = chats.Removed
	got, _, _ := f.decide(in)
	want := []effect{{Report: &reportEffect{Kind: reportUnknown, Chat: in.chat}}}
	if got.outcome != applicationDirectQueue || !reflect.DeepEqual(got.effects, want) {
		t.Fatalf("result = %v %+v, want only an unknown chat report", got.outcome, got.effects)
	}
}

// weightedGroupSender predicts a miss for anything but the private message, as during a raid
// with a join-request backlog.
type weightedGroupSender struct{ *runtimeSender }

func (weightedGroupSender) WouldMiss(_ sender.Class, chat int64, method string, _ time.Time) bool {
	return chat != apiUser || method != sendMessageMethod
}

func TestPrivateApplicationPredictsDeliveryToThePrivateChat(t *testing.T) {
	p := newPrivateRuntime(t, func(d *Deps) { d.Sender = weightedGroupSender{d.Sender.(*runtimeSender)} })
	receipt := p.apply(apiUser, 1, time.Second, "")
	p.db.awaitCommit(t)
	assertApplicationsAck(t, receipt)
	req := p.send()
	req.Done(runtimeShutdownResult())
	if req.Method != sendMessageMethod || req.ChatID != apiUser {
		t.Fatalf("request = %s to %d, want the private message", req.Method, req.ChatID)
	}
}

func TestPrivateMessageRoundsTheTimeoutUpToMinutes(t *testing.T) {
	p := newPrivateRuntime(t, nil)
	patchRuntimeSettings(t, p.runtimeHarness, apiChat, "timeout", "270")
	receipt := p.apply(apiUser, 1, time.Second, "zh-hans")
	p.db.awaitCommit(t)
	assertApplicationsAck(t, receipt)
	p0 := p.send()
	msg := callPrivateMessage(t, p0)
	p0.Done(runtimeShutdownResult())
	if !strings.Contains(msg.text, "请在 5 分钟内") {
		t.Fatalf("message = %q, want 5 minutes", msg.text)
	}
}

func TestQueuedPrivateApplicationSettlesTheReplacedSessionsWaiter(t *testing.T) {
	p := newPrivateRuntime(t, nil)
	now := p.clock.Now()
	k := keyOf(apiChat, apiUser)
	call := &apiCall{response: make(chan apiResponse, 1)}
	old := Session{Chat: apiChat, User: apiUser, QueryID: apiQuery, State: StateVerifying, ReqDate: now.Unix(), UpdateID: 1, Seq: 3}
	local := newShardState()
	local.sessions[k] = activeSession{Session: old, waiter: &submitWaiter{seq: 3, call: call}}
	local.index(k)
	superseded := old
	superseded.State, superseded.Result = StateClosed, ResultSuperseded
	next := Session{Chat: apiChat, User: apiUser, QueryID: "pm_new", Mode: ModePrivate, State: StateClosed, Result: ResultQueued,
		ReqDate: now.Unix(), UpdateID: 2, Seq: 2}
	p.g.install(local, k, next, persistEffect{Session: next, Superseded: superseded, At: now}, now)
	if got, want := takeRuntime(t, call.response), resultResponse(resultBody{Result: ResultSuperseded.APIResult()}); !reflect.DeepEqual(got, want) {
		t.Fatalf("waiter response = %+v, want %+v", got, want)
	}
}

func TestPrivateDecisionsSkipTheDeliveryPrediction(t *testing.T) {
	for _, tc := range []struct {
		name string
		set  func(*applicationTestFacts)
	}{
		{"decline", func(f *applicationTestFacts) { f.blacklisted = true }},
		{"queue", func(f *applicationTestFacts) { f.enabled = false }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in, f := applicationFixture()
			in.mode, in.userChatID, in.active = ModePrivate, 70, nil
			f.wouldMiss = true
			tc.set(&f)
			if got, calls, _ := f.decide(in); got.outcome != applicationCreate || slices.Contains(calls, "would_miss") {
				t.Fatalf("outcome = %v after %v, want a session without a delivery prediction", got.outcome, calls)
			}
		})
	}
}

func TestPrivateDecisionAfterReassignment(t *testing.T) {
	for _, tc := range []struct {
		name    string
		outcome verifier.Outcome
		reason  Reason
	}{
		{"approval", verifier.Pass, ReasonVerified},
		{"delayed_decline", verifier.Fail, ReasonVerifyFailed},
		{"retry", verifier.Pass, ReasonVerified},
		{"recovery", 0, ReasonBlacklisted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newPrivateRuntime(t, func(d *Deps) {
				d.Verifiers = guardVerifierRegistry(t, apiVerifier{check: func(context.Context, verifier.CheckInput) (verifier.Outcome, error) {
					return tc.outcome, nil
				}})
			})
			var ticket string
			var submitted <-chan *httptest.ResponseRecorder
			if tc.name == "recovery" {
				now := p.clock.Now()
				s := recoverySession(now, apiChat, apiUser, 1)
				s.Mode, s.UserChatID, s.QueryID = ModePrivate, apiUser, "pm_recovered"
				s.State, s.Decision, s.Reason = StateDeciding, DecisionDecline, tc.reason
				s.Deadline, s.DecidingSince = time.Time{}, now
				writeRecoverySessions(t, p.db.Store, s)
				ticket = p.g.ticket(s.Chat, s.User, s.QueryID)
				p.unassigned.Store(true)
				startGuardForTest(t, p.runtimeHarness)
			} else {
				ticket = p.presentPrivate(t)
				p.unassigned.Store(tc.name == "approval")
				submitted = p.startRequest("submit", apiUser, `{"attempt":1,"payload":{},"ticket":"`+ticket+`"}`)
				p.db.awaitCommit(t)
				switch tc.name {
				case "delayed_decline":
					assertGuardJSON(t, takeRuntime(t, submitted), http.StatusOK, `{"result":"declined"}`)
					p.unassigned.Store(true)
					passDisplayDelay(t, p.runtimeHarness)
				case "retry":
					out := p.send()
					advanceFlowTimer(t, p.runtimeHarness, p.clock.Now().Add(approvalWait))
					assertGuardJSON(t, takeRuntime(t, submitted), http.StatusOK, `{"result":"processing"}`)
					out.Done(flowResult(telegram.Retry, telegram.ReasonNone))
					p.unassigned.Store(true)
					advanceFlowTimer(t, p.runtimeHarness, p.clock.Now().Add(30*time.Second))
				}
			}
			select {
			case out := <-p.sends:
				out.Done(runtimeShutdownResult())
				t.Fatalf("sent %s after reassignment", out.Method)
			case err := <-p.db.commits:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(runtimeWait):
				t.Fatal("private decision did not settle")
			}
			if tc.name == "approval" {
				assertGuardJSON(t, takeRuntime(t, submitted), http.StatusOK, `{"result":"queued"}`)
			}
			assertGuardJSON(t, p.request("open", apiUser, ticketBody(ticket)), http.StatusOK,
				openJSON(StateClosed, `"queued"`, privateTitle, 0, 0, 3, ""))
			entries, _, err := p.g.Applications(t.Context(), apiChat, contract.ApplicationQuery{Limit: 50})
			if err != nil || len(entries) != 1 || entries[0].Status != "queued" ||
				entries[0].Reason != string(tc.reason) || entries[0].Mode != "private" {
				t.Fatalf("applications after reassignment = %+v, %v", entries, err)
			}
			assertFlowEmpty(t, p.sends)
			p.assertQuotaFree(t)
		})
	}
}

func TestPrivateDecisionWithUnknownAssignment(t *testing.T) {
	for _, state := range []chats.ChatState{chats.NoRecord, chats.Active} {
		t.Run(string(state), func(t *testing.T) {
			p := newPrivateRuntime(t, func(d *Deps) { d.Chats = flowChatView(state) })
			now := p.clock.Now()
			s := recoverySession(now, apiChat, apiUser, 1)
			s.Mode, s.UserChatID, s.QueryID = ModePrivate, apiUser, "pm_unknown"
			s.State, s.Decision, s.Reason, s.DecidingSince = StateDeciding, DecisionApprove, ReasonVerified, now
			writeRecoverySessions(t, p.db.Store, s)
			startGuardForTest(t, p.runtimeHarness)
			out := p.send()
			out.Done(flowResult(telegram.OK, telegram.ReasonNone))
			p.db.awaitCommit(t)
			if result, _, _ := p.history(t); out.Method != approveMethod || result != ResultApproved {
				t.Fatalf("sent %s, result = %s", out.Method, result)
			}
		})
	}
}

func TestPrivateApprovalChecksTheLatestApplication(t *testing.T) {
	p := newPrivateRuntime(t, func(d *Deps) {
		d.Verifiers = guardVerifierRegistry(t, apiVerifier{check: func(context.Context, verifier.CheckInput) (verifier.Outcome, error) {
			return verifier.Pass, nil
		}})
	})
	ticket := p.presentPrivate(t)
	opened := p.request("open", apiUser, ticketBody(ticket))
	p.db.awaitCommit(t)
	if opened.Code != http.StatusOK {
		t.Fatalf("open = %d %s", opened.Code, opened.Body)
	}
	p.applyMissed(t, 2)

	submitted := p.startRequest("submit", apiUser, `{"attempt":1,"payload":{"token":"t"},"ticket":"`+ticket+`"}`)
	p.db.awaitCommit(t)
	p.db.awaitCommit(t)
	assertGuardJSON(t, takeRuntime(t, submitted), http.StatusOK, `{"result":"`+ResultSuperseded.APIResult()+`"}`)
	p.flush(keyOf(apiChat, apiUser))
	assertFlowEmpty(t, p.sends)
	if result, reason, _ := p.history(t); result != ResultSuperseded || reason != ReasonVerified {
		t.Fatalf("history = %s %s, want superseded after verification", result, reason)
	}
	p.assertQuotaFree(t)
}

func TestPrivateApprovalRetryChecksTheLatestApplication(t *testing.T) {
	p := newPrivateRuntime(t, func(d *Deps) {
		d.Verifiers = guardVerifierRegistry(t, apiVerifier{check: func(context.Context, verifier.CheckInput) (verifier.Outcome, error) {
			return verifier.Pass, nil
		}})
	})
	k := keyOf(apiChat, apiUser)
	ticket := p.presentPrivate(t)
	p.request("open", apiUser, ticketBody(ticket))
	p.db.awaitCommit(t)
	submitted := p.startRequest("submit", apiUser, `{"attempt":1,"payload":{"token":"t"},"ticket":"`+ticket+`"}`)
	p.db.awaitCommit(t)
	approval := p.send()
	// The sender must not repeat it: only the guard checks for a later application before each attempt.
	if approval.Method != approveMethod || !approval.NoRetry {
		t.Fatalf("approval = %s no_retry=%t, want a single-attempt approval", approval.Method, approval.NoRetry)
	}
	waited, resend := p.clock.Now().Add(approvalWait), p.clock.Now().Add(decisionRetryDelay)
	approval.Done(sender.Result{Outcome: telegram.Outcome{Class: telegram.Retry, RetryAfter: 5 * time.Second}})
	p.applyMissed(t, 2)
	advanceFlowTimer(t, p.runtimeHarness, waited)
	assertGuardJSON(t, takeRuntime(t, submitted), http.StatusOK, `{"result":"processing"}`)

	advanceFlowTimer(t, p.runtimeHarness, resend)
	p.db.awaitCommit(t)
	p.flush(k)
	assertFlowEmpty(t, p.sends)
	if result, reason, _ := p.history(t); result != ResultSuperseded || reason != ReasonVerified {
		t.Fatalf("history = %s %s, want superseded after verification", result, reason)
	}
	p.assertQuotaFree(t)
}

func TestPrivateDeclineLeavesAnUnassignedApplicationAlone(t *testing.T) {
	p := newPrivateRuntime(t, nil)
	p.presentPrivate(t)
	deadline := p.clock.Now().Add(5 * time.Minute)

	p.unassigned.Store(true)
	assertApplicationsAck(t, p.apply(apiUser, 2, time.Second, ""))
	if n := takeRuntime(t, p.notices); n.Kind != noticeUnassigned {
		t.Fatalf("notice = %+v, want the unassigned notice", n)
	}
	advanceFlowTimer(t, p.runtimeHarness, deadline)
	p.db.awaitCommit(t)
	p.db.awaitCommit(t)
	p.flush(keyOf(apiChat, apiUser))
	assertFlowEmpty(t, p.sends)
	if result, reason, _ := p.history(t); result != ResultSuperseded || reason != ReasonTimeout {
		t.Fatalf("history = %s %s, want superseded on timeout", result, reason)
	}
	p.assertQuotaFree(t)
}

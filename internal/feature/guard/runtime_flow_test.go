package guard

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"path"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/a0love/yabot/internal/platform/dispatch"
	"github.com/a0love/yabot/internal/platform/i18n"
	"github.com/a0love/yabot/internal/platform/obs"
	"github.com/a0love/yabot/internal/platform/sender"
	"github.com/a0love/yabot/internal/platform/store"
	"github.com/a0love/yabot/internal/platform/telegram"
	"github.com/a0love/yabot/internal/tenant/chats"
	"github.com/a0love/yabot/internal/tenant/settings"
	"github.com/a0love/yabot/internal/verifier"
	"github.com/go-telegram/bot"
)

func TestRuntimeLogsClosureOnce(t *testing.T) {
	for _, tc := range []struct {
		name    string
		outcome sender.Result
		result  Result
		opened  bool
	}{
		{"success", flowResult(telegram.OK, telegram.ReasonNone), ResultQueued, true},
		{"queue_expired", flowResult(telegram.Done, telegram.QueryExpired), ResultExpired, false},
		{"error", flowResult(telegram.Forbidden, telegram.ReasonNone), ResultError, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			r := newRuntime(t, func(d *Deps, _ *dispatch.Deps) {
				d.Log = slog.New(slog.NewJSONHandler(&logs, nil))
				d.Verifiers = guardVerifierRegistry(t, apiVerifier{})
			})
			k := keyOf(apiChat, apiUser)
			patchRuntimeSettings(t, r, apiChat, "on_client_fail", `"queue"`)
			receipt := r.accept(apiChat, apiUser, 1, apiQuery)
			r.write().done(nil)
			assertApplicationsAck(t, receipt)
			r.send().Done(flowResult(telegram.OK, telegram.ReasonNone))
			r.write().done(nil)
			if tc.opened {
				opened := r.startGuardRequest("open", apiQuery, `{}`)
				r.write().done(nil)
				assertGuardJSON(t, takeRuntime(t, opened), http.StatusOK,
					openJSON(StatePresented, "null", "", 300, 1, 3, guardTestChallengeJSON))
			}
			report := r.startGuardRequest("report", apiQuery, apiReportBody)
			r.write().done(nil)
			assertGuardJSON(t, takeRuntime(t, report), http.StatusOK, `{"result":"queued"}`)
			passDisplayDelay(t, r)
			answer := r.send()
			r.flush(k)
			logs.Reset()

			answer.Done(tc.outcome)
			closure := r.write()
			r.flush(k)
			if logs.Len() != 0 {
				t.Fatalf("logged before closure commit: %s", &logs)
			}
			closure.done(nil)
			r.flush(k)
			type closureLog struct {
				Level    string `json:"level"`
				Message  string `json:"msg"`
				Result   Result `json:"result"`
				Reason   Reason `json:"reason"`
				Query    string `json:"query"`
				UpdateID int64  `json:"update_id"`
				ChatID   int64  `json:"chat_id"`
				UserID   int64  `json:"user_id"`
				Opened   *bool  `json:"opened"`
				Mode     string `json:"mode"`
			}
			var got []closureLog
			for line := range bytes.Lines(logs.Bytes()) {
				var entry closureLog
				if err := json.Unmarshal(line, &entry); err != nil {
					t.Fatal(err)
				}
				if entry.Message == "guard session closed" {
					got = append(got, entry)
				}
			}
			want := []closureLog{{"INFO", "guard session closed", tc.result, ReasonClientFailed, obs.QueryTag(apiQuery), 1, apiChat, apiUser, &tc.opened, "query"}}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("closure logs = %+v, want %+v", got, want)
			}
			if got := r.metrics.GetOrCreateCounter(metricLabel("yabot_guard_closed_total", "result", string(tc.result))).Get(); got != 1 {
				t.Errorf("closure count = %d, want one", got)
			}
		})
	}
}

func TestRuntimeBlacklistingDeclinesTheRunningApplication(t *testing.T) {
	r := newRuntime(t, func(d *Deps, _ *dispatch.Deps) { d.Verifiers = guardVerifierRegistry(t, apiVerifier{}) })
	k := keyOf(apiChat, apiUser)
	r.g.DeclineBlacklisted(apiChat, apiUser)
	r.flush(k)
	assertNoRuntimeEffects(t, r)
	if got := r.metrics.GetOrCreateCounter("yabot_guard_ignored_event_total").Get(); got != 0 {
		t.Errorf("ignored events without an application = %d, want none", got)
	}

	receipt := r.accept(apiChat, apiUser, 1, apiQuery)
	// The event arrives while the new session is still being stored.
	r.g.DeclineBlacklisted(apiChat, apiUser)
	r.write().done(nil)
	assertApplicationsAck(t, receipt)
	presentation := r.send()
	r.write().done(nil)
	answer := r.send()
	presentation.Done(flowResult(telegram.OK, telegram.ReasonNone))
	if answer.Method != answerMethod {
		t.Fatalf("sent %s, want the decline", answer.Method)
	}
	// The query may have expired before it was answered; the request itself can still be declined.
	answer.Done(flowResult(telegram.Done, telegram.QueryExpired))
	fallback := r.send()
	if fallback.Method != declineMethod {
		t.Fatalf("sent %s after the query expired, want the plain decline", fallback.Method)
	}
	fallback.Done(flowResult(telegram.OK, telegram.ReasonNone))
	r.write().done(nil)
	r.flush(k)
	if got := r.metrics.GetOrCreateCounter(metricLabel("yabot_guard_closed_total", "result", string(ResultDeclined))).Get(); got != 1 {
		t.Errorf("declined closures = %d, want 1", got)
	}
	if total, chats := r.g.quota.total, len(r.g.quota.chats); total != 0 || chats != 0 {
		t.Errorf("quota after closing = %d sessions in %d chats, want everything returned", total, chats)
	}
}

func TestRuntimeDelayedDecisionIsNotSentAfterReconciliationClosesIt(t *testing.T) {
	view := &reconcileView{states: map[int64]chats.ChatState{apiChat: chats.Active}}
	r := newRuntime(t, func(d *Deps, _ *dispatch.Deps) {
		d.Verifiers = guardVerifierRegistry(t, apiVerifier{})
		d.Chats = view
	})
	k := keyOf(apiChat, apiUser)
	receipt := r.accept(apiChat, apiUser, 1, apiQuery)
	r.write().done(nil)
	assertApplicationsAck(t, receipt)
	r.send().Done(flowResult(telegram.OK, telegram.ReasonNone))
	r.write().done(nil)
	report := r.startGuardRequest("report", apiQuery, apiReportBody)
	r.write().done(nil)
	assertGuardJSON(t, takeRuntime(t, report), http.StatusOK, `{"result":"declined"}`)
	r.flush(k)
	assertFlowEmpty(t, r.sends)

	view.set(apiChat, chats.Removed)
	r.advance(0)
	r.write().done(nil)
	r.flush(k)
	stale := r.metrics.GetOrCreateCounter("yabot_guard_stale_event_total")
	before := stale.Get()
	r.advance(3 * time.Second)
	takeRuntime(t, r.timers)
	r.flush(k)
	assertNoRuntimeEffects(t, r)
	if got := stale.Get(); got != before+1 {
		t.Fatalf("stale events = %d, want the display timer ignored once", got-before)
	}
}

func TestRuntimeTimeoutPersistsBeforeDeliveryAndEnforcesCooldown(t *testing.T) {
	db := newGuardTestStore(t)
	r := newRuntime(t, func(d *Deps, _ *dispatch.Deps) { d.PublicBaseURL = "https://guard.example/" })
	const chat, user = -100123, 456
	k := keyOf(chat, user)
	start := r.clock.Now()
	rc := r.accept(chat, user, 1, "timeout-query")
	creation := r.write()
	r.flush(k)
	assertFlowEmpty(t, r.sends)
	if got := readGuardSessions(t, db); len(got) != 0 {
		t.Fatalf("sessions before creation commit = %+v", got)
	}
	commitFlowWrite(t, db, creation)
	if err := rc.Wait(runtimeWait); err != nil {
		t.Fatal(err)
	}
	presentation := r.send()
	assertFlowRequest(t, presentation, "sendChatJoinRequestWebApp", sender.Deadline, chat,
		start.Add(8*time.Second), map[string][]string{"chat_join_request_query_id": {"timeout-query"}, "web_app_url": {"https://guard.example/v/"}})
	r.advance(250 * time.Millisecond)
	deadline := r.clock.Now().Add(5 * time.Minute)
	presentation.Done(flowResult(telegram.OK, telegram.ReasonNone))
	commitFlowWrite(t, db, r.write())
	advanceFlowTimer(t, r, deadline)
	decision := r.write()
	r.flush(k)
	assertFlowEmpty(t, r.sends)
	if got := readGuardSessions(t, db); len(got) != 1 || got[0].State != StatePresented || !got[0].Deadline.Equal(deadline) {
		t.Fatalf("sessions before timeout commit = %+v", got)
	}
	commitFlowWrite(t, db, decision)
	answer := r.send()
	assertFlowRequest(t, answer, "answerChatJoinRequestQuery", sender.Decision, chat, time.Time{},
		map[string][]string{"chat_join_request_query_id": {"timeout-query"}, "result": {"decline"}})
	answer.Done(flowResult(telegram.OK, telegram.ReasonNone))
	closedAt := r.clock.Now()
	closure := r.write()
	if got := readGuardRecentHistory(t, db, start.Add(-time.Second)); len(got) != 0 {
		t.Fatalf("history before closure commit = %+v", got)
	}
	commitFlowWrite(t, db, closure)
	r.flush(k)
	if got := readGuardSessions(t, db); len(got) != 0 {
		t.Fatalf("sessions after commit = %+v", got)
	}
	history := readGuardRecentHistory(t, db, start.Add(-time.Second))
	if len(history) != 1 || history[0].Chat != chat || history[0].User != user || history[0].Order.ID != 1 ||
		history[0].QueryHash != hashQuery("timeout-query") || history[0].Result != ResultDeclined || history[0].Reason != ReasonTimeout ||
		!history[0].ClosedAt.Equal(closedAt) {
		t.Fatalf("history after timeout = %+v", history)
	}
	if got := r.metrics.GetOrCreateGauge("yabot_guard_sessions_active", nil).Get(); got != 0 {
		t.Fatalf("active sessions after timeout = %v", got)
	}

	r.advance(time.Minute)
	rc = r.accept(chat, user, 2, "cooldown-query")
	commitFlowWrite(t, db, r.write())
	if err := rc.Wait(runtimeWait); err != nil {
		t.Fatal(err)
	}
	finishCooldownNotice(t, r, user)
	cooldown := r.send()
	assertFlowRequest(t, cooldown, "answerChatJoinRequestQuery", sender.Deadline, chat, r.clock.Now().Add(8*time.Second),
		map[string][]string{"chat_join_request_query_id": {"cooldown-query"}, "result": {"decline"}})
	cooldown.Done(flowResult(telegram.OK, telegram.ReasonNone))
	commitFlowWrite(t, db, r.write())
	r.flush(k)
	history = readGuardRecentHistory(t, db, start.Add(-time.Second))
	if len(history) != 2 || history[1].Result != ResultDeclined || history[1].Reason != ReasonCooldown {
		t.Fatalf("history after cooldown = %+v", history)
	}

	r.advance(9 * time.Minute)
	rc = r.accept(chat, user, 3, "fresh-query")
	commitFlowWrite(t, db, r.write())
	if err := rc.Wait(runtimeWait); err != nil {
		t.Fatal(err)
	}
	fresh := r.send()
	if fresh.Method != "sendChatJoinRequestWebApp" {
		t.Errorf("request at original cooldown expiry = %s", fresh.Method)
	}
	fresh.Done(sender.DroppedResult(sender.Shutdown, nil))
	r.flush(k)
}

func TestRuntimeApprovalFallsBackAndRestartsDeliveryAtAnswer(t *testing.T) {
	db := newGuardTestStore(t)
	r := newRuntime(t, nil)
	const chat, user = -100321, 654
	k := keyOf(chat, user)
	start := r.clock.Now()
	answer := startFlowApproval(t, r, db, k, "approval-query")
	answerPayload := map[string][]string{"chat_join_request_query_id": {"approval-query"}, "result": {"approve"}}
	assertFlowRequest(t, answer, "answerChatJoinRequestQuery", sender.Decision, chat, time.Time{}, answerPayload)
	answer.Done(flowResult(telegram.Done, telegram.QueryExpired))
	approve := r.send()
	assertFlowRequest(t, approve, "approveChatJoinRequest", sender.Decision, chat, time.Time{},
		map[string][]string{"chat_id": {strconv.FormatInt(chat, 10)}, "user_id": {strconv.FormatInt(user, 10)}})
	approve.Done(flowResult(telegram.Retry, telegram.ReasonNone))
	retryAt := r.clock.Now().Add(30 * time.Second)
	assertFlowEmpty(t, r.writes)
	advanceFlowTimer(t, r, retryAt)
	retried := r.send()
	assertFlowRequest(t, retried, "answerChatJoinRequestQuery", sender.Decision, chat, time.Time{}, answerPayload)
	retried.Done(flowResult(telegram.Done, telegram.QueryExpired))
	fallback := r.send()
	if fallback.Method != "approveChatJoinRequest" {
		t.Errorf("fallback after retry = %s", fallback.Method)
	}
	fallback.Done(flowResult(telegram.OK, telegram.ReasonNone))
	commitFlowWrite(t, db, r.write())
	r.flush(k)
	if got := readGuardSessions(t, db); len(got) != 0 {
		t.Fatalf("sessions after approval = %+v", got)
	}
	if got := readGuardRecentHistory(t, db, start.Add(-time.Second)); len(got) != 1 || got[0].Result != ResultApproved || got[0].Reason != ReasonVerified {
		t.Fatalf("history after approval = %+v", got)
	}
}

func TestRuntimeApprovalReschedulesWhenShardTicketIsBusy(t *testing.T) {
	db := newGuardTestStore(t)
	r := newRuntime(t, func(_ *Deps, d *dispatch.Deps) { d.Shards, d.TicketsPerShard = 1, 1 })
	const chat, user = -100322, 654
	const query = "approval-query"
	k := keyOf(chat, user)
	start := r.clock.Now()
	answer := startFlowApproval(t, r, db, k, query)
	payload := map[string][]string{"chat_join_request_query_id": {query}, "result": {"approve"}}
	assertFlowRequest(t, answer, "answerChatJoinRequestQuery", sender.Decision, chat, time.Time{}, payload)
	answer.Done(flowResult(telegram.Retry, telegram.ReasonNone))

	other := r.accept(chat, user+1, 2, "other-query")
	commitFlowWrite(t, db, r.write())
	assertApplicationsAck(t, other)
	blocking := r.send()
	release := sync.OnceFunc(func() { blocking.Done(runtimeShutdownResult()) })
	defer release()

	retryAt := start.Add(30 * time.Second)
	advanceFlowTimer(t, r, retryAt)
	if fired := takeRuntime(t, r.timers); !fired.Equal(retryAt) {
		t.Fatalf("timer fired for %v, want %v", fired, retryAt)
	}
	r.flush(k)
	assertNoRuntimeEffects(t, r)
	if got := r.metrics.GetOrCreateCounter(`yabot_guard_answer_result_total{reason="busy"}`).Get(); got != 1 {
		t.Fatalf("busy answer results = %d, want one", got)
	}
	release()

	advanceFlowTimer(t, r, retryAt.Add(30*time.Second))
	retried := r.send()
	assertFlowRequest(t, retried, "answerChatJoinRequestQuery", sender.Decision, chat, time.Time{}, payload)
	retried.Done(flowResult(telegram.OK, telegram.ReasonNone))
	commitFlowWrite(t, db, r.write())
	r.flush(k)
	if got := readGuardSessions(t, db); len(got) != 1 || got[0].QueryID != "other-query" {
		t.Fatalf("sessions after approval = %+v, want only the other application", got)
	}
	history := readGuardRecentHistory(t, db, start.Add(-time.Second))
	if len(history) != 1 || history[0].QueryHash != hashQuery(query) || history[0].Result != ResultApproved || history[0].Reason != ReasonVerified {
		t.Fatalf("history after approval retry = %+v", history)
	}
}

func startFlowApproval(t *testing.T, r *runtimeHarness, db *store.Store, k dispatch.Key, query string) sender.Request {
	t.Helper()
	receipt := r.accept(k.A, k.B, 1, query)
	commitFlowWrite(t, db, r.write())
	assertApplicationsAck(t, receipt)
	r.send().Done(flowResult(telegram.OK, telegram.ReasonNone))
	commitFlowWrite(t, db, r.write())
	r.onShard(k, func(sh *dispatch.Shard) {
		s := r.g.shards.Get(sh).sessions[k].Session
		sh.DeferInternal(k, r.g.item(&eventWork{source: s, event: event{Kind: eventSubmit, QueryID: s.QueryID, Attempt: 1}}))
	})
	r.onShard(k, func(sh *dispatch.Shard) {
		s := r.g.shards.Get(sh).sessions[k].Session
		sh.DeferInternal(k, r.g.item(&eventWork{source: s, event: event{
			Kind: eventCheckResult, QueryID: s.QueryID, Seq: s.Seq, CheckOutcome: verifier.Pass,
		}}))
	})
	commitFlowWrite(t, db, r.write())
	return r.send()
}

type flowChatView chats.ChatState

func (view flowChatView) State(chat int64) (chats.ChatSnapshot, bool) {
	return chats.ChatSnapshot{ChatID: chat, State: chats.ChatState(view)}, chats.ChatState(view) != chats.NoRecord
}

func (flowChatView) Version() uint64 { return 0 }

func TestRuntimeRemovedQueueOnlyRecordsOutcomeAndWatermark(t *testing.T) {
	r := newRuntime(t, func(d *Deps, _ *dispatch.Deps) { d.Chats = flowChatView(chats.Removed) })
	const chat, user = -100235, 78
	k := keyOf(chat, user)
	rc := r.accept(chat, user, 2, "removed-query")
	if err := rc.Wait(runtimeWait); err != nil {
		t.Fatal(err)
	}
	if report := takeRuntime(t, r.reports); report.kind != reportUnknown || report.chat != chat {
		t.Fatalf("report for removed chat = %+v", report)
	}
	answer := r.send()
	assertFlowRequest(t, answer, "answerChatJoinRequestQuery", sender.Deadline, chat, r.clock.Now().Add(8*time.Second),
		map[string][]string{"chat_join_request_query_id": {"removed-query"}, "result": {"queue"}})
	answer.Done(flowResult(telegram.Permission, telegram.ReasonNone))
	r.flush(k)
	assertFlowEmpty(t, r.writes)
	assertFlowEmpty(t, r.reports)
	if got := r.metrics.GetOrCreateCounter(`yabot_guard_direct_queue_total{outcome="permission"}`).Get(); got != 1 {
		t.Fatalf("removed queue permission outcomes = %v", got)
	}
	rc = r.accept(chat, user, 1, "older-query")
	if err := rc.Wait(runtimeWait); err != nil {
		t.Fatal(err)
	}
	r.flush(k)
	assertFlowEmpty(t, r.sends)
	assertFlowEmpty(t, r.reports)
	if got := r.metrics.GetOrCreateCounter(`yabot_dispatch_stale_updates_total{route="chat_join_request"}`).Get(); got != 1 {
		t.Fatalf("stale updates after removed queue = %v", got)
	}
}

func TestRuntimeUnconfirmedChatsUseDefaults(t *testing.T) {
	for _, tc := range []struct {
		name   string
		state  chats.ChatState
		method string
	}{
		{"no_record", chats.NoRecord, p0Method},
		{"onboarding", chats.Onboarding, p0Method},
		{"active", chats.Active, answerMethod},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRuntime(t, func(d *Deps, _ *dispatch.Deps) { d.Chats = flowChatView(tc.state) })
			const chat, user = -100987, 456
			patchRuntimeSettings(t, r, chat, "enabled", "false")
			receipt := r.accept(chat, user, 1, "chat-settings")
			r.write().done(nil)
			if err := receipt.Wait(runtimeWait); err != nil {
				t.Fatal(err)
			}
			request := r.send()
			request.Done(sender.Result{Dropped: sender.Shutdown})
			if request.Method != tc.method {
				t.Fatalf("sent %s for %s chat, want %s", request.Method, tc.name, tc.method)
			}
		})
	}
}

type runtimeWeight struct {
	chat  int64
	value float64
	until time.Time
}

type raidTestSender struct {
	requestSender
	weights chan runtimeWeight
}

func (s raidTestSender) SetChatWeight(chat int64, value float64, until time.Time) {
	s.weights <- runtimeWeight{chat, value, until}
}

func TestRuntimeRaidUsesLiveSettingsAndWeightsChat(t *testing.T) {
	weights := make(chan runtimeWeight, 16)
	r := newRuntime(t, func(d *Deps, _ *dispatch.Deps) {
		d.Sender = raidTestSender{d.Sender, weights}
		d.MaxActiveTotal = 1
	})
	const chat = -100235
	patchRuntimeSettings(t, r, chat, "raid_rate", "1")
	first := r.accept(chat, 1, 1, "raid-query")
	r.write().done(nil)
	if err := first.Wait(runtimeWait); err != nil {
		t.Fatal(err)
	}
	r.send().Done(sender.Result{Dropped: sender.Shutdown})
	for i := int64(2); i <= 11; i++ {
		if err := r.accept(chat, i, i, "raid-query").Wait(runtimeWait); err != nil {
			t.Fatal(err)
		}
		r.write().done(nil) // The missed record: the active limit is reached.
		if i < 11 {
			assertFlowEmpty(t, weights)
		}
	}
	w := takeRuntime(t, weights)
	if w.chat != chat || w.value != .25 || !w.until.Equal(r.clock.Now().Add(10*time.Second)) {
		t.Fatalf("chat weight set to %+v", w)
	}
	active := r.metrics.GetOrCreateGauge("yabot_guard_raid_active", nil)
	if got := active.Get(); got != 1 {
		t.Fatalf("active raids = %v, want 1", got)
	}
	patchRuntimeSettings(t, r, chat, "raid_rate", "2")
	if got := active.Get(); got != 0 {
		t.Fatalf("active raids after raising threshold = %v, want 0", got)
	}
}

func TestRuntimeAppliesEachOutcomeSetting(t *testing.T) {
	keys := []string{"on_fail", "on_timeout", "on_client_fail"}
	for _, trigger := range keys {
		for _, queued := range keys {
			t.Run(trigger+" with "+queued+" set to queue", func(t *testing.T) {
				r, db := newPrivacyRuntime(t, func(d *Deps, _ *dispatch.Deps) {
					d.Verifiers = guardVerifierRegistry(t, apiVerifier{check: func(context.Context, verifier.CheckInput) (verifier.Outcome, error) {
						return verifier.Fail, nil
					}})
				})
				for _, key := range keys {
					value := `"decline"`
					if key == queued {
						value = `"queue"`
					}
					patchRuntimeSettings(t, r, apiChat, key, value)
				}
				p0 := privacyApply(t, r, 1, apiQuery)
				db.hold.Store(true)
				p0.Done(flowResult(telegram.OK, telegram.ReasonNone))
				takeRuntime(t, db.done)()
				r.flush(keyOf(apiChat, apiUser))

				switch trigger {
				case "on_fail":
					r.startGuardRequest("submit", apiQuery, submitFirst)
				case "on_timeout":
					r.advance(300 * time.Second)
				case "on_client_fail":
					r.startGuardRequest("report", apiQuery, apiReportBody)
				}
				if trigger != "on_timeout" {
					passDisplayDelay(t, r)
				}
				answer := r.send()
				want := DecisionDecline
				if trigger == queued {
					want = DecisionQueue
				}
				if got := readGuardSessions(t, db.Store); len(got) != 1 || got[0].Decision != want {
					t.Errorf("sessions = %+v, want decision %q", got, want)
				}
				answer.Done(runtimeShutdownResult())
			})
		}
	}
}

func patchRuntimeSettings(t *testing.T, r *runtimeHarness, chat int64, key, value string) {
	t.Helper()
	registry := r.g.deps.Settings
	etag := registry.Render(chat, i18n.En).Specs[0].ETag
	ctx, cancel := context.WithTimeout(t.Context(), runtimeWait)
	defer cancel()
	if _, err := registry.Patch(ctx, "guard", chat, settings.Actor{}, map[string]json.RawMessage{key: json.RawMessage(value)}, etag, func() bool { return true }); err != nil {
		t.Fatal(err)
	}
}

func commitFlowWrite(t *testing.T, db *store.Store, w runtimeWrite) {
	t.Helper()
	writeGuardOp(t, db, w.op)
	w.done(nil)
}

func flowResult(class telegram.Class, reason telegram.Reason) sender.Result {
	return sender.Result{Outcome: telegram.Outcome{Class: class, Reason: reason}}
}

func advanceFlowTimer(t *testing.T, r *runtimeHarness, at time.Time) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), runtimeWait)
	defer cancel()
	if err := r.clock.WaitForTimer(ctx, at); err != nil {
		t.Fatalf("timer at %v: %v", at, err)
	}
	r.advance(at.Sub(r.clock.Now()))
}

// passDisplayDelay lets a non-approval the user caused reach Telegram: nothing is sent until 3 seconds pass.
func passDisplayDelay(t *testing.T, r *runtimeHarness) {
	t.Helper()
	passDisplay(t, r, 3*time.Second)
}

func passDisplay(t *testing.T, r *runtimeHarness, delay time.Duration) {
	t.Helper()
	at := r.clock.Now().Add(delay)
	ctx, cancel := context.WithTimeout(t.Context(), runtimeWait)
	defer cancel()
	if err := r.clock.WaitForTimer(ctx, at); err != nil {
		t.Fatalf("display timer at %v: %v", at, err)
	}
	assertFlowEmpty(t, r.sends)
	r.advance(at.Sub(r.clock.Now()))
	if fired := takeRuntime(t, r.timers); !fired.Equal(at) {
		t.Fatalf("timer fired for %v, want display timer at %v", fired, at)
	}
}

func assertFlowEmpty[T any](t *testing.T, queued <-chan T) {
	t.Helper()
	select {
	case item := <-queued:
		t.Fatalf("unexpected queued work: %+v", item)
	default:
	}
}

type flowTransport func(*http.Request) (*http.Response, error)

func (f flowTransport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func assertFlowRequest(t *testing.T, req sender.Request, method string, class sender.Class, chat int64, deadline time.Time, payload map[string][]string) {
	t.Helper()
	if req.Method != method || req.Class != class || req.ChatID != chat || !req.Deadline.Equal(deadline) {
		t.Errorf("sender request = %s %v %d %v, want %s %v %d %v",
			req.Method, req.Class, req.ChatID, req.Deadline, method, class, chat, deadline)
	}
	var callPath string
	var body map[string][]string
	transport := flowTransport(func(request *http.Request) (*http.Response, error) {
		callPath = path.Base(request.URL.Path)
		err := errors.Join(request.ParseMultipartForm(1<<10), request.Body.Close())
		if err != nil {
			return nil, err
		}
		body = request.MultipartForm.Value
		result := `true`
		if callPath == "sendMessage" {
			result = `{"message_id":1,"date":1,"chat":{"id":70,"type":"private"}}`
		}
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header),
			Body: io.NopCloser(strings.NewReader(`{"ok":true,"result":` + result + `}`))}, nil
	})
	upstream, err := bot.New("123456:fake", bot.WithSkipGetMe(), bot.WithServerURL("https://telegram.test"),
		bot.WithHTTPClient(runtimeWait, &http.Client{Transport: transport}))
	if err != nil {
		t.Fatal(err)
	}
	if err := req.Do(t.Context(), upstream); err != nil {
		t.Fatal(err)
	}
	if callPath != method || !reflect.DeepEqual(body, payload) {
		t.Errorf("Telegram call = %s %+v, want %s %+v", callPath, body, method, payload)
	}
}

package chats

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/INKCR0W/yabot/internal/platform/dispatch"
	"github.com/INKCR0W/yabot/internal/platform/sender"
	"github.com/INKCR0W/yabot/internal/platform/store"
	"github.com/INKCR0W/yabot/internal/platform/telegram"
	"github.com/INKCR0W/yabot/internal/tenant/erasure"
	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
)

const (
	runtimeMigrationTarget   int64 = -10111
	runtimeMigrationEnvelope       = `{"ok":false,"error_code":400,"description":"group chat was upgraded to a supergroup chat","parameters":{"migrate_to_chat_id":-10111}}`
	runtimeChatGoneEnvelope        = `{"ok":false,"error_code":400,"description":"chat not found"}`
	runtimeForbiddenEnvelope       = `{"ok":false,"error_code":403,"description":"forbidden"}`

	runtimeProbeMember = `{"status":"member","user":{"id":44,"is_bot":true}}`
	runtimeProbeAdmin  = `{"status":"administrator","user":{"id":44,"is_bot":true},"can_invite_users":true}`
	runtimeProbeLeft   = `{"status":"left","user":{"id":44,"is_bot":true}}`
	runtimeProbeOwner  = `[{"status":"administrator","user":{"id":21}},{"status":"creator","user":{"id":555},"is_anonymous":true}]`
)

func TestRuntimeProbeSDKMigrationAtEachStage(t *testing.T) {
	t.Parallel()
	stages := []struct{ method, payload string }{
		{"getChat", `{"type":"group","title":"Initial title"}`},
		{"getChatMember", runtimeProbeAdmin},
		{"getChatAdministrators", runtimeProbeOwner},
	}
	const firstChatID = -100720
	h := newRuntimeHarness(t, runtimeOptions{tickets: 1, beforeStart: func(h *runtimeHarness) {
		for i := range stages {
			h.seedActive(firstChatID-int64(i), 1)
		}
	}})
	for i, stage := range stages {
		t.Run(stage.method, func(t *testing.T) {
			id := firstChatID - int64(i)
			h.chats.ReportUnknown(id)
			h.tick()
			for j, request := range stages[:i+1] {
				req := h.nextRequest(request.method)
				if j == i {
					h.finishRequestEnvelope(req, runtimeMigrationEnvelope)
				} else {
					h.finishRequest(req, request.payload)
				}
			}
			h.settleEffects(id)
			h.assertNoRequest()
			h.assertProbeTicket(0)
			if got := h.snapshot(id); got.State != Removed || got.RemovedReason != RemovedMigrated ||
				got.MigratedTo != runtimeMigrationTarget || got.PurgeAfter != h.now().Add(720*time.Hour).Unix() ||
				got.OwnerID != 81 || h.water(id).ID != 1 {
				t.Fatalf("migration from %s changed the snapshot to %+v", stage.method, got)
			}
		})
	}
	h.assertCounter(`yabot_chats_probe_total{trigger="report_unknown",outcome="migrated"}`, uint64(len(stages)))
	if _, exists := h.chats.State(runtimeMigrationTarget); exists {
		t.Fatal("Probe migration created a record for the destination")
	}
}

func TestRuntimeProbeMigrationDoesNotCreateRecordsForUnknownChat(t *testing.T) {
	t.Parallel()
	const chatID = -100724
	h := newRuntimeHarness(t, runtimeOptions{configure: func(deps *runtimeDeps) {
		deps.AcceptNewChats = false
	}})
	version := h.chats.Version()
	getChat := h.startReportedProbe(chatID)
	h.finishRequestEnvelope(getChat, runtimeMigrationEnvelope)
	h.settleEffects(chatID)

	assertNoRuntimeMigrationRecords(h, chatID, runtimeMigrationTarget, version)
	h.assertProbeOutcome(chatID, ProbeUnknown, "migrated", slog.LevelInfo)
	h.assertNoRequest()
}

type runtimeTransport func(*http.Request) (*http.Response, error)

func (rt runtimeTransport) RoundTrip(r *http.Request) (*http.Response, error) { return rt(r) }

func (h *runtimeHarness) finishRequest(req sender.Request, result string) map[string]json.RawMessage {
	h.t.Helper()
	return h.finishRequestEnvelope(req, `{"ok":true,"result":`+result+`}`)
}

func (h *runtimeHarness) finishRequestEnvelope(req sender.Request, envelope string) map[string]json.RawMessage {
	h.t.Helper()
	return h.finishRequestStatus(req, http.StatusOK, envelope)
}

func (h *runtimeHarness) finishRequestStatus(req sender.Request, status int, envelope string) map[string]json.RawMessage {
	h.t.Helper()
	var payload map[string]json.RawMessage
	transport := runtimeTransport(func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/"+req.Method) {
			h.t.Errorf("SDK sent %s %s, want POST %s", r.Method, r.URL.Path, req.Method)
		}
		if err := errors.Join(r.ParseMultipartForm(1<<20), r.Body.Close()); err != nil {
			return nil, err
		}
		if err := r.MultipartForm.RemoveAll(); err != nil {
			return nil, err
		}
		payload = make(map[string]json.RawMessage, len(r.MultipartForm.Value))
		for name, values := range r.MultipartForm.Value {
			field := []byte(values[0])
			if !json.Valid(field) {
				var err error
				field, err = json.Marshal(values[0])
				if err != nil {
					return nil, err
				}
			}
			payload[name] = field
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(envelope)), Header: make(http.Header)}, nil
	})
	upstream, err := bot.New("12345:test", bot.WithSkipGetMe(), bot.WithServerURL("https://telegram.test"),
		bot.WithHTTPClient(0, &http.Client{Transport: transport}))
	if err != nil {
		h.t.Fatal(err)
	}
	err = req.Do(h.t.Context(), upstream)
	if payload == nil {
		h.t.Fatalf("%s did not make its SDK request: %v", req.Method, err)
	}
	req.Done(sender.Result{Outcome: telegram.Classify(err), Err: err, Attempts: 1})
	return payload
}

func (h *runtimeHarness) runtimeTickets() float64 {
	return h.metrics.GetOrCreateGauge(`yabot_dispatch_tickets_inuse{shard="0"}`, nil).Get()
}

func (h *runtimeHarness) assertProbeTicket(want float64) {
	h.t.Helper()
	if got := h.runtimeTickets(); got != want {
		h.t.Fatalf("tickets in use = %v, want %v", got, want)
	}
	if got := h.metrics.GetOrCreateCounter(`yabot_dispatch_ticket_late_total{op="complete"}`).Get(); got != 0 {
		h.t.Fatalf("late ticket completions = %d", got)
	}
}

func (h *runtimeHarness) startReportedProbe(chatID int64) sender.Request {
	h.t.Helper()
	h.chats.ReportUnknown(chatID)
	h.tick()
	return h.nextRequest("getChat")
}

func (h *runtimeHarness) assertChatOperation(chatID int64, operation MetricKind, outcome string, level slog.Level) {
	h.t.Helper()
	message := "chat operation result"
	if level == slog.LevelError {
		message = "chat operation failed"
	}
	h.assertLog(level, message, "chat_id", chatID, "operation", string(operation), "outcome", outcome)
}

func (h *runtimeHarness) assertProbeOutcome(chatID int64, trigger ProbeTrigger, outcome string, level slog.Level) {
	h.t.Helper()
	h.assertCounter(fmt.Sprintf(`yabot_chats_probe_total{trigger=%q,outcome=%q}`, trigger, outcome), 1)
	h.assertChatOperation(chatID, ProbeOutcome, outcome, level)
}

func (h *runtimeHarness) inspectProbeRequest(req sender.Request, chatID int64, result string) {
	h.t.Helper()
	if req.ChatID != chatID || req.Class != sender.Background || req.NoRetry {
		h.t.Fatalf("invalid %s sender contract: chat %d, class %v, no retry %v", req.Method, req.ChatID, req.Class, req.NoRetry)
	}
	payload := h.finishRequest(req, result)
	if got := string(payload["chat_id"]); got != strconv.FormatInt(chatID, 10) {
		h.t.Fatalf("%s payload chat_id = %s, want %d", req.Method, got, chatID)
	}
	if req.Method == "getChatMember" && string(payload["user_id"]) != strconv.Itoa(runtimeBotID) {
		h.t.Fatalf("getChatMember user id = %s, want %d", payload["user_id"], runtimeBotID)
	}
}

func TestRuntimeProbeChainAndGuardVisibility(t *testing.T) {
	t.Parallel()
	const id = -10070
	for _, tc := range []struct {
		name        string
		guardBot    string
		member      string
		state       ChatState
		known       bool
		assigned    bool
		admins      string
		wantCreator int64
	}{
		{"visible and assigned", `,"guard_bot":{"id":44,"is_bot":true}`, runtimeProbeMember, Onboarding, true, true, runtimeProbeOwner, 555},
		{"visible and another bot", `,"guard_bot":{"id":89,"is_bot":true}`, runtimeProbeMember, Onboarding, true, false, runtimeProbeOwner, 555},
		{"absent as administrator", "", runtimeProbeAdmin, Active, true, false, runtimeProbeOwner, 555},
		{"absent as member", "", runtimeProbeMember, Onboarding, false, false, runtimeProbeOwner, 555},
		{"empty administrator list", "", runtimeProbeMember, Onboarding, false, false, `[]`, 0},
		{"no creator", "", runtimeProbeMember, Onboarding, false, false, `[{"status":"administrator","user":{"id":555}}]`, 0},
		{"creator followed by a duplicate", "", runtimeProbeAdmin, Active, true, false,
			`[{"status":"creator","user":{"id":555}},{"status":"creator","user":{"id":556}}]`, 555},
		{"bot already left", "", runtimeProbeLeft, Removed, false, false, "", 81},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newRuntimeHarness(t, runtimeOptions{tickets: 1, beforeStart: func(h *runtimeHarness) {
				h.seedActive(id, 1)
				h.exec(`UPDATE chats SET state='onboarding',bot_rights=0 WHERE chat_id=?`, id)
			}})
			getChat := h.startReportedProbe(id)
			h.assertProbeTicket(1)
			h.assertNoRequest()
			h.inspectProbeRequest(getChat, id, `{"id":-10070,"type":"supergroup","title":"Observed title","join_by_request":true`+tc.guardBot+`}`)
			member := h.nextRequest("getChatMember")
			h.assertProbeTicket(1)
			h.assertNoRequest()
			h.inspectProbeRequest(member, id, tc.member)
			if tc.admins != "" {
				admins := h.nextRequest("getChatAdministrators")
				h.assertProbeTicket(1)
				h.assertNoRequest()
				h.inspectProbeRequest(admins, id, tc.admins)
			}
			h.settleEffects(id)
			h.assertProbeTicket(0)
			h.assertNoRequest()
			snap := h.snapshot(id)
			if snap.State != tc.state || snap.OwnerID != tc.wantCreator || snap.GuardKnown != tc.known || snap.GuardAssigned != tc.assigned ||
				!snap.JoinByRequest || snap.Title != "Observed title" {
				t.Fatalf("unexpected Probe projection: %+v", snap)
			}
			h.assertCounter(`yabot_chats_probe_total{trigger="report_unknown",outcome="ok"}`, 1)
			h.assertNoLog(slog.LevelInfo, "chat operation result", "chat_id", int64(id), "operation", string(ProbeOutcome), "outcome", "ok")
			if h.water(id).ID != 1 {
				t.Fatal("Probe changed the membership watermark")
			}
		})
	}
}

func TestRuntimeProbeAndRejectedLeaveRecordClosedSender(t *testing.T) {
	t.Parallel()
	const id, rejectedID = -10071, -10072
	h := newRuntimeHarness(t, runtimeOptions{configure: func(d *runtimeDeps) { d.AcceptNewChats = false }})
	h.sender.stop()
	h.chats.ReportUnknown(id)
	h.tick()
	h.settleEffects(id)
	h.assertProbeTicket(0)
	h.assertProbeOutcome(id, ProbeUnknown, "shutdown", slog.LevelInfo)
	h.assertCounter(`yabot_chats_probe_total{trigger="report_unknown",outcome="busy"}`, 0)

	joinDeliveryChat(h, rejectedID, 1, models.ChatTypeSupergroup, true)
	h.settleEffects(rejectedID)
	h.assertProbeTicket(0)
	h.assertCounter(`yabot_chats_effects_total{effect="leave_outcome",outcome="shutdown"}`, 1)
	h.assertCounter(`yabot_chats_effects_total{effect="leave_outcome",outcome="busy"}`, 0)
	assertRuntimePurgeState(h, rejectedID, ChatSnapshot{}, false)
}

func TestRuntimeProbeStopsOnPartialFailure(t *testing.T) {
	t.Parallel()
	const id = -10071
	for _, tc := range []struct {
		name    string
		fail    string
		reject  bool
		panics  bool
		result  sender.Result
		want    ChatState
		migrate int64
		outcome string
		level   slog.Level
	}{
		{name: "getChat retry", fail: "getChat", result: sender.Result{Outcome: telegram.Outcome{Class: telegram.Retry}}, want: Active, outcome: "retry"},
		{name: "member dropped", fail: "getChatMember", result: sender.DroppedResult(sender.Expired, sender.ErrWouldMiss), want: Active, outcome: "expired"},
		{name: "admins unexpected", fail: "getChatAdministrators", result: sender.Result{Outcome: telegram.Outcome{Class: telegram.Fatal}}, want: Active, outcome: "fatal", level: slog.LevelError},
		{name: "getChat enqueue busy", fail: "getChat", reject: true, want: Active, outcome: "busy"},
		{name: "member enqueue busy", fail: "getChatMember", reject: true, want: Active, outcome: "busy"},
		{name: "admins enqueue busy", fail: "getChatAdministrators", reject: true, want: Active, outcome: "busy"},
		{name: "getChat enqueue panic", fail: "getChat", panics: true, want: Active, outcome: "fatal", level: slog.LevelError},
		{name: "member enqueue panic", fail: "getChatMember", panics: true, want: Active, outcome: "fatal", level: slog.LevelError},
		{name: "admins enqueue panic", fail: "getChatAdministrators", panics: true, want: Active, outcome: "fatal", level: slog.LevelError},
		{name: "admins forbidden", fail: "getChatAdministrators", result: sender.Result{Outcome: telegram.Outcome{Class: telegram.Forbidden}}, want: Removed, outcome: "forbidden"},
		{name: "admins permission", fail: "getChatAdministrators", result: sender.Result{Outcome: telegram.Outcome{Class: telegram.Permission}}, want: Active, outcome: "permission"},
		{name: "member gone", fail: "getChatMember", result: sender.Result{Outcome: telegram.Outcome{Class: telegram.Done, Reason: telegram.ChatGone}}, want: Removed, outcome: "chat_gone"},
		{name: "member unexpected done", fail: "getChatMember", result: sender.Result{Outcome: telegram.Outcome{Class: telegram.Done, Reason: telegram.RequestMissing}}, want: Active, outcome: "request_missing", level: slog.LevelError},
		{name: "admins migrated", fail: "getChatAdministrators", result: sender.Result{Outcome: telegram.Outcome{Class: telegram.Migrated, MigrateTo: -10111}}, want: Removed, migrate: -10111, outcome: "migrated"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newRuntimeHarness(t, runtimeOptions{tickets: 1, beforeStart: func(h *runtimeHarness) { h.seedActive(id, 1) }})
			if tc.reject {
				h.sender.mu.Lock()
				h.sender.reject = tc.fail
				h.sender.mu.Unlock()
			}
			if tc.panics {
				h.sender.mu.Lock()
				h.sender.panicOn = tc.fail
				h.sender.mu.Unlock()
			}
			h.chats.ReportUnknown(id)
			h.tick()
			stages := []struct{ method, payload string }{
				{"getChat", `{"type":"supergroup","title":"Title from successful getChat"}`},
				{"getChatMember", runtimeProbeAdmin},
				{"getChatAdministrators", runtimeProbeOwner},
			}
			for _, step := range stages {
				if step.method == tc.fail && (tc.reject || tc.panics) {
					break
				}
				req := h.nextRequest(step.method)
				if step.method == tc.fail {
					req.Done(tc.result)
					break
				}
				h.finishRequest(req, step.payload)
			}
			h.settleEffects(id)
			h.assertProbeTicket(0)
			if tc.panics {
				h.assertCounter(`yabot_dispatch_panics_total{route="none"}`, 0)
				h.assertCounter(`yabot_dispatch_ticket_late_total{op="cancel"}`, 0)
			}
			h.assertNoRequest()
			snap := h.snapshot(id)
			wantTitle := "Title from successful getChat"
			if tc.fail == "getChat" {
				wantTitle = "Initial title"
			}
			if snap.State != tc.want || snap.OwnerID != 81 || snap.MigratedTo != tc.migrate || snap.Title != wantTitle {
				t.Fatalf("partial Probe projection: %+v", snap)
			}
			h.assertProbeOutcome(id, ProbeUnknown, tc.outcome, tc.level)
		})
	}
}

func TestRuntimeProbeReportsSDKFailures(t *testing.T) {
	t.Parallel()
	const id int64 = -100711
	const apiFailure = `{"ok":false,"error_code":500,"description":"temporary upstream failure"}`
	for _, tc := range []struct {
		name     string
		method   string
		envelope string
		outcome  string
		level    slog.Level
	}{
		{"getChat API error", "getChat", apiFailure, "retry", slog.LevelInfo},
		{"getChat missing result", "getChat", `{"ok":true,"result":null}`, "fatal", slog.LevelError},
		{"getChatMember API error", "getChatMember", apiFailure, "retry", slog.LevelInfo},
		{"getChatMember null result", "getChatMember", `{"ok":true,"result":null}`, "fatal", slog.LevelError},
		{"getChatAdministrators API error", "getChatAdministrators", apiFailure, "retry", slog.LevelInfo},
		{"getChatAdministrators null result", "getChatAdministrators", `{"ok":true,"result":null}`, "fatal", slog.LevelError},
		{"creator without user", "getChatAdministrators", `{"ok":true,"result":[{"status":"creator"}]}`, "fatal", slog.LevelError},
		{"creator with zero user ID", "getChatAdministrators", `{"ok":true,"result":[{"status":"creator","user":{"id":0}}]}`, "fatal", slog.LevelError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newRuntimeHarness(t, runtimeOptions{tickets: 1, beforeStart: func(h *runtimeHarness) { h.seedActive(id, 1) }})
			h.chats.ReportUnknown(id)
			h.tick()
			stages := []struct{ method, payload string }{
				{"getChat", `{"type":"supergroup","title":"Title from successful getChat"}`},
				{"getChatMember", runtimeProbeAdmin},
				{"getChatAdministrators", runtimeProbeOwner},
			}
			for _, stage := range stages {
				request := h.nextRequest(stage.method)
				if stage.method == tc.method {
					h.finishRequestEnvelope(request, tc.envelope)
					break
				}
				h.finishRequest(request, stage.payload)
			}
			h.settleEffects(id)
			h.assertNoRequest()
			h.assertProbeTicket(0)
			h.assertProbeOutcome(id, ProbeUnknown, tc.outcome, tc.level)
			wantTitle := "Title from successful getChat"
			if tc.method == "getChat" {
				wantTitle = "Initial title"
			}
			if got := h.snapshot(id); got.State != Active || got.OwnerID != 81 || got.Title != wantTitle {
				t.Fatalf("snapshot after %s = %+v, want active with unchanged owner and title %q", tc.name, got, wantTitle)
			}
		})
	}
}

func TestRuntimeProbeReportsUnknownMembershipWithoutChangingState(t *testing.T) {
	t.Parallel()
	const id int64 = -100712
	h := newRuntimeHarness(t, runtimeOptions{tickets: 1, beforeStart: func(h *runtimeHarness) { h.seedActive(id, 1) }})
	h.finishRequest(h.startReportedProbe(id), `{"type":"supergroup","title":"Observed title"}`)
	h.finishRequest(h.nextRequest("getChatMember"), `{"status":"unrecognized","user":{"id":44}}`)
	h.settleEffects(id)
	h.assertNoRequest()
	h.assertProbeTicket(0)
	h.assertCounter(`yabot_chats_events_total{outcome="invalid_member"}`, 1)
	h.assertChatOperation(id, InvalidMember, "invalid_member", slog.LevelError)
	if got := h.snapshot(id); got.State != Active || got.OwnerID != 81 || got.Title != "Observed title" {
		t.Fatalf("unknown membership changed committed membership: %+v", got)
	}
}

func TestRuntimeGetChatServerFailureKeepsConfirmedSnapshot(t *testing.T) {
	t.Parallel()
	const id int64 = -100713
	h := newRuntimeHarness(t, runtimeOptions{tickets: 1, beforeStart: func(h *runtimeHarness) { h.seedActive(id, 1) }})
	h.finishRequest(h.startReportedProbe(id), deliveryProbeChat(id, models.ChatTypeSupergroup))
	h.finishRequest(h.nextRequest("getChatMember"), runtimeProbeAdmin)
	h.finishRequest(h.nextRequest("getChatAdministrators"), runtimeProbeOwner)
	h.settleEffects(id)
	before := h.snapshot(id)
	if !before.GuardKnown || !before.GuardAssigned || !before.JoinByRequest {
		t.Fatalf("successful Probe did not confirm metadata: %+v", before)
	}
	version := h.chats.Version()

	h.advance(ProbeInterval)
	h.finishRequestStatus(h.startReportedProbe(id), http.StatusInternalServerError,
		`{"ok":false,"error_code":500,"description":"temporary upstream failure"}`)
	h.settleEffects(id)
	if after := h.snapshot(id); after != before || h.chats.Version() != version {
		t.Fatalf("getChat server failure changed snapshot or version: before %+v, after %+v", before, after)
	}
	h.assertProbeOutcome(id, ProbeUnknown, "retry", slog.LevelInfo)
	h.assertNoRequest()
	h.assertProbeTicket(0)
}

func TestRuntimeProbeReportsCoalescingAndRateLimit(t *testing.T) {
	t.Parallel()
	const id int64 = -100713
	h := newRuntimeHarness(t, runtimeOptions{tickets: 1, beforeStart: func(h *runtimeHarness) { h.seedActive(id, 1) }})
	request := h.startReportedProbe(id)
	h.chats.ReportPermissionLost(id)
	h.tick()
	h.barrier(id)
	h.assertNoRequest()
	h.assertCounter(`yabot_chats_probe_total{trigger="report_permission_lost",outcome="in_flight"}`, 1)
	h.assertChatOperation(id, ProbeInFlight, "in_flight", slog.LevelInfo)

	request.Done(sender.DroppedResult(sender.Expired, sender.ErrWouldMiss))
	h.settleEffects(id)
	h.advance(ProbeInterval - time.Nanosecond)
	h.chats.ReportOwnerStale(id)
	h.tick()
	h.barrier(id)
	h.assertNoRequest()
	h.assertCounter(`yabot_chats_probe_total{trigger="report_owner_stale",outcome="rate_limited"}`, 1)
	h.assertChatOperation(id, ProbeLimited, "rate_limited", slog.LevelInfo)

	h.advance(time.Nanosecond)
	h.chats.ReportOwnerStale(id)
	h.tick()
	if request := h.nextRequest("getChat"); request.ChatID != id {
		t.Fatalf("Probe after the rate-limit interval targeted %d, want %d", request.ChatID, id)
	}
}

func TestRuntimeOutOfOrderPromotionDoesNotRequestAnotherProbe(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		inFlight bool
	}{
		{"after a recent Probe", false},
		{"during a Probe", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const id = -100725
			h := newRuntimeHarness(t, runtimeOptions{beforeStart: func(h *runtimeHarness) { h.seedActive(id, 1) }})
			before := h.snapshot(id)
			first := h.startReportedProbe(id)
			failed := sender.DroppedResult(sender.Expired, sender.ErrWouldMiss)
			if !tc.inFlight {
				first.Done(failed)
				h.settleEffects(id)
			}

			admin, member := models.ChatMemberTypeAdministrator, models.ChatMemberTypeMember
			promotion := runtimeUpdate(id, 3, h.now().Unix(), member, admin, true)
			demotion := runtimeUpdate(id, 2, h.now().Unix(), admin, member, false)
			h.apply(promotion)
			h.apply(demotion)
			if got := h.snapshot(id); got.State != Active || got.MemberEpoch != before.MemberEpoch ||
				got.OwnerID != before.OwnerID || got.Watermark.ID != promotion.ID {
				t.Fatalf("out-of-order updates changed the membership incorrectly: %+v", got)
			}
			h.settleEffects(id)
			if tc.inFlight {
				h.assertNoRequest()
				first.Done(failed)
				h.settleEffects(id)
			}

			before.Watermark.ID = promotion.ID
			assertRuntimePurgeState(h, id, before, true)
			h.assertNoRequest()
		})
	}
}

func TestRuntimeDegradedMembershipObservedByProbeKeepsStateAge(t *testing.T) {
	t.Parallel()
	const id = -100726
	h := newRuntimeHarness(t, runtimeOptions{beforeStart: func(h *runtimeHarness) {
		seedIdleChat(h, id, h.now().Unix(), false)
	}})
	date := h.now().Unix()
	admin, member := models.ChatMemberTypeAdministrator, models.ChatMemberTypeMember
	h.advance(time.Minute)
	probeTime := h.now().Unix()
	h.inspectProbeRequest(h.startReportedProbe(id), id, deliveryProbeChat(id, models.ChatTypeSupergroup))
	h.inspectProbeRequest(h.nextRequest("getChatMember"), id, `{"status":"administrator","user":{"id":44,"is_bot":true}}`)
	h.inspectProbeRequest(h.nextRequest("getChatAdministrators"), id, runtimeProbeOwner)
	h.settleEffects(id)
	want := h.snapshot(id)
	if want.State != Degraded || want.EverActive || want.UpdatedAt != probeTime {
		t.Fatalf("Probe did not record a never-active degraded chat: %+v", want)
	}
	h.assertNoRequest()

	h.advance(time.Minute)
	h.apply(runtimeUpdate(id, 1, date, member, admin, false))
	h.settleEffects(id)
	want.Watermark.Date, want.Watermark.ID = date, 1
	assertRuntimePurgeState(h, id, want, true)
	h.assertNoRequest()

	h.apply(runtimeUpdate(id, 3, date, admin, admin, false))
	h.settleEffects(id)
	want.Watermark.ID = 3
	want.EverActive = true
	assertRuntimePurgeState(h, id, want, true)
	h.assertNoRequest()
}

type runtimeCountedStore struct {
	*store.Store
	opErrors *atomic.Int32
}

func (s runtimeCountedStore) Write(op store.Op, done func(error)) error {
	return s.Store.Write(op, func(err error) {
		if _, ok := errors.AsType[*store.OpError](err); ok {
			s.opErrors.Add(1)
		}
		done(err)
	})
}

func TestRuntimeProbeAbandonmentFreesSlotAndStartsPendingTransition(t *testing.T) {
	t.Parallel()
	const id = -10072
	var opErrors atomic.Int32
	h := newRuntimeHarness(t, runtimeOptions{
		beforeStart: func(h *runtimeHarness) { h.seedActive(id, 1) },
		configure: func(d *runtimeDeps) {
			d.Store = runtimeCountedStore{Store: d.Store.(*store.Store), opErrors: &opErrors}
		},
	})
	h.exec(`CREATE TRIGGER test_reject_probed_owner BEFORE UPDATE ON chats WHEN NEW.owner_id = 555
		BEGIN SELECT raise(ABORT, 'forced Probe failure'); END`)
	first := h.startReportedProbe(id)
	h.apply(runtimeUpdate(id, 2, h.now().Unix(), models.ChatMemberTypeAdministrator, models.ChatMemberTypeAdministrator, false))
	h.assertNoRequest()
	h.finishRequest(first, `{"type":"supergroup","title":"Old Probe title"}`)
	h.finishRequest(h.nextRequest("getChatMember"), runtimeProbeAdmin)
	h.finishRequest(h.nextRequest("getChatAdministrators"), runtimeProbeOwner)
	h.settleEffects(id)
	for attempt := int32(1); attempt <= 4; attempt++ {
		if got := opErrors.Load(); got != attempt {
			t.Fatalf("operation errors after attempt %d = %d", attempt, got)
		}
		if snap := h.snapshot(id); snap.State != Degraded || snap.OwnerID != 81 || snap.Title != "Initial title" {
			t.Fatalf("a failed Probe changed snapshot: %+v", snap)
		}
		if attempt < 4 {
			h.assertNoRequest()
			h.advance(5 * time.Second)
			h.tick()
			h.settleEffects(id)
		}
	}
	h.assertCounter(`yabot_chats_write_failures_total{outcome="op_error"}`, 4)
	h.assertCounter("yabot_chats_write_abandoned_total", 1)
	h.assertLog(slog.LevelError, "chat event abandoned after write failures", "chat_id", int64(id))
	replacement := h.nextRequest("getChat")
	if replacement.ChatID != id || h.runtimeTickets() != 1 {
		t.Fatalf("replacement Probe chat = %d, in-use tickets = %v", replacement.ChatID, h.runtimeTickets())
	}
	replacement.Done(sender.DroppedResult(sender.Shutdown, sender.ErrClosed))
	h.settleEffects(id)
	h.assertProbeTicket(0)
}

func TestRuntimeAbandonedJoinProbeGuidesFromCommittedStateAndFreesSlot(t *testing.T) {
	t.Parallel()
	const id = -10079
	var opErrors atomic.Int32
	h := newRuntimeHarness(t, runtimeOptions{
		configure: func(d *runtimeDeps) {
			d.Store = runtimeCountedStore{Store: d.Store.(*store.Store), opErrors: &opErrors}
		},
	})
	h.exec(`CREATE TRIGGER test_reject_owner BEFORE UPDATE ON chats WHEN NEW.owner_id = 555
		BEGIN SELECT raise(ABORT, 'forced Probe failure'); END`)
	h.apply(runtimeUpdate(id, 1, h.now().Unix(), models.ChatMemberTypeLeft, models.ChatMemberTypeMember, false))
	committed := h.snapshot(id)
	h.finishRequest(h.nextRequest("getChat"), `{"type":"supergroup","title":"Probe title","guard_bot":{"id":44,"is_bot":true},"join_by_request":true}`)
	h.finishRequest(h.nextRequest("getChatMember"), runtimeProbeAdmin)
	h.finishRequest(h.nextRequest("getChatAdministrators"), runtimeProbeOwner)
	h.settleEffects(id)
	for range 3 {
		h.assertNoRequest()
		h.advance(5 * time.Second)
		h.tick()
		h.settleEffects(id)
	}
	if got := opErrors.Load(); got != 4 {
		t.Fatalf("Probe attempts = %d, want 4", got)
	}
	if got := h.snapshot(id); got != committed || got.State != Onboarding {
		t.Fatalf("abandoned Probe changed the committed join: %+v", got)
	}
	guide := h.nextRequest("sendMessage")
	payload := h.finishRequest(guide, `{"message_id":1}`)
	var body string
	if err := json.Unmarshal(payload["text"], &body); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"chats.onboarding.guard_unknown", "chats.onboarding.missing_invite"} {
		if want := h.catalog.HTML("zh-Hans", key, nil); !strings.Contains(body, want) {
			t.Errorf("guide after abandonment omitted %q: %q", want, body)
		}
	}
	if stale := h.catalog.HTML("zh-Hans", "chats.onboarding.join_by_request", nil); strings.Contains(body, stale) {
		t.Fatalf("guide included a fact from the abandoned Probe: %q", body)
	}
	h.settleEffects(id)
	h.assertProbeTicket(0)
	h.assertNoRequest()
	h.advance(ProbeInterval)
	if req := h.startReportedProbe(id); req.ChatID != id {
		t.Fatalf("abandoned Probe blocked the next trigger: chat=%d", req.ChatID)
	}
}

func TestRuntimeProbeStaleFactsAndOwnerClaim(t *testing.T) {
	t.Parallel()
	const id = -10073
	for _, tc := range []struct {
		name      string
		makeClaim bool
		wantOwner int64
	}{
		{"stale facts still allow owner", false, 555},
		{"claim prevents stale owner", true, 42},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newRuntimeHarness(t, runtimeOptions{beforeStart: func(h *runtimeHarness) { h.seedActive(id, 1) }})
			first := h.startReportedProbe(id)
			h.apply(runtimeUpdate(id, 2, h.now().Unix(), models.ChatMemberTypeAdministrator, models.ChatMemberTypeAdministrator, true))
			if tc.makeClaim {
				ctx, cancel := context.WithTimeout(t.Context(), runtimeWait)
				defer cancel()
				if err := h.setOwner(ctx, id, tc.wantOwner); err != nil {
					t.Fatal(err)
				}
				if snap := h.snapshot(id); snap.OwnerID != tc.wantOwner {
					t.Fatalf("claim returned before snapshot updated: %+v", snap)
				}
			}
			h.finishRequest(first, `{"type":"supergroup","title":"Stale title"}`)
			h.finishRequest(h.nextRequest("getChatMember"), runtimeProbeAdmin)
			h.finishRequest(h.nextRequest("getChatAdministrators"), runtimeProbeOwner)
			h.settleEffects(id)
			h.assertCounter(`yabot_chats_probe_total{trigger="report_unknown",outcome="stale"}`, 1)
			h.assertChatOperation(id, ProbeStaleResult, "stale", slog.LevelInfo)
			if snap := h.snapshot(id); snap.OwnerID != tc.wantOwner || snap.Title != "Initial title" {
				t.Fatalf("stale Probe snapshot = %+v, expected owner %d", snap, tc.wantOwner)
			}
			var owner int64
			if err := h.store.Read().QueryRowContext(t.Context(), `SELECT owner_id FROM chats WHERE chat_id=?`, id).Scan(&owner); err != nil || owner != tc.wantOwner {
				t.Fatalf("owner on disk = %d, expected %d: %v", owner, tc.wantOwner, err)
			}
		})
	}
}

func TestRuntimeErasureScrubsProbeReplayAfterWriteFailure(t *testing.T) {
	t.Parallel()
	const id, userID = -10076, 555
	for _, tc := range []struct {
		name     string
		previous ChatState
		sqlVerb  string
	}{
		{"recordless", NoRecord, "INSERT"},
		{"removed", Removed, "UPDATE"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writes := make(chan struct{}, 4)
			h := newRuntimeHarness(t, runtimeOptions{
				configure: func(d *runtimeDeps) {
					actual := d.Store
					d.Store = maintenanceStore{Store: actual, write: func(op store.Op, done func(error)) error {
						err := actual.Write(op, done)
						select {
						case writes <- struct{}{}:
						default:
						}
						return err
					}}
				},
				beforeStart: func(h *runtimeHarness) {
					if tc.previous == Removed {
						h.seedActive(id, 1)
						h.exec(`UPDATE chats SET state='removed',bot_rights=0,removed_at=?,removed_reason='left',purge_after=? WHERE chat_id=?`,
							h.now().Unix(), h.now().Add(720*time.Hour).Unix(), id)
					}
				},
			})
			h.exec(`CREATE TRIGGER test_reject_recovery BEFORE ` + tc.sqlVerb + ` ON chats WHEN NEW.owner_id = 555
				BEGIN SELECT raise(ABORT, 'forced recovery failure'); END`)
			entered, release := make(chan struct{}), make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			t.Cleanup(unblock)
			blocked := make(chan error, 1)
			if err := h.store.Write(func(*sql.Tx) error {
				close(entered)
				<-release
				return nil
			}, func(err error) { blocked <- err }); err != nil {
				t.Fatal(err)
			}
			runtimeReceive(t, entered)
			h.finishRequest(h.startReportedProbe(id), `{"type":"supergroup","title":"Recovered title"}`)
			h.finishRequest(h.nextRequest("getChatMember"), runtimeProbeAdmin)
			h.finishRequest(h.nextRequest("getChatAdministrators"), runtimeProbeOwner)
			runtimeReceive(t, writes)
			erased := make(chan error, 1)
			go func() { erased <- h.eraseUser(t.Context(), userID) }()
			runtimeReceive(t, writes)
			unblock()
			if err := errors.Join(runtimeReceive(t, blocked), runtimeReceive(t, erased)); err != nil {
				t.Fatal(err)
			}
			h.settleEffects(id)
			prior, present := h.chats.State(id)
			if prior.State != tc.previous || present != (tc.previous != NoRecord) {
				t.Fatalf("failed recovery published state: %+v, %t", prior, present)
			}
			h.exec(`DROP TRIGGER test_reject_recovery`)
			h.advance(5 * time.Second)
			h.tick()
			h.settleEffects(id)
			if after := h.snapshot(id); after.State != Active || after.OwnerID != 0 || after.Title != "Recovered title" {
				t.Fatalf("recovery replay restored erased owner or lost the transition: %+v", after)
			}
			h.nextRequest("sendMessage").Done(sender.Result{Outcome: telegram.Outcome{Class: telegram.OK}})
			assertNoStoredChatIdentity(t, h, userID)
		})
	}
}

func (h *runtimeHarness) refreshAsync(chatID int64) <-chan time.Duration {
	returned := make(chan time.Duration, 1)
	go func() {
		started := time.Now()
		h.chats.RefreshForView(h.t.Context(), chatID)
		returned <- time.Since(started)
	}()
	return returned
}

func (h *runtimeHarness) refresh(chatID int64) time.Duration {
	h.t.Helper()
	return runtimeReceive(h.t, h.refreshAsync(chatID))
}

func (h *runtimeHarness) assertWaiting(returned <-chan time.Duration) {
	h.t.Helper()
	select {
	case <-returned:
		h.t.Fatal("page refresh returned before the Probe finished")
	default:
	}
}

func (h *runtimeHarness) awaitCounter(name string, value uint64) {
	h.t.Helper()
	deadline := time.Now().Add(runtimeWait)
	for h.metrics.GetOrCreateCounter(name).Get() != value {
		if time.Now().After(deadline) {
			h.t.Fatalf("%s did not reach %d", name, value)
		}
		time.Sleep(time.Millisecond)
	}
}

func (h *runtimeHarness) probeWaiters(chatID int64) int {
	h.t.Helper()
	count := make(chan int, 1)
	if err := h.dispatcher.Submit(keyOf(chatID), func(_ context.Context, sh *dispatch.Shard) {
		count <- len(h.chats.local(sh).probeWaits)
	}); err != nil {
		h.t.Fatal(err)
	}
	return runtimeReceive(h.t, count)
}

func TestRuntimeRefreshForViewReturnsGuardAssignmentBothWays(t *testing.T) {
	t.Parallel()
	const id int64 = -100715
	h := newRuntimeHarness(t, runtimeOptions{tickets: 1, beforeStart: func(h *runtimeHarness) { h.seedActive(id, 1) }})
	if h.snapshot(id).GuardAssigned {
		t.Fatal("seeded chat already has the guard assigned")
	}
	returned := h.refreshAsync(id)
	request := h.nextRequest("getChat")
	h.assertWaiting(returned)
	h.inspectProbeRequest(request, id, `{"id":-100715,"type":"supergroup","title":"Initial title","guard_bot":{"id":44,"is_bot":true}}`)
	h.inspectProbeRequest(h.nextRequest("getChatMember"), id, runtimeProbeAdmin)
	h.inspectProbeRequest(h.nextRequest("getChatAdministrators"), id, `[{"status":"creator","user":{"id":81}}]`)
	runtimeReceive(t, returned)
	if snap := h.snapshot(id); !snap.GuardAssigned || snap.State != Active || snap.OwnerID != 81 {
		t.Fatalf("page refresh returned before the Probe result was visible: %+v", snap)
	}
	var stored bool
	if err := h.store.Read().QueryRowContext(t.Context(), `SELECT guard_assigned FROM chats WHERE chat_id=?`, id).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if !stored {
		t.Fatal("guard assignment was not persisted")
	}
	// Waiters wake when the snapshot is published; the outcome metric follows in the same shard turn.
	h.barrier(id)
	h.assertCounter(`yabot_chats_probe_total{trigger="viewed",outcome="ok"}`, 1)

	// Unassigning sends no update either, so the next view must clear the flag.
	h.advance(5 * time.Second)
	returned = h.refreshAsync(id)
	h.inspectProbeRequest(h.nextRequest("getChat"), id, `{"id":-100715,"type":"supergroup","title":"Initial title"}`)
	h.inspectProbeRequest(h.nextRequest("getChatMember"), id, runtimeProbeAdmin)
	h.inspectProbeRequest(h.nextRequest("getChatAdministrators"), id, `[{"status":"creator","user":{"id":81}}]`)
	runtimeReceive(t, returned)
	if snap := h.snapshot(id); snap.GuardAssigned {
		t.Fatalf("guard still assigned after the page refresh saw none: %+v", snap)
	}
	if err := h.store.Read().QueryRowContext(t.Context(), `SELECT guard_assigned FROM chats WHERE chat_id=?`, id).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if stored {
		t.Fatal("guard unassignment was not persisted")
	}
	h.assertNoRequest()
	if waiters := h.probeWaiters(id); waiters != 0 {
		t.Fatalf("%d Probe waiters left", waiters)
	}
}

// dropViewedProbe fails the three requests that a page refresh sends at once.
func (h *runtimeHarness) dropViewedProbe(chatID int64) {
	h.t.Helper()
	for _, method := range []string{"getChat", "getChatMember", "getChatAdministrators"} {
		request := h.nextRequest(method)
		if request.ChatID != chatID {
			h.t.Fatalf("page refresh probed %d, want %d", request.ChatID, chatID)
		}
		request.Done(sender.DroppedResult(sender.Expired, sender.ErrWouldMiss))
	}
}

func TestRuntimeRefreshForViewAsksAtOnce(t *testing.T) {
	t.Parallel()
	const id int64 = -100717
	methods := []string{"getChat", "getChatMember", "getChatAdministrators"}
	type testCase struct {
		name     string
		fail     string
		result   sender.Result
		reject   bool
		panics   bool
		order    []int // The answers arrive on three goroutines at once when empty.
		member   string
		title    string
		state    ChatState
		owner    int64
		reported []int64
	}
	cases := []testCase{
		{name: "administrators last", order: []int{0, 1, 2}, title: "Observed title", state: Active, owner: 555, reported: []int64{21}},
		{name: "administrators first", order: []int{2, 1, 0}, title: "Observed title", state: Active, owner: 555, reported: []int64{21}},
		{name: "together", title: "Observed title", state: Active, owner: 555, reported: []int64{21}},
		{name: "bot left", member: runtimeProbeLeft, title: "Observed title", state: Removed, owner: 81},
		{name: "chat gone", fail: "getChat", title: "Initial title", state: Removed, owner: 81,
			result: sender.Result{Outcome: telegram.Outcome{Class: telegram.Done, Reason: telegram.ChatGone}}},
	}
	for _, method := range methods {
		title := "Observed title"
		if method == "getChat" {
			title = "Initial title"
		}
		failed := testCase{fail: method, title: title, state: Active, owner: 81,
			result: sender.DroppedResult(sender.Shutdown, sender.ErrClosed)}
		failed.name = method + " dropped"
		rejected, panicked := failed, failed
		rejected.name, rejected.reject = method+" rejected", true
		panicked.name, panicked.panics = method+" panicked", true
		cases = append(cases, failed, rejected, panicked)
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reports := make(chan []int64, len(methods))
			h := newRuntimeHarness(t, runtimeOptions{
				tickets:     1,
				beforeStart: func(h *runtimeHarness) { h.seedActive(id, 1) },
				configure: func(d *runtimeDeps) {
					d.ObserveAdmins = func(_ int64, admins []int64, _ erasure.Mark, _ func() bool) { reports <- admins }
				},
			})
			h.sender.mu.Lock()
			if tc.reject {
				h.sender.reject = tc.fail
			}
			if tc.panics {
				h.sender.panicOn = tc.fail
			}
			h.sender.mu.Unlock()
			payloads := map[string]string{
				"getChat":               `{"id":-100717,"type":"supergroup","title":"Observed title"}`,
				"getChatMember":         cmp.Or(tc.member, runtimeProbeAdmin),
				"getChatAdministrators": `[{"status":"administrator","user":{"id":21},"can_restrict_members":true},{"status":"creator","user":{"id":555}}]`,
			}
			returned := h.refreshAsync(id)
			// Every request must arrive before any answer. The answers are prepared here and delivered below.
			var answers []func()
			for _, method := range methods {
				if method == tc.fail && (tc.reject || tc.panics) {
					continue
				}
				request := h.nextRequest(method)
				if method == tc.fail {
					answers = append(answers, func() { request.Done(tc.result) })
					continue
				}
				var result sender.Result
				prepared := request
				prepared.Done = func(r sender.Result) { result = r }
				h.inspectProbeRequest(prepared, id, payloads[method])
				answers = append(answers, func() { request.Done(result) })
			}
			h.assertWaiting(returned)
			h.assertProbeTicket(1)
			if len(tc.order) == 0 {
				start := make(chan struct{})
				var wg sync.WaitGroup
				for _, answer := range answers {
					wg.Go(func() { <-start; answer() })
				}
				close(start)
				wg.Wait()
			} else {
				for n, i := range tc.order {
					if n == len(tc.order)-1 {
						h.assertWaiting(returned)
						h.assertProbeTicket(1)
					}
					answers[i]()
				}
			}
			runtimeReceive(t, returned)
			h.settleEffects(id)
			h.assertProbeTicket(0)
			if snap := h.snapshot(id); snap.Title != tc.title || snap.State != tc.state || snap.OwnerID != tc.owner {
				t.Fatalf("snapshot after the page refresh: %+v", snap)
			}
			close(reports)
			var reported [][]int64
			for admins := range reports {
				reported = append(reported, admins)
			}
			if tc.reported == nil && len(reported) != 0 || tc.reported != nil && (len(reported) != 1 || !slices.Equal(reported[0], tc.reported)) {
				t.Fatalf("administrator reports = %v, want a single %v or none if empty", reported, tc.reported)
			}
		})
	}
}

func TestRuntimeRefreshForViewRateLimit(t *testing.T) {
	t.Parallel()
	const id int64 = -100716
	h := newRuntimeHarness(t, runtimeOptions{tickets: 1, beforeStart: func(h *runtimeHarness) { h.seedActive(id, 1) }})
	returned := h.refreshAsync(id)
	h.dropViewedProbe(id)
	runtimeReceive(t, returned)

	h.advance(5*time.Second - time.Nanosecond)
	if elapsed := h.refresh(id); elapsed >= 2*time.Second {
		t.Fatalf("rate-limited page refresh waited %v", elapsed)
	}
	h.assertNoRequest()
	h.assertCounter(`yabot_chats_probe_total{trigger="viewed",outcome="rate_limited"}`, 1)

	// Letting administrators in must read them at once.
	refreshed := make(chan struct{}, 1)
	go func() {
		h.chats.RefreshAdmins(t.Context(), id)
		refreshed <- struct{}{}
	}()
	h.nextRequest("getChat").Done(sender.DroppedResult(sender.Expired, sender.ErrWouldMiss))
	runtimeReceive(t, refreshed)
	h.advance(5*time.Second - time.Nanosecond)

	// Page checks still count against the limit shared by the other triggers.
	h.chats.ReportOwnerStale(id)
	h.tick()
	h.barrier(id)
	h.assertNoRequest()
	h.assertCounter(`yabot_chats_probe_total{trigger="report_owner_stale",outcome="rate_limited"}`, 1)

	h.advance(time.Nanosecond)
	returned = h.refreshAsync(id)
	h.dropViewedProbe(id)
	runtimeReceive(t, returned)
}

func TestRuntimeRefreshForViewJoinsProbeInFlight(t *testing.T) {
	t.Parallel()
	const id int64 = -100718
	h := newRuntimeHarness(t, runtimeOptions{tickets: 1, beforeStart: func(h *runtimeHarness) { h.seedActive(id, 1) }})
	request := h.startReportedProbe(id)
	first := h.refreshAsync(id)
	h.awaitCounter(`yabot_chats_probe_total{trigger="viewed",outcome="in_flight"}`, 1)
	second := h.refreshAsync(id)
	h.awaitCounter(`yabot_chats_probe_total{trigger="viewed",outcome="in_flight"}`, 2)
	h.assertWaiting(first)
	h.assertWaiting(second)
	h.inspectProbeRequest(request, id, `{"id":-100718,"type":"supergroup","title":"Initial title","guard_bot":{"id":44,"is_bot":true}}`)
	h.inspectProbeRequest(h.nextRequest("getChatMember"), id, runtimeProbeAdmin)
	h.inspectProbeRequest(h.nextRequest("getChatAdministrators"), id, `[{"status":"creator","user":{"id":81}}]`)
	for _, returned := range []<-chan time.Duration{first, second} {
		if elapsed := runtimeReceive(t, returned); elapsed >= 2*time.Second {
			t.Fatalf("page refresh waited %v after the running Probe finished", elapsed)
		}
	}
	if snap := h.snapshot(id); !snap.GuardAssigned {
		t.Fatalf("page refresh returned before the running Probe was visible: %+v", snap)
	}
	h.barrier(id)
	h.assertNoRequest()
	h.assertCounter(`yabot_chats_probe_total{trigger="viewed",outcome="ok"}`, 0)
	h.assertCounter(`yabot_chats_probe_total{trigger="report_unknown",outcome="ok"}`, 1)
}

func TestRuntimeRefreshAdminsFollowsProbeInFlight(t *testing.T) {
	t.Parallel()
	const id int64 = -100722
	h := newRuntimeHarness(t, runtimeOptions{tickets: 1, beforeStart: func(h *runtimeHarness) { h.seedActive(id, 1) }})
	request := h.startReportedProbe(id)
	refreshed := make(chan struct{}, 1)
	go func() {
		h.chats.RefreshAdmins(t.Context(), id)
		refreshed <- struct{}{}
	}()
	for deadline := time.Now().Add(5 * time.Second); h.probeWaiters(id) == 0; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("RefreshAdmins did not wait for the running Probe")
		}
	}
	request.Done(sender.DroppedResult(sender.Expired, sender.ErrWouldMiss))
	runtimeReceive(t, refreshed)
	// The running Probe may have read the administrators before the owner let them in.
	h.nextRequest("getChat").Done(sender.DroppedResult(sender.Expired, sender.ErrWouldMiss))
	h.settleEffects(id)
	h.assertNoRequest()
}

func TestRuntimeRefreshForViewGivesUpOnStuckProbe(t *testing.T) {
	t.Parallel()
	const id int64 = -100719
	h := newRuntimeHarness(t, runtimeOptions{tickets: 1, beforeStart: func(h *runtimeHarness) { h.seedActive(id, 1) }})
	first := h.refreshAsync(id)
	request := h.nextRequest("getChat")
	second := h.refreshAsync(id)
	h.awaitCounter(`yabot_chats_probe_total{trigger="viewed",outcome="in_flight"}`, 1)
	for _, returned := range []<-chan time.Duration{first, second} {
		if elapsed := runtimeReceive(t, returned); elapsed < 2*time.Second || elapsed >= 3*time.Second {
			t.Fatalf("page refresh gave up after %v", elapsed)
		}
	}
	if snap := h.snapshot(id); snap.GuardAssigned {
		t.Fatalf("page refresh changed the snapshot without a Probe result: %+v", snap)
	}
	if waiters := h.probeWaiters(id); waiters != 1 {
		t.Fatalf("page refreshes registered %d Probe waits, want one shared wait", waiters)
	}

	h.inspectProbeRequest(request, id, `{"id":-100719,"type":"supergroup","title":"Initial title","guard_bot":{"id":44,"is_bot":true}}`)
	h.inspectProbeRequest(h.nextRequest("getChatMember"), id, runtimeProbeAdmin)
	h.inspectProbeRequest(h.nextRequest("getChatAdministrators"), id, `[{"status":"creator","user":{"id":81}}]`)
	h.settleEffects(id)
	if snap := h.snapshot(id); !snap.GuardAssigned {
		t.Fatalf("late Probe result was not applied: %+v", snap)
	}
	if waiters := h.probeWaiters(id); waiters != 0 {
		t.Fatalf("%d Probe waiters left after the Probe finished", waiters)
	}
}

func TestRuntimeRefreshForViewGivesUpOnBusyChat(t *testing.T) {
	t.Parallel()
	const id int64 = -100721
	h := newRuntimeHarness(t, runtimeOptions{tickets: 1, beforeStart: func(h *runtimeHarness) { h.seedActive(id, 1) }})
	unblock := blockMaintenanceWriter(t, h)
	// The update holds the chat's key on the stalled write, so the page check is deferred.
	receipt := h.update(runtimeUpdate(id, 2, h.now().Unix(), models.ChatMemberTypeAdministrator, models.ChatMemberTypeAdministrator, true))
	if elapsed := h.refresh(id); elapsed < 2*time.Second || elapsed >= 3*time.Second {
		t.Fatalf("page refresh of a busy chat returned after %v", elapsed)
	}
	if waiters := h.probeWaiters(id); waiters != 0 {
		t.Fatalf("page refresh registered %d Probe waits before its event ran", waiters)
	}
	h.assertNoRequest()

	unblock()
	if err := receipt.Wait(runtimeWait); err != nil {
		t.Fatal(err)
	}
	h.inspectProbeRequest(h.nextRequest("getChat"), id, `{"id":-100721,"type":"supergroup","title":"Initial title","guard_bot":{"id":44,"is_bot":true}}`)
	h.inspectProbeRequest(h.nextRequest("getChatMember"), id, runtimeProbeAdmin)
	h.inspectProbeRequest(h.nextRequest("getChatAdministrators"), id, `[{"status":"creator","user":{"id":81}}]`)
	h.settleEffects(id)
	if snap := h.snapshot(id); !snap.GuardAssigned {
		t.Fatalf("deferred page check was not applied: %+v", snap)
	}
	if waiters := h.probeWaiters(id); waiters != 0 {
		t.Fatalf("%d Probe waiters left after the Probe finished", waiters)
	}
	h.assertCounter(`yabot_chats_probe_total{trigger="viewed",outcome="ok"}`, 1)
}

func TestRuntimeRefreshForViewIgnoresAbsentChats(t *testing.T) {
	t.Parallel()
	const removed, unknown int64 = -100717, -100720
	h := newRuntimeHarness(t, runtimeOptions{tickets: 1, beforeStart: func(h *runtimeHarness) {
		h.seedActive(removed, 1)
		h.exec(`UPDATE chats SET state='removed',removed_reason='left',removed_at=?,purge_after=? WHERE chat_id=?`,
			h.now().Unix(), h.now().Add(time.Hour).Unix(), removed)
	}})
	for _, id := range []int64{removed, unknown} {
		if elapsed := h.refresh(id); elapsed >= 2*time.Second {
			t.Fatalf("page refresh of absent chat %d waited %v", id, elapsed)
		}
	}
	h.assertNoRequest()
	for _, outcome := range []string{"rate_limited", "in_flight"} {
		h.assertCounter(fmt.Sprintf(`yabot_chats_probe_total{trigger="viewed",outcome=%q}`, outcome), 0)
	}
}

func TestRuntimeProbeReportsAdministratorsWhoMayBan(t *testing.T) {
	t.Parallel()
	const id = -10079
	type report struct {
		chatID int64
		admins []int64
		mark   erasure.Mark
		valid  func() bool
	}
	reports := make(chan report, 1)
	h := newRuntimeHarness(t, runtimeOptions{
		beforeStart: func(h *runtimeHarness) { h.seedActive(id, 1) },
		configure: func(d *runtimeDeps) {
			d.ObserveAdmins = func(chatID int64, admins []int64, mark erasure.Mark, valid func() bool) {
				reports <- report{chatID, admins, mark, valid}
			}
		},
	})
	h.inspectProbeRequest(h.startReportedProbe(id), id, `{"id":-10079,"type":"supergroup","title":"Observed title"}`)
	h.inspectProbeRequest(h.nextRequest("getChatMember"), id, runtimeProbeAdmin)
	admins := h.nextRequest("getChatAdministrators")
	h.erasure.Begin(21)()
	h.inspectProbeRequest(admins, id, `[
		{"status":"administrator","user":{"id":21},"can_restrict_members":true},
		{"status":"creator","user":{"id":555}},
		{"status":"administrator","user":{"id":22},"can_restrict_members":false},
		{"status":"administrator","user":{"id":23,"is_bot":true},"can_restrict_members":true},
		{"status":"administrator","user":{"id":24},"can_restrict_members":true}]`)
	h.settleEffects(id)
	got := <-reports
	if got.chatID != id || !slices.Equal(got.admins, []int64{21, 24}) || !got.valid() {
		t.Fatalf("report = chat %d, administrators %v, valid %t; want the two people who may ban", got.chatID, got.admins, got.valid())
	}
	if h.erasure.Clean(21, got.mark) {
		t.Error("the mark does not show an erasure that ran while the report was requested")
	}
	h.apply(runtimeUpdate(id, 2, h.now().Unix(), models.ChatMemberTypeAdministrator, models.ChatMemberTypeLeft, false))
	h.settleEffects(id)
	if h.snapshot(id).State != Removed || got.valid() {
		t.Errorf("report stays valid in state %s after the bot left", h.snapshot(id).State)
	}
	joinDeliveryChat(h, id, 3, models.ChatTypeSupergroup, true)
	if !h.snapshot(id).State.isPresent() || got.valid() {
		t.Errorf("report from before the bot left is valid in state %s after it came back", h.snapshot(id).State)
	}
}

func TestRuntimeAdministratorChangeStartsProbe(t *testing.T) {
	t.Parallel()
	const id, unknownID int64 = -100723, -100724
	const banning, limited, member, owner = `{"status":"administrator","user":{"id":9},"can_restrict_members":true}`,
		`{"status":"administrator","user":{"id":9},"can_restrict_members":false}`,
		`{"status":"member","user":{"id":9}}`, `{"status":"creator","user":{"id":9}}`
	h := newRuntimeHarness(t, runtimeOptions{beforeStart: func(h *runtimeHarness) { h.seedActive(id, 1) }})
	for i, tc := range []struct {
		name, before, after string
		chatID              int64
		probes              bool
		kind                string
	}{
		{"promoted", member, banning, id, true, ""},
		{"may ban now", limited, banning, id, true, ""},
		{"demoted", banning, member, id, true, ""},
		{"left as administrator", banning, `{"status":"left","user":{"id":9}}`, id, true, ""},
		{"ownership transferred", owner, banning, id, true, ""},
		{"new owner without the right before", limited, owner, id, true, ""},
		{"joined", `{"status":"left","user":{"id":9}}`, member, id, false, ""},
		{"other rights changed", banning, `{"status":"administrator","user":{"id":9},"can_restrict_members":true,"can_pin_messages":true}`, id, false, ""},
		{"promoted without the right", member, limited, id, false, ""},
		{"promoted in a basic group", member, banning, id, true, "group"},
		{"promoted in a channel", member, banning, id, false, "channel"},
		{"banned", member, `{"status":"kicked","user":{"id":9}}`, id, false, ""},
		{"unknown group", member, banning, unknownID, false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var update models.Update
			raw := fmt.Sprintf(`{"update_id":%d,"chat_member":{"chat":{"id":%d,"type":%q},"from":{"id":8},"date":1,"old_chat_member":%s,"new_chat_member":%s}}`,
				i+10, tc.chatID, cmp.Or(tc.kind, "supergroup"), tc.before, tc.after)
			if err := json.Unmarshal([]byte(raw), &update); err != nil {
				t.Fatal(err)
			}
			h.router.Accept(&update, h.now())
			h.barrier(tc.chatID)
			if tc.probes {
				h.nextRequest("getChat").Done(sender.DroppedResult(sender.Expired, sender.ErrWouldMiss))
			}
			h.settleEffects(tc.chatID)
			h.assertNoRequest()
		})
	}
}

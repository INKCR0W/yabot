package chats

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"

	"github.com/INKCR0W/yabot/internal/platform/sender"
	"github.com/INKCR0W/yabot/internal/platform/telegram"
	"github.com/INKCR0W/yabot/internal/tenant/contract"
	"github.com/INKCR0W/yabot/internal/tenant/notify"
)

func TestRuntimeBannedChatLeavesOnJoinAndProbe(t *testing.T) {
	t.Parallel()
	const id int64 = -100870
	h := newRuntimeHarness(t, runtimeOptions{configure: func(d *runtimeDeps) {
		d.Banned = func(chatID int64) bool { return chatID == id }
	}})
	var previousEpoch uint64
	for _, joinID := range []int64{1, 3} {
		joinDeliveryChat(h, id, joinID, models.ChatTypeSupergroup, true)
		joined := h.snapshot(id)
		if joined.State != Active || joined.MemberEpoch <= previousEpoch || joined.OwnerID != 0 || joined.Watermark.ID != joinID {
			t.Fatalf("banned chat after join = %+v", joined)
		}
		previousEpoch = joined.MemberEpoch
		probe, leave := bannedJoinRequests(h, id)
		finishBannedLeave(h, leave, id)
		h.settleEffects(id)
		assertRuntimePurgeState(h, id, joined, true)

		h.inspectProbeRequest(probe, id, deliveryProbeChat(id, models.ChatTypeSupergroup))
		h.inspectProbeRequest(h.nextRequest("getChatMember"), id, runtimeProbeAdmin)
		h.inspectProbeRequest(h.nextRequest("getChatAdministrators"), id, runtimeProbeOwner)
		leave = nextBannedLeave(h, id)
		confirmed := h.snapshot(id)
		if confirmed.OwnerID != 555 || confirmed.MemberEpoch != joined.MemberEpoch {
			t.Fatalf("banned chat after Probe = %+v, want owner 555 and epoch %d", confirmed, joined.MemberEpoch)
		}
		finishBannedLeave(h, leave, id)
		h.settleEffects(id)
		assertRuntimePurgeState(h, id, confirmed, true)
		h.assertNoRequest()

		h.apply(runtimeUpdate(id, joinID+1, h.now().Unix(), models.ChatMemberTypeAdministrator, models.ChatMemberTypeLeft, false))
		assertStoredPurgeRemoval(h, id, RemovedLeft, 30*24*time.Hour)
		h.assertNoRequest()
	}
}

func TestRuntimeEvictLeavesAnyLocalMembership(t *testing.T) {
	t.Parallel()
	const missing, removed, present int64 = -100871, -100872, -100873
	h := newRuntimeHarness(t, runtimeOptions{
		beforeStart: func(h *runtimeHarness) {
			seedRemovedForSweep(h, removed, h.now().Add(time.Hour).Unix())
			h.seedActive(present, 1)
		},
		configure: func(d *runtimeDeps) { d.Banned = func(int64) bool { return true } },
	})
	for _, tc := range []struct {
		name string
		id   int64
	}{
		{"missing", missing},
		{"removed", removed},
		{"present", present},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before, exists := h.chats.State(tc.id)
			version := h.chats.Version()
			h.chats.Evict(tc.id)
			finishBannedLeave(h, nextBannedLeave(h, tc.id), tc.id)
			h.settleEffects(tc.id)

			assertRuntimePurgeState(h, tc.id, before, exists)
			if got := h.chats.Version(); got != version {
				t.Errorf("view version after eviction = %d, want %d", got, version)
			}
			h.assertNoRequest()
		})
	}
}

func TestRuntimeBannedLeaveCancelsWhenUnbanned(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		wantCalls int
	}{
		{"while queued", 0},
		{"before retry", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			const id int64 = -100874
			var banned atomic.Bool
			banned.Store(true)
			h := newRuntimeHarness(t, runtimeOptions{configure: func(d *runtimeDeps) {
				d.Banned = func(chatID int64) bool { return chatID == id && banned.Load() }
			}})
			h.chats.Evict(id)
			queued := nextBannedLeave(h, id)
			if tc.wantCalls == 0 {
				banned.Store(false)
			}

			result := executeBannedLeaveWithRetry(t, queued, &banned, tc.wantCalls)
			queued.Done(result)
			h.settleEffects(id)
			h.assertCounter(`yabot_chats_banned_leave_total{outcome="canceled"}`, 1)
			h.assertLog(slog.LevelInfo, "banned chat leave canceled before execution", "chat_id", id)
			h.assertNoRequest()
			h.assertProbeTicket(0)
		})
	}
}

func executeBannedLeaveWithRetry(t *testing.T, request sender.Request, banned *atomic.Bool, wantCalls int) sender.Result {
	t.Helper()
	var result sender.Result
	synctest.Test(t, func(t *testing.T) {
		attempted := make(chan struct{})
		calls := 0
		upstream, err := bot.New("12345:test", bot.WithSkipGetMe(), bot.WithServerURL("https://telegram.test"),
			bot.WithHTTPClient(0, &http.Client{Transport: runtimeTransport(func(r *http.Request) (*http.Response, error) {
				calls++
				if !strings.HasSuffix(r.URL.Path, "/leaveChat") {
					t.Errorf("unexpected Telegram request %s", r.URL.Path)
				}
				status, body := http.StatusOK, `{"ok":true,"result":true}`
				if calls == 1 {
					close(attempted)
					status, body = http.StatusInternalServerError, `{"ok":false,"error_code":500,"description":"upstream failure"}`
				}
				return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
			})}))
		if err != nil {
			t.Fatal(err)
		}
		outbound, err := sender.New(sender.Deps{
			Bot: upstream, Workers: 1, CapInteractive: 1, CapBackground: 1, MessageRPS: 10, MessageBurst: 1, MessageWorkers: 1,
			ClassWeights: [4]int{1, 1, 1, 1}, ChatQueue: 1, MaxRetries: 1,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := outbound.Start(t.Context()); err != nil {
			t.Fatal(err)
		}
		defer runtimeStop(t, outbound.Stop)
		finished := make(chan sender.Result, 1)
		request.Done = func(result sender.Result) { finished <- result }
		if err := outbound.Enqueue(request); err != nil {
			t.Fatal(err)
		}
		if wantCalls != 0 {
			runtimeReceive(t, attempted)
			synctest.Wait()
			banned.Store(false)
		}
		result = runtimeReceive(t, finished)
		if calls != wantCalls || result.Attempts != wantCalls+1 || result.Outcome.Class != telegram.Unknown || result.Err == nil || result.Dropped != 0 {
			t.Fatalf("leave made %d Telegram calls and completed with %+v, want %d calls and then cancellation", calls, result, wantCalls)
		}
	})
	return result
}

func TestRuntimeBanDuringProbeAppliesResultAndLeaves(t *testing.T) {
	t.Parallel()
	const id int64 = -100878
	var banned atomic.Bool
	h := newRuntimeHarness(t, runtimeOptions{
		beforeStart: func(h *runtimeHarness) { h.seedActive(id, 1) },
		configure: func(d *runtimeDeps) {
			d.Banned = func(chatID int64) bool { return chatID == id && banned.Load() }
			d.Notifier = runtimeNotifier(func(n notify.Notice) { t.Errorf("banned chat sent a notice: %+v", n) })
		},
	})
	probe := h.startReportedProbe(id)
	banned.Store(true)
	h.chats.Evict(id)
	finishBannedLeave(h, nextBannedLeave(h, id), id)

	h.finishRequest(probe, deliveryProbeChat(id, models.ChatTypeSupergroup))
	finishDeliveryMembership(h, models.ChatMemberTypeAdministrator, false)
	finishBannedLeave(h, nextBannedLeave(h, id), id)
	h.settleEffects(id)
	if got := h.snapshot(id).State; got != Degraded {
		t.Errorf("state after the Probe = %s, want %s", got, Degraded)
	}
	h.assertNoRequest()
}

func TestRuntimeLateBannedLeaveFailureKeepsRejoinedChat(t *testing.T) {
	t.Parallel()
	const id int64 = -100879
	var banned atomic.Bool
	banned.Store(true)
	h := newRuntimeHarness(t, runtimeOptions{
		beforeStart: func(h *runtimeHarness) { h.seedActive(id, 1) },
		configure:   func(d *runtimeDeps) { d.Banned = func(chatID int64) bool { return chatID == id && banned.Load() } },
	})
	h.chats.Evict(id)
	leave := nextBannedLeave(h, id)
	h.apply(runtimeUpdate(id, 2, h.now().Unix(), models.ChatMemberTypeAdministrator, models.ChatMemberTypeLeft, false))
	banned.Store(false)
	joinDeliveryChat(h, id, 3, models.ChatTypeSupergroup, true)
	finishDeliveryProbe(h, id, models.ChatTypeSupergroup, models.ChatMemberTypeAdministrator, true)
	h.finishRequest(h.nextRequest("sendMessage"), `{"message_id":1}`)
	h.settleEffects(id)
	rejoined := h.snapshot(id)

	leave.Done(sender.Result{Outcome: telegram.Outcome{Class: telegram.Done, Reason: telegram.ChatGone}, Attempts: 1})
	h.settleEffects(id)
	assertRuntimePurgeState(h, id, rejoined, true)
	h.assertNoRequest()
}

func TestRuntimeBannedLeaveReportsMigration(t *testing.T) {
	t.Parallel()
	const id int64 = -100875
	h := newRuntimeHarness(t, runtimeOptions{
		beforeStart: func(h *runtimeHarness) { h.seedActive(id, 1) },
		configure:   func(d *runtimeDeps) { d.Banned = func(chatID int64) bool { return chatID == id } },
	})
	h.chats.Evict(id)
	h.finishRequestEnvelope(nextBannedLeave(h, id), runtimeMigrationEnvelope)
	h.settleEffects(id)

	assertStoredPurgeRemoval(h, id, RemovedMigrated, 30*24*time.Hour)
	if got := h.snapshot(id).MigratedTo; got != runtimeMigrationTarget {
		t.Errorf("migration target = %d, want %d", got, runtimeMigrationTarget)
	}
	if _, exists := h.chats.State(runtimeMigrationTarget); exists {
		t.Error("banned leave created a record for the migration destination")
	}
	h.assertNoRequest()
}

func TestRuntimeBannedLeavePreservesTheOwnersPurge(t *testing.T) {
	t.Parallel()
	const id int64 = -100876
	var banned atomic.Bool
	h := newRuntimeHarness(t, runtimeOptions{
		beforeStart: func(h *runtimeHarness) {
			h.seedActive(id, 1)
			seedPurgeSettings(h, id)
		},
		configure: func(d *runtimeDeps) {
			d.Banned = func(chatID int64) bool { return chatID == id && banned.Load() }
			d.Purgers = []contract.ChatPurger{d.Settings}
		},
	})
	failPurgeRequest(h, acceptRuntimePurge(h, id))
	h.settleEffects(id)
	assertStoredPurgeIntent(h, id, true)

	banned.Store(true)
	h.chats.Evict(id)
	eviction := nextBannedLeave(h, id)
	probe := h.startReportedProbe(id)
	h.inspectProbeRequest(probe, id, deliveryProbeChat(id, models.ChatTypeSupergroup))
	h.inspectProbeRequest(h.nextRequest("getChatMember"), id, runtimeProbeAdmin)
	h.inspectProbeRequest(h.nextRequest("getChatAdministrators"), id, purgeOriginalOwner)

	purge, ban := h.nextRequest("leaveChat"), h.nextRequest("leaveChat")
	if !purge.NoRetry {
		purge, ban = ban, purge
	}
	if !purge.NoRetry || purge.ChatID != id {
		t.Fatalf("accepted Probe did not retry the owner's purge: %+v", purge)
	}
	beforeLeave := h.snapshot(id)
	if !beforeLeave.PurgeRequested {
		t.Fatal("accepted Probe discarded the owner's purge intent")
	}
	finishBannedLeave(h, eviction, id)
	finishBannedLeave(h, ban, id)
	h.settleEffects(id)
	assertRuntimePurgeState(h, id, beforeLeave, true)

	h.finishRequestEnvelope(purge, runtimeChatGoneEnvelope)
	h.settleEffects(id)
	assertStoredPurgeRemoval(h, id, RemovedByPurge, 0)
	if n, err := h.janitor["chats_purge"].run(t.Context()); n != 1 || err != nil {
		t.Fatalf("purge cleared %d chats, want 1, error = %v", n, err)
	}
	assertRuntimePurgeState(h, id, ChatSnapshot{}, false)
	var settingsRows int
	err := h.store.Read().QueryRowContext(t.Context(), `SELECT count(*) FROM chat_settings WHERE chat_id = ?`, id).Scan(&settingsRows)
	if err != nil || settingsRows != 0 {
		t.Fatalf("purged chat has %d settings rows, error = %v", settingsRows, err)
	}
	h.assertNoRequest()
}

func TestRuntimeUnbannedRejoinPreservesDataDuringPurgeSweep(t *testing.T) {
	t.Parallel()
	const id int64 = -100877
	var banned atomic.Bool
	banned.Store(true)
	sweepEntered := make(chan struct{})
	resumeSweep := make(chan struct{})
	h := newRuntimeHarness(t, runtimeOptions{
		beforeStart: func(h *runtimeHarness) {
			h.seedActive(id, 1)
			seedSettingsAndAudit(h, id)
		},
		configure: func(d *runtimeDeps) {
			d.Banned = func(chatID int64) bool { return chatID == id && banned.Load() }
			registry := d.Settings
			d.Purgers = []contract.ChatPurger{runtimePurger(func(ctx context.Context, chatID int64, valid func() bool) error {
				close(sweepEntered)
				select {
				case <-resumeSweep:
					return registry.PurgeChat(ctx, chatID, valid)
				case <-ctx.Done():
					return ctx.Err()
				}
			})}
		},
	})
	h.chats.Evict(id)
	finishBannedLeave(h, nextBannedLeave(h, id), id)
	h.apply(runtimeUpdate(id, 2, h.now().Unix(), models.ChatMemberTypeAdministrator, models.ChatMemberTypeLeft, false))
	removed := h.snapshot(id)
	h.advance(30 * 24 * time.Hour)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	swept := make(chan error, 1)
	go func() {
		n, err := h.janitor["chats_purge"].run(ctx)
		if err == nil && n != 0 {
			err = fmt.Errorf("purge cleared %d chats, want 0", n)
		}
		swept <- err
	}()
	runtimeReceive(t, sweepEntered)

	banned.Store(false)
	joinDeliveryChat(h, id, 3, models.ChatTypeSupergroup, true)
	close(resumeSweep)
	if err := runtimeReceive(t, swept); err != nil {
		t.Fatal(err)
	}
	h.inspectProbeRequest(h.nextRequest("getChat"), id, deliveryProbeChat(id, models.ChatTypeSupergroup))
	h.inspectProbeRequest(h.nextRequest("getChatMember"), id, runtimeProbeAdmin)
	h.inspectProbeRequest(h.nextRequest("getChatAdministrators"), id, runtimeProbeOwner)
	h.finishRequest(h.nextRequest("sendMessage"), `{"message_id":1}`)
	h.settleEffects(id)
	assertRemovedPeriodicRecovery(h, id, removed.MemberEpoch, Active)
	assertRecoveredSettingsAndAudit(h, id)
	h.assertNoRequest()
}

func bannedJoinRequests(h *runtimeHarness, id int64) (sender.Request, sender.Request) {
	h.t.Helper()
	probe := runtimeReceive(h.t, h.sender.requests)
	leave := runtimeReceive(h.t, h.sender.requests)
	if probe.Method == "leaveChat" {
		probe, leave = leave, probe
	}
	if probe.Method != "getChat" {
		h.t.Fatalf("join queued %q, want Probe's getChat", probe.Method)
	}
	assertBannedLeave(h.t, leave, id)
	return probe, leave
}

func nextBannedLeave(h *runtimeHarness, id int64) sender.Request {
	h.t.Helper()
	request := h.nextRequest("leaveChat")
	assertBannedLeave(h.t, request, id)
	return request
}

func assertBannedLeave(t *testing.T, request sender.Request, id int64) {
	t.Helper()
	if request.Method != "leaveChat" || request.ChatID != id || request.Class != sender.Background || request.NoRetry || !request.Deadline.IsZero() {
		t.Fatalf("banned leave = method %s, chat %d, class %s, NoRetry %t, deadline %v", request.Method,
			request.ChatID, request.Class, request.NoRetry, request.Deadline)
	}
}

func finishBannedLeave(h *runtimeHarness, request sender.Request, id int64) {
	h.t.Helper()
	payload := h.finishRequest(request, "true")
	if got := string(payload["chat_id"]); got != strconv.FormatInt(id, 10) {
		h.t.Fatalf("leaveChat payload chat_id = %s, want %d", got, id)
	}
}

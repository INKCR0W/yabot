package chats

import (
	"context"
	"database/sql"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-telegram/bot/models"

	"github.com/INKCR0W/yabot/internal/platform/dispatch"
	"github.com/INKCR0W/yabot/internal/platform/janitor"
	"github.com/INKCR0W/yabot/internal/platform/sender"
	"github.com/INKCR0W/yabot/internal/platform/telegram"
	"github.com/INKCR0W/yabot/internal/tenant/contract"
)

const (
	recoveredProbeChat = `{"type":"channel","title":"Updated title","guard_bot":{"id":44,"is_bot":true},"join_by_request":true}`
	recoveredAuditDiff = `{"language":{"old":"auto","new":"en"}}`
)

func TestRuntimePeriodicProbeSelectsRemovedChatsOnlyDuringRetention(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		offset time.Duration
		want   int
	}{
		{"before deadline", time.Second, 1},
		{"at deadline", 0, 0},
		{"after deadline", -time.Second, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const id = -100505
			h := newRuntimeHarness(t, runtimeOptions{beforeStart: func(h *runtimeHarness) {
				seedRemovedForSweep(h, id, h.now().Add(tc.offset).Unix())
			}})
			before := h.snapshot(id)
			if n, err := h.janitor["chats_probe"].run(t.Context()); n != tc.want || err != nil {
				t.Fatalf("periodic run selected %d chats, want %d, error = %v", n, tc.want, err)
			}
			if tc.want == 1 {
				req := h.nextRequest("getChat")
				if req.ChatID != id {
					t.Fatalf("periodic probe chat = %d, want %d", req.ChatID, id)
				}
				req.Done(sender.Result{Outcome: telegram.Outcome{Class: telegram.Forbidden}})
			}
			h.settleEffects(id)
			h.assertNoRequest()
			assertRuntimePurgeState(h, id, before, true)
		})
	}
}

func TestRuntimeExpiredQueuedPeriodicProbeDoesNotBlockMemberUpdate(t *testing.T) {
	t.Parallel()
	const id = -100506
	h := newRuntimeHarness(t, runtimeOptions{tickets: 1, beforeStart: func(h *runtimeHarness) {
		seedRemovedForSweep(h, id, h.now().Add(time.Second).Unix())
	}})
	before := h.snapshot(id)
	key := keyOf(id)
	tickets := make(chan dispatch.Ticket, 1)
	if err := h.dispatcher.Submit(key, func(_ context.Context, sh *dispatch.Shard) {
		sh.Hold(key)
		ticket, ok := sh.Admit()
		if !ok {
			t.Error("could not reserve the available dispatcher ticket")
			return
		}
		tickets <- ticket
	}); err != nil {
		t.Fatal(err)
	}
	ticket := runtimeReceive(t, tickets)
	release := sync.OnceFunc(ticket.Cancel)
	t.Cleanup(release)
	if n, err := h.janitor["chats_probe"].run(t.Context()); n != 1 || err != nil {
		t.Fatalf("periodic run selected %d chats, want 1, error = %v", n, err)
	}
	h.barrier(id)
	h.assertNoRequest()
	h.advance(time.Second)
	if err := h.dispatcher.Submit(key, func(_ context.Context, sh *dispatch.Shard) { sh.Release(key) }); err != nil {
		t.Fatal(err)
	}
	h.barrier(id)
	// A repeated update at the committed watermark can settle without a ticket.
	receipt := h.update(runtimeUpdate(id, 1, before.RemovedAt, models.ChatMemberTypeMember, models.ChatMemberTypeLeft, false))
	h.barrier(id)
	if err := receipt.Wait(0); err != nil {
		t.Fatalf("settle repeated left update after the expired candidate: %v", err)
	}
	h.assertNoRequest()
	assertRuntimePurgeState(h, id, before, true)

	release()
	h.chats.ReportUnknown(id)
	h.tick()
	req := h.nextRequest("getChat")
	if req.ChatID != id {
		t.Fatalf("reported probe chat = %d, want %d", req.ChatID, id)
	}
	req.Done(sender.Result{Outcome: telegram.Outcome{Class: telegram.Forbidden}})
	h.settleEffects(id)
}

func TestRuntimePeriodicProbeExpiringDuringAdmissionReturnsPermit(t *testing.T) {
	t.Parallel()
	const expiredID, nextID = -100510, -100509
	const remaining = time.Second
	var advanceOnAdmission atomic.Bool
	var h *runtimeHarness
	h = newRuntimeHarness(t, runtimeOptions{
		tickets: 1,
		beforeStart: func(h *runtimeHarness) {
			seedRemovedForSweep(h, expiredID, h.now().Add(remaining).Unix())
			h.seedActive(nextID, 1)
		},
		configure: func(d *Deps) {
			now := d.Now
			d.Now = func() time.Time {
				if advanceOnAdmission.Load() && h.runtimeTickets() > 0 && advanceOnAdmission.CompareAndSwap(true, false) {
					h.advance(remaining)
				}
				return now()
			}
		},
	})
	key := keyOf(expiredID)
	if err := h.dispatcher.Submit(key, func(_ context.Context, sh *dispatch.Shard) { sh.Hold(key) }); err != nil {
		t.Fatal(err)
	}
	job := h.janitor["chats_probe"]
	if n, err := job.run(t.Context()); n != 1 || err != nil {
		t.Fatalf("first periodic run selected %d chats, want 1, error = %v", n, err)
	}
	h.barrier(expiredID)
	h.assertNoRequest()
	advanceOnAdmission.Store(true)
	if err := h.dispatcher.Submit(key, func(_ context.Context, sh *dispatch.Shard) { sh.Release(key) }); err != nil {
		t.Fatal(err)
	}
	h.barrier(expiredID)
	h.assertNoRequest()
	h.assertProbeTicket(0)

	h.advance(job.every)
	if n, err := job.run(t.Context()); n != 1 || err != nil {
		t.Fatalf("next periodic run selected %d chats, want 1, error = %v", n, err)
	}
	h.barrier(nextID)
	select {
	case req := <-h.sender.requests:
		if req.Method != "getChat" || req.ChatID != nextID {
			t.Fatalf("next periodic request = %s for %d, want getChat for %d", req.Method, req.ChatID, nextID)
		}
		req.Done(sender.DroppedResult(sender.Busy, sender.ErrBusy))
	default:
		t.Fatalf("next periodic run did not enqueue getChat for %d", nextID)
	}
	h.settleEffects(nextID)
}

func TestRuntimePeriodicProbeExpiringWithoutTicketDoesNotBlockMemberUpdate(t *testing.T) {
	t.Parallel()
	const id = -100511
	const remaining = time.Second
	var readsUntilExpiry atomic.Int32
	var h *runtimeHarness
	h = newRuntimeHarness(t, runtimeOptions{
		tickets: 1,
		beforeStart: func(h *runtimeHarness) {
			seedRemovedForSweep(h, id, h.now().Add(remaining).Unix())
		},
		configure: func(d *Deps) {
			now := d.Now
			d.Now = func() time.Time {
				sampled := now()
				if readsUntilExpiry.Load() > 0 && readsUntilExpiry.Add(-1) == 0 {
					h.advance(2 * remaining)
				}
				return sampled
			}
		},
	})
	before := h.snapshot(id)
	releases := make(chan func(), 1)
	if err := h.dispatcher.Submit(keyOf(id), func(_ context.Context, sh *dispatch.Shard) {
		ticket, ok := sh.Admit()
		if !ok {
			releases <- nil
			return
		}
		releases <- ticket.Cancel
	}); err != nil {
		t.Fatal(err)
	}
	release := runtimeReceive(t, releases)
	if release == nil {
		t.Fatal("could not reserve the available dispatcher ticket")
	}
	defer release()

	// Selection and event setup sample the clock before the first admission deadline check.
	readsUntilExpiry.Store(3)
	if n, err := h.janitor["chats_probe"].run(t.Context()); n != 1 || err != nil {
		t.Fatalf("periodic run selected %d chats, want 1, error = %v", n, err)
	}
	h.barrier(id)
	if now := h.now().Unix(); now <= before.PurgeAfter {
		t.Fatalf("clock after periodic probe = %d, want past retention deadline %d", now, before.PurgeAfter)
	}
	h.assertNoRequest()

	order := before.Watermark
	receipt := h.update(runtimeUpdate(id, order.ID, order.Date, models.ChatMemberTypeMember, models.ChatMemberTypeLeft, false))
	h.barrier(id)
	if err := receipt.Wait(0); err != nil {
		t.Fatalf("settle repeated left update after periodic probe expired with no ticket: %v", err)
	}
	h.assertCounter(`yabot_dispatch_stale_updates_total{route="my_chat_member"}`, 1)
	h.assertNoRequest()
}

func TestRuntimePeriodicProbeRetrySkipsRemovedChatAtDeadline(t *testing.T) {
	t.Parallel()
	const id = -100507
	h := newRuntimeHarness(t, runtimeOptions{tickets: 1, beforeStart: func(h *runtimeHarness) {
		seedRemovedForSweep(h, id, h.now().Add(time.Second).Unix())
	}})
	tickets := make(chan dispatch.Ticket, 1)
	if err := h.dispatcher.Submit(keyOf(id), func(_ context.Context, sh *dispatch.Shard) {
		ticket, ok := sh.Admit()
		if !ok {
			t.Error("could not reserve the available dispatcher ticket")
		}
		tickets <- ticket
	}); err != nil {
		t.Fatal(err)
	}
	ticket := runtimeReceive(t, tickets)
	release := sync.OnceFunc(ticket.Cancel)
	t.Cleanup(release)
	if n, err := h.janitor["chats_probe"].run(t.Context()); n != 1 || err != nil {
		t.Fatalf("periodic run selected %d chats, want 1, error = %v", n, err)
	}
	h.barrier(id)
	h.assertNoRequest()
	h.assertCounter(`yabot_chats_overload_total{source="sender_ticket"}`, 1)
	release()
	h.advance(time.Second)
	h.tick()
	h.barrier(id)
	h.assertNoRequest()
}

func TestRuntimeRestartClearsPurgedChatAfterPeriodicProbeRuns(t *testing.T) {
	t.Parallel()
	const id = -100508
	dir := runtimeStoreDir(t)
	var deadline int64
	if !t.Run("purge before stop", func(t *testing.T) {
		h := newRuntimeHarness(t, runtimeOptions{
			storeDir: dir,
			migrate:  true,
			beforeStart: func(h *runtimeHarness) {
				h.seedActive(id, 1)
				seedSettingsAndAudit(h, id)
			},
		})
		leave := acceptRuntimePurge(h, id)
		h.finishRequest(leave, "true")
		h.settleEffects(id)
		deadline = h.now().Unix()
		if got := h.snapshot(id); got.State != Removed || got.PurgeAfter != deadline {
			t.Fatalf("purged chat = %+v, want removed with deadline %d", got, deadline)
		}
	}) {
		return
	}

	synctest.Test(t, func(t *testing.T) {
		var j *janitor.Janitor
		h := newRuntimeHarness(t, runtimeOptions{
			storeDir: dir,
			migrate:  true,
			configure: func(d *Deps) {
				j = janitor.New(janitor.Deps{Metrics: d.Metrics, Log: d.Log})
				d.Janitor = j
				d.Purgers = []contract.ChatPurger{d.Settings}
			},
		})
		before := h.snapshot(id)
		if before.State != Removed || before.PurgeAfter != deadline {
			t.Fatalf("reloaded chat = %+v, want removed with deadline %d", before, deadline)
		}
		if err := j.Start(t.Context()); err != nil {
			t.Fatal(err)
		}
		defer runtimeStop(t, j.Stop)

		const periodicDelay = 5 * time.Second
		h.advance(periodicDelay)
		time.Sleep(periodicDelay)
		synctest.Wait()
		h.assertCounter(`yabot_janitor_runs_total{task="chats_probe"}`, 1)
		h.assertCounter(`yabot_janitor_runs_total{task="chats_purge"}`, 0)
		h.assertCounter(`yabot_janitor_rows_total{task="chats_probe"}`, 0)
		h.assertNoRequest()
		assertRuntimePurgeState(h, id, before, true)
		assertRecoveredSettingsAndAudit(h, id)

		h.advance(time.Minute - periodicDelay)
		time.Sleep(time.Minute - periodicDelay)
		synctest.Wait()
		h.assertCounter(`yabot_janitor_rows_total{task="chats_purge"}`, 1)
		h.assertNoRequest()
		assertRuntimePurgeState(h, id, ChatSnapshot{}, false)
		var settings, audit int
		err := h.store.Read().QueryRowContext(t.Context(), `SELECT
			(SELECT count(*) FROM chat_settings WHERE chat_id = ?),
			(SELECT count(*) FROM settings_audit WHERE chat_id = ?)`, id, id).Scan(&settings, &audit)
		if err != nil || settings != 0 || audit != 0 {
			t.Fatalf("remaining settings rows = %d, audit rows = %d, error = %v", settings, audit, err)
		}
	})
}

func TestRuntimePeriodicProbeLeavesRemovedRecordUnchanged(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		method  string
		outcome telegram.Outcome
	}{
		{"chat gone", "getChat", telegram.Outcome{Class: telegram.Done, Reason: telegram.ChatGone}},
		{"forbidden", "getChatAdministrators", telegram.Outcome{Class: telegram.Forbidden}},
		{"migrated", "getChatMember", telegram.Outcome{Class: telegram.Migrated, MigrateTo: -100502}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const id = -100501
			h := newRuntimeHarness(t, runtimeOptions{beforeStart: func(h *runtimeHarness) {
				seedRemovedForSweep(h, id, h.now().Add(time.Hour).Unix())
			}})
			before := h.snapshot(id)
			h.advance(time.Minute)
			req := startRemovedPeriodicProbe(h, id)
			if tc.method != "getChat" {
				h.finishRequest(req, recoveredProbeChat)
				req = h.nextRequest("getChatMember")
				if tc.method == "getChatAdministrators" {
					h.finishRequest(req, runtimeProbeAdmin)
					req = h.nextRequest("getChatAdministrators")
				}
			}
			req.Done(sender.Result{Outcome: tc.outcome})
			h.settleEffects(id)
			assertRuntimePurgeState(h, id, before, true)
			h.assertNoRequest()
			h.assertProbeTicket(0)
		})
	}
}

func TestRuntimePeriodicProbeRestoresRemovedChatBeforePurge(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		state  ChatState
		member string
	}{
		{Active, runtimeProbeAdmin},
		{Degraded, `{"status":"administrator","user":{"id":44,"is_bot":true},"can_invite_users":false}`},
	} {
		t.Run(string(tc.state), func(t *testing.T) {
			const id = -100503
			h := newRuntimeHarness(t, runtimeOptions{
				beforeStart: func(h *runtimeHarness) {
					seedRemovedWithSettings(h, id, h.now().Add(time.Minute).Unix())
					h.exec(`UPDATE chats SET owner_id = 81 WHERE chat_id = ?`, id)
				},
				configure: func(d *Deps) { d.Purgers = []contract.ChatPurger{d.Settings} },
			})
			before := h.snapshot(id)
			probe := startRemovedPeriodicProbe(h, id)
			if err := h.chats.Purge(t.Context(), id, before.OwnerID, before.MemberEpoch); err != nil {
				t.Fatalf("accept purge during probe: %v", err)
			}
			due := before
			due.PurgeAfter = h.now().Unix()
			assertRuntimePurgeState(h, id, due, true)
			assertStoredPurgeIntent(h, id, false)
			h.assertNoRequest()
			finishRemovedPeriodicRecovery(h, probe, tc.member)
			assertRemovedPeriodicRecovery(h, id, before.MemberEpoch, tc.state)
			h.advance(time.Minute)
			if n, err := h.janitor["chats_purge"].run(t.Context()); n != 0 || err != nil {
				t.Fatalf("purge after recovery cleared %d chats, error = %v", n, err)
			}
			assertRemovedPeriodicRecovery(h, id, before.MemberEpoch, tc.state)
			assertRecoveredSettingsAndAudit(h, id)
		})
	}
}

func TestRuntimePeriodicProbeRecoveryAbortsNextPurgeBatch(t *testing.T) {
	t.Parallel()
	const id = -100504
	firstBatch := make(chan struct{})
	resumePurge := make(chan struct{})
	var h *runtimeHarness
	h = newRuntimeHarness(t, runtimeOptions{
		beforeStart: func(h *runtimeHarness) {
			seedRemovedWithSettings(h, id, h.now().Add(time.Minute).Unix())
			h.exec(`INSERT INTO settings_audit (id, chat_id, feature, diff, created_at) VALUES (1, ?, 'general', '{}', ?)`, id, h.now().Unix())
		},
		configure: func(d *Deps) {
			d.Purgers = []contract.ChatPurger{runtimePurger(func(ctx context.Context, chatID int64, valid func() bool) error {
				if err := h.store.WriteWait(ctx, func(tx *sql.Tx) error {
					if !valid() {
						return contract.ErrAborted
					}
					_, err := tx.ExecContext(ctx, `DELETE FROM settings_audit WHERE chat_id = ? AND id = 1`, chatID)
					return err
				}); err != nil {
					return err
				}
				close(firstBatch)
				select {
				case <-resumePurge:
					return d.Settings.PurgeChat(ctx, chatID, valid)
				case <-ctx.Done():
					return ctx.Err()
				}
			})}
		},
	})
	before := h.snapshot(id)
	probe := startRemovedPeriodicProbe(h, id)
	h.advance(time.Minute)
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
	runtimeReceive(t, firstBatch)
	finishRemovedPeriodicRecovery(h, probe, runtimeProbeAdmin)
	assertRemovedPeriodicRecovery(h, id, before.MemberEpoch, Active)
	close(resumePurge)
	if err := runtimeReceive(t, swept); err != nil {
		t.Fatal(err)
	}
	h.assertCounter(`yabot_chats_purge_total{outcome="aborted"}`, 1)
	assertRemovedPeriodicRecovery(h, id, before.MemberEpoch, Active)
	assertRecoveredSettingsAndAudit(h, id)
}

func startRemovedPeriodicProbe(h *runtimeHarness, id int64) sender.Request {
	h.t.Helper()
	if n, err := h.janitor["chats_probe"].run(h.t.Context()); n != 1 || err != nil {
		h.t.Fatalf("periodic run selected %d chats, error = %v", n, err)
	}
	probe := h.nextRequest("getChat")
	if probe.ChatID != id {
		h.t.Fatalf("periodic probe chat = %d, want %d", probe.ChatID, id)
	}
	return probe
}

func finishRemovedPeriodicRecovery(h *runtimeHarness, probe sender.Request, member string) {
	h.t.Helper()
	h.finishRequest(probe, recoveredProbeChat)
	h.finishRequest(h.nextRequest("getChatMember"), member)
	h.finishRequest(h.nextRequest("getChatAdministrators"), runtimeProbeOwner)
	h.settleEffects(probe.ChatID)
	h.assertNoRequest()
}

func assertRemovedPeriodicRecovery(h *runtimeHarness, id int64, previousEpoch uint64, state ChatState) {
	h.t.Helper()
	got := h.snapshot(id)
	if got.State != state || got.MemberEpoch <= previousEpoch || got.PurgeAfter != 0 ||
		got.RemovedAt != 0 || got.RemovedReason != "" || got.OwnerID != 555 {
		h.t.Fatalf("recovered snapshot = %+v, want %s with a new epoch after %d, no removal and owner 555", got, state, previousEpoch)
	}
	assertRuntimePurgeState(h, id, got, true)
}

func seedRemovedWithSettings(h *runtimeHarness, id, purgeAfter int64) {
	h.t.Helper()
	seedRemovedForSweep(h, id, purgeAfter)
	seedSettingsAndAudit(h, id)
}

func seedSettingsAndAudit(h *runtimeHarness, id int64) {
	h.t.Helper()
	seedPurgeSettings(h, id)
	h.exec(`INSERT INTO settings_audit (id, chat_id, feature, diff, created_at) VALUES (2, ?, 'general', ?, ?)`, id, recoveredAuditDiff, h.now().Unix())
}

func assertRecoveredSettingsAndAudit(h *runtimeHarness, id int64) {
	h.t.Helper()
	assertPurgeSettings(h, id)
	var count int
	var diff string
	err := h.store.Read().QueryRowContext(h.t.Context(), `SELECT count(*), max(diff) FROM settings_audit WHERE chat_id = ?`, id).Scan(&count, &diff)
	if err != nil || count != 1 || diff != recoveredAuditDiff {
		h.t.Fatalf("saved audit: count = %d, diff = %q, error = %v", count, diff, err)
	}
}

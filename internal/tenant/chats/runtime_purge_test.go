package chats

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-telegram/bot/models"

	"github.com/INKCR0W/yabot/internal/platform/dispatch"
	"github.com/INKCR0W/yabot/internal/platform/sender"
	"github.com/INKCR0W/yabot/internal/platform/store"
	"github.com/INKCR0W/yabot/internal/platform/telegram"
)

func TestRuntimePurgeRejectsInvalidSnapshot(t *testing.T) {
	t.Parallel()
	const active, onboarding, missing = -100831, -100832, -100833
	var watching atomic.Bool
	var submissions atomic.Int32
	h := newRuntimeHarness(t, runtimeOptions{
		beforeStart: func(h *runtimeHarness) {
			h.seedActive(active, 1)
			h.seedActive(onboarding, 1)
			h.exec(`UPDATE chats SET state = ?, bot_rights = 0 WHERE chat_id = ?`, Onboarding, onboarding)
		},
		configure: func(d *runtimeDeps) {
			actual := d.Dispatcher
			d.Dispatcher = maintenanceDispatcher{Dispatcher: actual, submit: func(k dispatch.Key, task dispatch.Task) error {
				if watching.Load() {
					submissions.Add(1)
				}
				return actual.Submit(k, task)
			}}
		},
	})
	for _, tc := range []struct {
		name  string
		id    int64
		user  int64
		epoch uint64
		want  error
	}{
		{"wrong owner", active, 999, h.snapshot(active).MemberEpoch, ErrForbidden},
		{"changed membership", active, 81, h.snapshot(active).MemberEpoch + 1, ErrMembershipChanged},
		{"changed membership and owner", active, 999, h.snapshot(active).MemberEpoch + 1, ErrMembershipChanged},
		{"onboarding", onboarding, 81, h.snapshot(onboarding).MemberEpoch, ErrForbidden},
		{"missing", missing, 81, 0, ErrMembershipChanged},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before, exists := h.chats.State(tc.id)
			ctx, cancel := context.WithTimeout(t.Context(), runtimeWait)
			defer cancel()
			watching.Store(true)
			err := h.chats.Purge(ctx, tc.id, tc.user, tc.epoch)
			watching.Store(false)
			if !errors.Is(err, tc.want) {
				t.Fatalf("Purge returned %v, want %v", err, tc.want)
			}
			if got := submissions.Swap(0); got != 0 {
				t.Fatalf("invalid Purge submitted %d shard tasks", got)
			}
			assertRuntimePurgeState(h, tc.id, before, exists)
			h.assertNoRequest()
		})
	}
}

func TestRuntimePurgeDoesNotRewriteAnExpiredRemoval(t *testing.T) {
	t.Parallel()
	const id = -100858
	var writes atomic.Int32
	h := newRuntimeHarness(t, runtimeOptions{
		beforeStart: func(h *runtimeHarness) {
			seedRemovedForSweep(h, id, h.now().Add(time.Hour).Unix())
			h.exec(`UPDATE chats SET owner_id=81 WHERE chat_id=?`, id)
		},
		configure: func(d *runtimeDeps) {
			actual := d.Store
			d.Store = maintenanceStore{Store: actual, write: func(op store.Op, done func(error)) error {
				writes.Add(1)
				return actual.Write(op, done)
			}}
		},
	})
	before := h.snapshot(id)
	if err := h.chats.Purge(t.Context(), id, before.OwnerID, before.MemberEpoch); err != nil {
		t.Fatal(err)
	}
	before.PurgeAfter = h.now().Unix()
	assertRuntimePurgeState(h, id, before, true)
	h.advance(time.Second)
	if err := h.chats.Purge(t.Context(), id, before.OwnerID, before.MemberEpoch); err != nil {
		t.Fatal(err)
	}
	assertRuntimePurgeState(h, id, before, true)
	if got := writes.Load(); got != 1 {
		t.Fatalf("chat writes after repeat purge = %d, want only the first write", got)
	}
	h.assertNoRequest()
}

func TestRuntimePurgeChecksChangesCommittedBeforeShardProcessing(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		rejoin    bool
		want      error
		wantOwner int64
	}{
		{"owner changes", false, ErrForbidden, 82},
		{"membership changes", true, ErrMembershipChanged, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			const id = -100834
			delayed := &runtimeDelayedStoreDone{callbacks: make(chan func(), 1)}
			deferred := make(chan struct{}, 1)
			var watchPurge atomic.Bool
			h := newRuntimeHarness(t, runtimeOptions{
				beforeStart: func(h *runtimeHarness) { h.seedActive(id, 1) },
				configure: func(d *runtimeDeps) {
					delayed.Store, d.Store = d.Store, delayed
					actual := d.Dispatcher
					d.Dispatcher = maintenanceDispatcher{Dispatcher: actual, submit: func(k dispatch.Key, task dispatch.Task) error {
						if !watchPurge.Swap(false) {
							return actual.Submit(k, task)
						}
						return actual.Submit(k, func(ctx context.Context, sh *dispatch.Shard) {
							task(ctx, sh)
							deferred <- struct{}{}
						})
					}}
				},
			})
			defer delayed.resume(h)
			before := h.snapshot(id)
			var waitForChange func() error
			if tc.rejoin {
				receipt := h.update(purgeMemberUpdate(h, id, 2, models.ChatMemberTypeLeft, models.ChatMemberTypeAdministrator, true))
				waitForChange = func() error { return receipt.Wait(runtimeWait) }
			} else {
				claim := make(chan error, 1)
				go func() { claim <- h.setOwner(t.Context(), id, tc.wantOwner) }()
				waitForChange = func() error { return runtimeReceive(t, claim) }
			}
			publish := runtimeReceive(t, delayed.callbacks)
			defer publish()
			watchPurge.Store(true)
			result := requestRuntimePurge(h, t.Context(), before)
			runtimeReceive(t, deferred)
			assertPendingPurgeResult(t, result)
			if got := h.snapshot(id); got != before {
				t.Fatalf("in-flight write already published: %+v", got)
			}
			h.assertNoRequest()

			delayed.open.Store(true)
			publish()
			if err := waitForChange(); err != nil {
				t.Fatalf("commit change ahead of Purge: %v", err)
			}
			if err := runtimeReceive(t, result); !errors.Is(err, tc.want) {
				t.Fatalf("Purge returned %v, want %v", err, tc.want)
			}
			if tc.rejoin {
				h.nextRequest("getChat").Done(purgeLeaveResult(telegram.Retry))
			}
			h.settleEffects(id)
			got := h.snapshot(id)
			if got.State != Active || got.OwnerID != tc.wantOwner || got.PurgeRequested ||
				(got.MemberEpoch != before.MemberEpoch) != tc.rejoin {
				t.Fatalf("snapshot after rejected Purge = %+v, prior snapshot = %+v", got, before)
			}
			assertRuntimePurgeState(h, id, got, true)
			h.assertNoRequest()
		})
	}
}

func TestRuntimePurgeCanceledBeforeShardRuns(t *testing.T) {
	t.Parallel()
	const id = -100835
	queued := make(chan struct{}, 1)
	var watchPurge atomic.Bool
	h := newRuntimeHarness(t, runtimeOptions{
		beforeStart: func(h *runtimeHarness) { h.seedActive(id, 1) },
		configure: func(d *runtimeDeps) {
			actual := d.Dispatcher
			d.Dispatcher = maintenanceDispatcher{Dispatcher: actual, submit: func(k dispatch.Key, task dispatch.Task) error {
				err := actual.Submit(k, task)
				if err == nil && watchPurge.Swap(false) {
					queued <- struct{}{}
				}
				return err
			}}
		},
	})
	release := blockRuntimePurgeShard(h, id)
	defer release()
	before := h.snapshot(id)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	watchPurge.Store(true)
	result := requestRuntimePurge(h, ctx, before)
	runtimeReceive(t, queued)
	cancel()
	if err := runtimeReceive(t, result); !errors.Is(err, context.Canceled) {
		t.Fatalf("Purge returned %v, want context.Canceled", err)
	}
	release()
	h.settleEffects(id)
	assertRuntimePurgeState(h, id, before, true)
	h.assertNoRequest()
}

func TestRuntimePurgeRejectsOverloadBeforeWrite(t *testing.T) {
	t.Parallel()
	for _, capacity := range []string{"ticket", "mailbox", "inbox", "closed dispatcher"} {
		t.Run(capacity, func(t *testing.T) {
			t.Parallel()
			const id = -100843
			h := newRuntimeHarness(t, runtimeOptions{
				tickets: 1, beforeStart: func(h *runtimeHarness) { h.seedActive(id, 1) },
			})
			before := h.snapshot(id)
			switch capacity {
			case "ticket":
				release := holdOnlyRuntimeTicket(t, h, id)
				defer release()
			case "mailbox":
				if err := h.dispatcher.Submit(keyOf(id), func(_ context.Context, sh *dispatch.Shard) {
					sh.Hold(keyOf(id))
					item := dispatch.Item{Run: func(context.Context, *dispatch.Shard) {}, Abort: func(error) {}}
					for sh.Defer(keyOf(id), item) {
					}
				}); err != nil {
					t.Fatal(err)
				}
			case "inbox":
				release := blockRuntimePurgeShard(h, id)
				defer release()
				fillRuntimePurgeInbox(h, id)
			case "closed dispatcher":
				if err := h.dispatcher.Stop(t.Context()); err != nil {
					t.Fatal(err)
				}
			}
			ctx, cancel := context.WithTimeout(t.Context(), runtimeWait)
			defer cancel()
			if err := h.chats.Purge(ctx, id, before.OwnerID, before.MemberEpoch); !errors.Is(err, ErrBusy) {
				t.Fatalf("Purge returned %v, want ErrBusy", err)
			}
			h.assertNoRequest()
			assertRuntimePurgeState(h, id, before, true)
		})
	}
}

func TestRuntimePurgeReceiptArrivesWithFullInbox(t *testing.T) {
	t.Parallel()
	const id = -100844
	h := newRuntimeHarness(t, runtimeOptions{
		tickets: 1, beforeStart: func(h *runtimeHarness) { h.seedActive(id, 1) },
	})
	leave, accepted := startRuntimePurge(h, t.Context(), id)
	if err := runtimeReceive(t, accepted); err != nil {
		t.Fatal(err)
	}
	release := blockRuntimePurgeShard(h, id)
	defer release()
	fillRuntimePurgeInbox(h, id)
	h.finishRequest(leave, "true")
	release()
	h.settleEffects(id)
	got := h.snapshot(id)
	if got.State != Removed || got.RemovedReason != RemovedByPurge || got.PurgeRequested ||
		got.PurgeAfter != h.now().Unix() || got.RemovedAt != got.PurgeAfter {
		t.Fatalf("receipt with full inbox published %+v, want immediate removal", got)
	}
	assertRuntimePurgeState(h, id, got, true)
	h.assertProbeTicket(0)
	h.assertNoRequest()
}

func TestRuntimePurgeReplaysAbortedIntentWrite(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		cancel    bool
		erase     bool
		queueLeft bool
	}{
		{name: "left queued behind replay", queueLeft: true},
		{name: "caller cancels", cancel: true},
		{name: "owner erased", erase: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			const id = -100840
			aborted := make(chan error, 1)
			var watchWrite atomic.Bool
			h := newRuntimeHarness(t, runtimeOptions{
				beforeStart: func(h *runtimeHarness) { h.seedActive(id, 1) },
				configure: func(d *runtimeDeps) {
					actual := d.Store
					d.Store = maintenanceStore{Store: actual, write: func(op store.Op, done func(error)) error {
						if !watchWrite.Swap(false) {
							return actual.Write(op, done)
						}
						return actual.Write(op, func(err error) {
							done(err)
							aborted <- err
						})
					}}
				},
			})
			h.exec(`CREATE TABLE purge_targets (id INTEGER PRIMARY KEY)`)
			h.exec(`CREATE TABLE purge_audit (target_id INTEGER REFERENCES purge_targets(id) DEFERRABLE INITIALLY DEFERRED)`)
			h.exec(`CREATE TRIGGER audit_purge AFTER UPDATE ON chats WHEN NEW.purge_requested = 1
				BEGIN INSERT INTO purge_audit VALUES (1); END`)

			before := h.snapshot(id)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			watchWrite.Store(true)
			result := requestRuntimePurge(h, ctx, before)
			if err := runtimeReceive(t, aborted); !errors.Is(err, store.ErrAborted) {
				t.Fatalf("first write returned %v, want a batch abort", err)
			}
			h.barrier(id)
			assertPendingPurgeResult(t, result)
			assertRuntimePurgeState(h, id, before, true)
			h.assertNoRequest()
			h.assertCounter("yabot_store_batch_aborts_total", 1)
			h.assertCounter(`yabot_chats_write_failures_total{outcome="retry"}`, 1)

			var left dispatch.Receipt
			leftDate := h.now().Unix()
			if tc.queueLeft {
				left = h.update(runtimeUpdate(id, 2, leftDate, models.ChatMemberTypeAdministrator, models.ChatMemberTypeLeft, false))
				h.barrier(id)
				assertRuntimePurgeState(h, id, before, true)
			}
			if tc.cancel {
				cancel()
				if err := runtimeReceive(t, result); !errors.Is(err, context.Canceled) {
					t.Fatalf("Purge returned %v, want context.Canceled", err)
				}
			}
			if tc.erase {
				if err := h.eraseUser(t.Context(), before.OwnerID); err != nil {
					t.Fatal(err)
				}
			}
			h.exec(`INSERT INTO purge_targets VALUES (1)`)
			h.advance(time.Second)
			h.tick()
			h.settleEffects(id)
			want := before
			if tc.erase {
				want.OwnerID = 0
				if err := runtimeReceive(t, result); !errors.Is(err, ErrForbidden) {
					t.Fatalf("replayed Purge returned %v, want ErrForbidden", err)
				}
			} else {
				want.PurgeRequested = true
				finishUncertainPurgeLeave(h, id)
				if !tc.cancel {
					if err := runtimeReceive(t, result); err != nil {
						t.Fatalf("replayed Purge returned %v", err)
					}
				}
			}
			if tc.queueLeft {
				if err := left.Wait(runtimeWait); err != nil {
					t.Fatalf("left queued behind replay was not committed: %v", err)
				}
				want.State, want.BotRights, want.RemovedReason = Removed, 0, RemovedLeft
				want.RemovedAt, want.UpdatedAt, want.PurgeAfter = h.now().Unix(), h.now().Unix(), h.now().Unix()
				want.PurgeRequested = false
				want.Watermark = dispatch.Order{Date: leftDate, ID: 2}
			}
			assertRuntimePurgeState(h, id, want, true)
			h.assertNoRequest()
			h.assertCounter("yabot_store_batch_aborts_total", 1)
			h.assertProbeTicket(0)
		})
	}
}

func TestRuntimePurgeReplaysSynchronousWriteRejection(t *testing.T) {
	t.Parallel()
	const id = -100841
	var reject atomic.Bool
	reject.Store(true)
	rejected := make(chan struct{}, 1)
	h := newRuntimeHarness(t, runtimeOptions{
		tickets: 1, beforeStart: func(h *runtimeHarness) { h.seedActive(id, 1) },
		configure: func(d *runtimeDeps) {
			actual := d.Store
			d.Store = maintenanceStore{Store: actual, write: func(op store.Op, done func(error)) error {
				if reject.Swap(false) {
					rejected <- struct{}{}
					return store.ErrBusy
				}
				return actual.Write(op, done)
			}}
		},
	})
	before := h.snapshot(id)
	result := requestRuntimePurge(h, t.Context(), before)
	runtimeReceive(t, rejected)
	h.barrier(id)
	h.assertCounter(`yabot_chats_write_failures_total{outcome="retry"}`, 1)
	assertPendingPurgeResult(t, result)
	assertRuntimePurgeState(h, id, before, true)
	h.assertNoRequest()
	h.assertProbeTicket(0)
	h.advance(time.Second)
	h.tick()
	if err := runtimeReceive(t, result); err != nil {
		t.Fatalf("Purge returned %v after transient queue rejection", err)
	}
	finishUncertainPurgeLeave(h, id)
	before.PurgeRequested = true
	assertRuntimePurgeState(h, id, before, true)
	h.assertProbeTicket(0)
	h.assertNoRequest()
}

func TestRuntimePurgeAbandonsRepeatedOperationErrors(t *testing.T) {
	t.Parallel()
	const id = -100836
	const raw = "private SQLite failure details"
	writes := make(chan error, 1)
	h := newRuntimeHarness(t, runtimeOptions{
		tickets: 1,
		beforeStart: func(h *runtimeHarness) {
			h.seedActive(id, 1)
			h.exec(`CREATE TRIGGER reject_purge BEFORE UPDATE ON chats WHEN NEW.purge_requested = 1
				BEGIN SELECT raise(ABORT, 'private SQLite failure details'); END`)
		},
		configure: func(d *runtimeDeps) {
			actual := d.Store
			d.Store = maintenanceStore{Store: actual, write: func(op store.Op, done func(error)) error {
				return actual.Write(op, func(err error) {
					done(err)
					if err != nil {
						writes <- err
					}
				})
			}}
		},
	})
	before := h.snapshot(id)
	result := requestRuntimePurge(h, t.Context(), before)
	for attempt := range 4 {
		var opErr *store.OpError
		if err := runtimeReceive(t, writes); !errors.As(err, &opErr) {
			t.Fatalf("write attempt %d returned %v, want a store operation error", attempt+1, err)
		}
		h.barrier(id)
		h.assertCounter(`yabot_chats_write_failures_total{outcome="op_error"}`, uint64(attempt+1))
		assertRuntimePurgeState(h, id, before, true)
		h.assertProbeTicket(0)
		h.assertNoRequest()
		if attempt < 3 {
			assertPendingPurgeResult(t, result)
			h.advance(5 * time.Second)
			h.tick()
		}
	}
	err := runtimeReceive(t, result)
	var opErr *store.OpError
	if !errors.As(err, &opErr) || strings.Contains(err.Error(), raw) || strings.Contains(opErr.Unwrap().Error(), raw) {
		t.Fatalf("Purge returned %v, want a redacted store operation error", err)
	}
	h.assertCounter("yabot_chats_write_abandoned_total", 1)
	h.assertLog(slog.LevelError, "chat write failed", "chat_id", id)
	h.assertLog(slog.LevelError, "chat event abandoned after write failures", "chat_id", id)
	h.logs.mu.Lock()
	loggedRaw := strings.Contains(h.logs.records.String(), raw)
	h.logs.mu.Unlock()
	if loggedRaw {
		t.Fatal("Purge logged the original SQLite error")
	}
	h.apply(purgeMemberUpdate(h, id, 2, models.ChatMemberTypeAdministrator, models.ChatMemberTypeAdministrator, true))
	if got := h.water(id).ID; got != 2 {
		t.Fatalf("later member update did not settle: watermark=%d", got)
	}
}

func TestRuntimePurgeWaitsForIntentPublication(t *testing.T) {
	t.Parallel()
	for _, cancelCaller := range []bool{false, true} {
		name := "caller waits"
		if cancelCaller {
			name = "caller cancels"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			const id = -100839
			delayed := &runtimeDelayedStoreDone{callbacks: make(chan func(), 1)}
			h := newRuntimeHarness(t, runtimeOptions{
				beforeStart: func(h *runtimeHarness) { h.seedActive(id, 1) },
				configure: func(d *runtimeDeps) {
					delayed.Store, d.Store = d.Store, delayed
				},
			})
			defer delayed.resume(h)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			before := h.snapshot(id)
			result := requestRuntimePurge(h, ctx, before)
			publish := runtimeReceive(t, delayed.callbacks)
			defer publish()
			h.barrier(id)
			assertPendingPurgeResult(t, result)
			if got := h.snapshot(id); got != before {
				t.Fatalf("snapshot changed before the commit callback: %+v", got)
			}
			h.assertNoRequest()
			if cancelCaller {
				cancel()
				if err := runtimeReceive(t, result); !errors.Is(err, context.Canceled) {
					t.Fatalf("Purge returned %v, want context.Canceled", err)
				}
			}
			publish()
			if !cancelCaller {
				if err := runtimeReceive(t, result); err != nil {
					t.Fatal(err)
				}
			}
			finishUncertainPurgeLeave(h, id)
			before.PurgeRequested = true
			assertRuntimePurgeState(h, id, before, true)
			h.assertNoRequest()
		})
	}
}

func TestRuntimeIdleLeaveHonorsPendingPurge(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		outcome telegram.Class
		reason  RemovedReason
	}{
		{"idle leave completes purge", telegram.OK, RemovedByIdle},
		{"idle retry allows purge leave", telegram.Retry, RemovedByPurge},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			const id = -100837
			h := newRuntimeHarness(t, runtimeOptions{beforeStart: func(h *runtimeHarness) {
				seedIdleChat(h, id, h.now().Add(-8*24*time.Hour).Unix(), false)
				h.exec(`UPDATE chats SET owner_id=71, state=? WHERE chat_id=?`, Degraded, id)
			}})
			if n, err := h.janitor["chats_idle"].run(t.Context()); n != 1 || err != nil {
				t.Fatalf("idle scan accepted %d chats with error %v", n, err)
			}
			finishDeliveryProbe(h, id, models.ChatTypeSupergroup, models.ChatMemberTypeAdministrator, false)
			idle := h.nextRequest("leaveChat")
			leave := acceptRuntimePurge(h, id)
			before := h.snapshot(id)
			leave.Done(purgeLeaveResult(telegram.Retry))
			h.settleEffects(id)

			h.advance(ProbeInterval + time.Second)
			runPurgeRetry(h, id)
			h.assertNoRequest()
			h.chats.ReportPermissionLost(id)
			h.tick()
			finishDeliveryProbe(h, id, models.ChatTypeSupergroup, models.ChatMemberTypeAdministrator, false)
			h.settleEffects(id)
			h.assertCounter(`yabot_chats_probe_total{trigger="report_permission_lost",outcome="ok"}`, 1)
			h.assertNoRequest()
			assertRuntimePurgeState(h, id, before, true)

			if tc.outcome == telegram.OK {
				h.finishRequest(idle, "true")
				h.settleEffects(id)
			} else {
				idle.Done(purgeLeaveResult(tc.outcome))
				h.settleEffects(id)
				assertRuntimePurgeState(h, id, before, true)
				h.assertProbeTicket(0)

				h.advance(ProbeInterval + time.Second)
				runPurgeRetry(h, id)
				finishDeliveryProbe(h, id, models.ChatTypeSupergroup, models.ChatMemberTypeAdministrator, false)
				retry := h.nextRequest("leaveChat")
				assertPurgeLeaveRequest(t, id, retry)
				runPurgeLeaveRequest(t, retry, 1)
				h.settleEffects(id)
			}
			assertStoredPurgeRemoval(h, id, tc.reason, 0)
			h.assertProbeTicket(0)
			h.assertNoRequest()
		})
	}
}

func blockRuntimePurgeShard(h *runtimeHarness, id int64) func() {
	h.t.Helper()
	entered, resume := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(resume) })
	h.t.Cleanup(release)
	if err := h.dispatcher.Submit(keyOf(id), func(context.Context, *dispatch.Shard) {
		close(entered)
		<-resume
	}); err != nil {
		h.t.Fatal(err)
	}
	runtimeReceive(h.t, entered)
	return release
}

func fillRuntimePurgeInbox(h *runtimeHarness, id int64) {
	h.t.Helper()
	for {
		err := h.dispatcher.Submit(keyOf(id), func(context.Context, *dispatch.Shard) {})
		if errors.Is(err, dispatch.ErrBusy) {
			return
		}
		if err != nil {
			h.t.Fatal(err)
		}
	}
}

func assertPendingPurgeResult(t *testing.T, result <-chan error) {
	t.Helper()
	select {
	case err := <-result:
		t.Fatalf("Purge settled early: %v", err)
	default:
	}
}

func requestRuntimePurge(h *runtimeHarness, ctx context.Context, before ChatSnapshot) <-chan error {
	result := make(chan error, 1)
	go func() { result <- h.chats.Purge(ctx, before.ChatID, before.OwnerID, before.MemberEpoch) }()
	return result
}

func finishUncertainPurgeLeave(h *runtimeHarness, id int64) {
	h.t.Helper()
	leave := h.nextRequest("leaveChat")
	assertPurgeLeaveRequest(h.t, id, leave)
	leave.Done(purgeLeaveResult(telegram.Retry))
	h.settleEffects(id)
}

type purgeSenderFunc func(sender.Request) error

func (f purgeSenderFunc) Enqueue(request sender.Request) error { return f(request) }

func startRuntimePurge(h *runtimeHarness, ctx context.Context, id int64) (sender.Request, <-chan error) {
	h.t.Helper()
	result := requestRuntimePurge(h, ctx, h.snapshot(id))
	leave := h.nextRequest("leaveChat")
	assertPurgeLeaveRequest(h.t, id, leave)
	return leave, result
}

func assertPurgeLeaveRequest(t *testing.T, id int64, leave sender.Request) {
	t.Helper()
	if leave.ChatID != id || leave.Class != sender.Background || !leave.NoRetry || !leave.Deadline.IsZero() {
		t.Fatalf("unexpected Purge leaveChat: chat_id=%d class=%v NoRetry=%t deadline=%v", leave.ChatID, leave.Class, leave.NoRetry, leave.Deadline)
	}
}

func purgeLeaveResult(class telegram.Class) sender.Result {
	return sender.Result{Outcome: telegram.Outcome{Class: class}, Attempts: 1}
}

func purgeMemberUpdate(h *runtimeHarness, id, order int64, old, next models.ChatMemberType, invite bool) *models.Update {
	update := runtimeUpdate(id, order, h.now().Unix(), old, next, invite)
	update.MyChatMember.Chat.Type = models.ChatTypeChannel
	return update
}

func assertRuntimePurgeState(h *runtimeHarness, id int64, want ChatSnapshot, exists bool) {
	h.t.Helper()
	if snap, ok := h.chats.State(id); snap != want || ok != exists {
		h.t.Fatalf("snapshot for %d = %+v (%t), want %+v (%t)", id, snap, ok, want, exists)
	}
	var row Record
	var found bool
	err := readRecords(h.t.Context(), h.store.Read(), func(r Record) error {
		if r.ChatID == id {
			row, found = r, true
		}
		return nil
	})
	if err != nil {
		h.t.Fatal(err)
	}
	wantRow := Record{
		ChatID: want.ChatID, Type: want.Type, Title: want.Title, State: want.State, BotRights: want.BotRights,
		GuardAssigned: want.GuardAssigned, OwnerID: want.OwnerID, AddedAt: want.AddedAt, UpdatedAt: want.UpdatedAt,
		EverActive: want.EverActive, RemovedAt: want.RemovedAt, RemovedReason: want.RemovedReason,
		MigratedTo: want.MigratedTo, PurgeAfter: want.PurgeAfter, PurgeRequested: want.PurgeRequested, Watermark: want.Watermark,
	}
	if row != wantRow || found != exists {
		h.t.Fatalf("stored chat %d = %+v (%t), want %+v (%t)", id, row, found, wantRow, exists)
	}
}

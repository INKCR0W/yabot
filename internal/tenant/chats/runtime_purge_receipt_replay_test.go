package chats

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/INKCR0W/yabot/internal/platform/dispatch"
	"github.com/INKCR0W/yabot/internal/platform/store"
	"github.com/INKCR0W/yabot/internal/platform/telegram"
	"github.com/INKCR0W/yabot/internal/tenant/contract"
)

func TestRuntimePurgeReplaysAbortedLeaveReceipt(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		erase     bool
		reason    RemovedReason
		retention time.Duration
		purged    int
	}{
		{name: "intent still valid", reason: RemovedByPurge, purged: 1},
		{name: "owner erased during backoff", erase: true, reason: RemovedLeft, retention: 30 * 24 * time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			const id = -100859
			writeDone := make(chan error, 1)
			var watchWrite atomic.Bool
			h := newRuntimeHarness(t, runtimeOptions{
				beforeStart: func(h *runtimeHarness) {
					h.seedActive(id, 1)
					seedPurgeSettings(h, id)
				},
				configure: func(d *runtimeDeps) {
					d.Purgers = []contract.ChatPurger{d.Settings}
					actual := d.Store
					d.Store = maintenanceStore{Store: actual, write: func(op store.Op, done func(error)) error {
						if !watchWrite.Swap(false) {
							return actual.Write(op, done)
						}
						return actual.Write(op, func(err error) {
							done(err)
							writeDone <- err
						})
					}}
				},
			})
			h.exec(`CREATE TABLE departure_targets (id INTEGER PRIMARY KEY)`)
			h.exec(`CREATE TABLE departure_audit (target_id INTEGER REFERENCES departure_targets(id) DEFERRABLE INITIALLY DEFERRED)`)
			h.exec(`CREATE TRIGGER audit_departure AFTER UPDATE OF state ON chats WHEN NEW.state = 'removed'
				BEGIN INSERT INTO departure_audit VALUES (1); END`)
			leave := acceptRuntimePurge(h, id)
			before := h.snapshot(id)
			result := executePurgeLeaveRequest(t, leave, 1)
			if result.Outcome.Class != telegram.OK {
				t.Fatalf("leaveChat result = %+v, want OK", result)
			}
			watchWrite.Store(true)
			leave.Done(result)
			if err := runtimeReceive(t, writeDone); !errors.Is(err, store.ErrAborted) {
				t.Fatalf("first receipt write = %v, want a batch abort", err)
			}
			h.barrier(id)
			h.assertCounter("yabot_store_batch_aborts_total", 1)
			h.assertCounter(`yabot_chats_write_failures_total{outcome="retry"}`, 1)
			assertRuntimePurgeState(h, id, before, true)
			assertRuntimePurgeLeaveInFlight(h, before, true)
			runPurgeRetry(h, id)
			h.assertNoRequest()

			wantOwner := before.OwnerID
			if tc.erase {
				if err := h.eraseUser(t.Context(), before.OwnerID); err != nil {
					t.Fatal(err)
				}
				wantOwner = 0
				assertStoredPurgeIntent(h, id, false)
				assertRuntimePurgeLeaveInFlight(h, before, true)
			}
			h.exec(`INSERT INTO departure_targets VALUES (1)`)
			h.advance(time.Second)
			h.tick()
			h.settleEffects(id)
			assertStoredPurgeRemoval(h, id, tc.reason, tc.retention)
			assertStoredOwner(t, h, id, wantOwner)
			assertRuntimePurgeLeaveInFlight(h, before, false)
			h.assertNoRequest()

			if n, err := h.janitor["chats_purge"].run(t.Context()); n != tc.purged || err != nil {
				t.Fatalf("purge sweep = (%d, %v), want (%d, nil)", n, err, tc.purged)
			}
			if tc.erase {
				assertPurgeSettings(h, id)
			} else {
				assertRuntimePurgeState(h, id, ChatSnapshot{}, false)
				var rows int
				err := h.store.Read().QueryRowContext(t.Context(), `SELECT count(*) FROM chat_settings WHERE chat_id=?`, id).Scan(&rows)
				if err != nil || rows != 0 {
					t.Fatalf("settings rows after purge = %d (%v), want 0", rows, err)
				}
			}
			h.assertNoRequest()
		})
	}
}

func assertRuntimePurgeLeaveInFlight(h *runtimeHarness, before ChatSnapshot, want bool) {
	h.t.Helper()
	// The mailbox holds the sweep behind the receipt, so sender calls alone cannot reveal an early release.
	active := make(chan bool, 1)
	if err := h.dispatcher.Submit(keyOf(before.ChatID), func(_ context.Context, sh *dispatch.Shard) {
		flight := leaveFlight{chatID: before.ChatID, epoch: before.MemberEpoch}
		active <- h.chats.local(sh).leaves[flight] != 0
	}); err != nil {
		h.t.Fatal(err)
	}
	if got := runtimeReceive(h.t, active); got != want {
		h.t.Fatalf("purge leave in flight = %t, want %t", got, want)
	}
}

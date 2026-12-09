package guard

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/INKCR0W/yabot/internal/platform/dispatch"
	"github.com/INKCR0W/yabot/internal/platform/sender"
	"github.com/INKCR0W/yabot/internal/platform/store"
	"github.com/INKCR0W/yabot/internal/platform/telegram"
	"github.com/INKCR0W/yabot/internal/tenant/chats"
)

type reconcileView struct {
	mu      sync.Mutex
	states  map[int64]chats.ChatState
	base    uint64
	changes []chats.Change
	sampled func(int64)
}

func (v *reconcileView) State(chat int64) (chats.ChatSnapshot, bool) {
	v.mu.Lock()
	state, ok := v.states[chat]
	v.mu.Unlock()
	if v.sampled != nil {
		v.sampled(chat)
	}
	return chats.ChatSnapshot{ChatID: chat, State: state}, ok
}

func (v *reconcileView) Version() uint64 {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.base + uint64(len(v.changes))
}

func (v *reconcileView) ChangesSince(version uint64) ([]chats.Change, uint64, bool) {
	v.mu.Lock()
	defer v.mu.Unlock()
	now := v.base + uint64(len(v.changes))
	if version < v.base || version > now {
		return nil, now, true
	}
	return slices.Clone(v.changes[version-v.base:]), now, false
}

func (v *reconcileView) set(chat int64, state chats.ChatState) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.states[chat] = state
	v.changes = append(v.changes, chats.Change{Version: v.base + uint64(len(v.changes)) + 1, ChatID: chat, State: state})
}

func (v *reconcileView) discardChanges() {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.base += uint64(len(v.changes))
	v.changes = nil
}

func TestReconcileClosesRemovedChatAcrossShards(t *testing.T) {
	for _, tc := range []struct {
		name string
		full bool
	}{
		{name: "changes"},
		{name: "full", full: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const removedChat, degradedChat = -10051, -10052
			db := newGuardTestStore(t)
			view := &reconcileView{states: make(map[int64]chats.ChatState)}
			view.set(removedChat, chats.Active)
			view.set(degradedChat, chats.Active)
			r := newRuntime(t, func(d *Deps, dispatcher *dispatch.Deps) {
				d.Store, d.Chats = db, view
				dispatcher.Shards = 2
			})
			removed := reconcileKeysOnBothShards(t, r, removedChat)
			unaffected := keyOf(degradedChat, 1)
			seedReconcileSessions(t, db, r.clock.Now(), append(removed, unaffected)...)
			startGuardForTest(t, r)

			view.set(removedChat, chats.Removed)
			view.set(degradedChat, chats.Degraded)
			if tc.full {
				view.discardChanges()
			}
			tickReconcile(t, r, db, removed...)
			if got := readGuardSessions(t, db); len(got) != 1 || got[0].Chat != degradedChat || got[0].State != StatePresented {
				t.Fatalf("sessions after state changes = %+v", got)
			}
			assertReconcileClosures(t, r, db, removed...)
			assertFlowEmpty(t, r.sends)
		})
	}
}

func TestReconcilePendingCreation(t *testing.T) {
	for _, tc := range []struct {
		name        string
		reactivated bool
	}{
		{name: "removed"},
		{name: "reactivated_before_execution", reactivated: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const chat, user = -10053, 1
			key := keyOf(chat, user)
			db := newGuardTestStore(t)
			gated := &reconcileFirstWrite{Store: db, ready: make(chan struct{}), release: make(chan struct{})}
			resume := sync.OnceFunc(func() { close(gated.release) })
			defer resume()
			view := &reconcileView{states: make(map[int64]chats.ChatState)}
			view.set(chat, chats.Active)
			r := newRuntime(t, func(d *Deps, _ *dispatch.Deps) { d.Store, d.Chats = gated, view })
			startGuardForTest(t, r)

			receipt := r.accept(chat, user, 1, "pending-creation")
			takeRuntime(t, gated.ready)
			if got := readGuardSessions(t, db); len(got) != 0 {
				t.Fatalf("creation was visible before commit: %+v", got)
			}
			view.set(chat, chats.Removed)
			r.advance(0)
			r.flush(key)
			if tc.reactivated {
				view.set(chat, chats.Active)
			}
			resume()
			if err := receipt.Wait(runtimeWait); err != nil {
				t.Fatal(err)
			}
			r.send().Done(sender.Result{Dropped: sender.Shutdown})
			r.flush(key)
			flushGuardStore(t, db)
			if tc.reactivated {
				if got := readGuardSessions(t, db); len(got) != 1 || got[0].QueryID != "pending-creation" {
					t.Fatalf("sessions after reactivation = %+v", got)
				}
				assertReconcileClosures(t, r, db)
				return
			}
			if got := readGuardSessions(t, db); len(got) != 0 {
				t.Fatalf("sessions after pending creation commits = %+v", got)
			}
			assertReconcileClosures(t, r, db, key)
		})
	}
}

func TestReconcileReadsCurrentChatStateAfterTransientCloseFailure(t *testing.T) {
	for _, tc := range []struct {
		name  string
		state chats.ChatState
	}{
		{name: "still removed", state: chats.Removed},
		{name: "restored before replay", state: chats.Active},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const chat, user, query = -10055, 1, "reconcile-replay"
			key := keyOf(chat, user)
			db := newGuardTestStore(t)
			view := &reconcileView{states: make(map[int64]chats.ChatState)}
			view.set(chat, chats.Active)
			r := newRuntime(t, func(d *Deps, _ *dispatch.Deps) { d.Chats = view })
			receipt := r.accept(chat, user, 1, query)
			commitFlowWrite(t, db, r.write())
			assertApplicationsAck(t, receipt)
			r.send().Done(flowResult(telegram.OK, telegram.ReasonNone))
			commitFlowWrite(t, db, r.write())
			r.flush(key)

			view.set(chat, chats.Removed)
			r.advance(0)
			r.write().done(store.ErrAborted)
			r.flush(key)
			assertReconcileClosures(t, r, db)

			if tc.state != chats.Removed {
				view.set(chat, tc.state)
			}
			r.advance(100 * time.Millisecond)
			if tc.state == chats.Removed {
				commitFlowWrite(t, db, r.write())
				r.flush(key)
				if got := readGuardSessions(t, db); len(got) != 0 {
					t.Fatalf("sessions after replayed removal = %+v", got)
				}
				assertReconcileClosures(t, r, db, key)
			} else {
				r.flush(key)
				assertFlowEmpty(t, r.writes)
				if got := readGuardSessions(t, db); len(got) != 1 || got[0].QueryID != query || got[0].State != StatePresented {
					t.Fatalf("sessions after restoration = %+v, want the original presented session", got)
				}
				assertReconcileClosures(t, r, db)
			}
			assertFlowEmpty(t, r.sends)
		})
	}
}

func TestReconcileDoesNotMissRemovalDuringStart(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		tickBeforeStartReturns bool
	}{
		{name: "tick_during_start", tickBeforeStartReturns: true},
		{name: "first_tick_after_start"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const chat, user = -10054, 1
			key := keyOf(chat, user)
			sampled := make(chan struct{})
			unblock := make(chan struct{})
			resume := sync.OnceFunc(func() { close(unblock) })
			defer resume()
			var first sync.Once
			view := &reconcileView{states: make(map[int64]chats.ChatState), sampled: func(id int64) {
				if id == chat {
					first.Do(func() {
						close(sampled)
						<-unblock
					})
				}
			}}
			view.set(chat, chats.Active)
			db := newGuardTestStore(t)
			r := newRuntime(t, func(d *Deps, _ *dispatch.Deps) { d.Store, d.Chats = db, view })
			seedReconcileSessions(t, db, r.clock.Now(), key)
			ctx, cancel := context.WithTimeout(t.Context(), runtimeWait)
			defer cancel()
			started := make(chan error, 1)
			go func() { started <- r.g.Start(ctx) }()
			takeRuntime(t, sampled)
			view.set(chat, chats.Removed)
			if tc.tickBeforeStartReturns {
				r.advance(0)
			}
			resume()
			if err := takeRuntime(t, started); err != nil {
				t.Fatal(err)
			}
			if !tc.tickBeforeStartReturns {
				if got := readGuardSessions(t, db); len(got) != 1 || got[0].State != StatePresented {
					t.Fatalf("sessions before first tick = %+v, want the recovered session to remain presented", got)
				}
			}
			tickReconcile(t, r, db, key)
			if got := readGuardSessions(t, db); len(got) != 0 {
				t.Fatalf("sessions after removal during startup = %+v", got)
			}
			assertReconcileClosures(t, r, db, key)
		})
	}
}

type reconcileFirstWrite struct {
	*store.Store
	gated          atomic.Bool
	ready, release chan struct{}
}

func (s *reconcileFirstWrite) Write(op store.Op, done func(error)) error {
	if !s.gated.CompareAndSwap(false, true) {
		return s.Store.Write(op, done)
	}
	return s.Store.Write(func(tx *sql.Tx) error {
		if err := op(tx); err != nil {
			return err
		}
		close(s.ready)
		<-s.release
		return nil
	}, done)
}

func reconcileKeysOnBothShards(t *testing.T, r *runtimeHarness, chat int64) []dispatch.Key {
	t.Helper()
	seen := make(map[int]bool)
	var keys []dispatch.Key
	for user := int64(1); user <= 128; user++ {
		key := keyOf(chat, user)
		var index int
		r.onShard(key, func(sh *dispatch.Shard) { index = sh.Index() })
		if !seen[index] || user <= 3 {
			seen[index] = true
			keys = append(keys, key)
		}
		if len(seen) == 2 && len(keys) >= 3 {
			return keys
		}
	}
	t.Fatal("could not route sessions to both shards")
	return nil
}

func seedReconcileSessions(t *testing.T, db *store.Store, now time.Time, keys ...dispatch.Key) {
	t.Helper()
	writes := newSessionWrites(db)
	writeGuardOp(t, db, func(tx *sql.Tx) error {
		for _, key := range keys {
			s := Session{Chat: key.A, User: key.B, QueryID: fmt.Sprintf("join-%d-%d", key.A, key.B), State: StatePresented,
				ReqDate: now.Unix(), UpdateID: key.B, RecvAt: now, PresentBy: now.Add(time.Second), Deadline: now.Add(time.Minute)}
			if err := writes.writeSession(tx, s); err != nil {
				return err
			}
		}
		return nil
	})
}

func startGuardForTest(t *testing.T, r *runtimeHarness) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), runtimeWait)
	defer cancel()
	if err := r.g.Start(ctx); err != nil {
		t.Fatal(err)
	}
}

func tickReconcile(t *testing.T, r *runtimeHarness, db *store.Store, keys ...dispatch.Key) {
	t.Helper()
	r.advance(0)
	for _, key := range keys {
		r.flush(key)
	}
	flushGuardStore(t, db)
}

func flushGuardStore(t *testing.T, db *store.Store) {
	t.Helper()
	writeGuardOp(t, db, func(*sql.Tx) error { return nil })
}

func assertReconcileClosures(t *testing.T, r *runtimeHarness, db *store.Store, keys ...dispatch.Key) {
	t.Helper()
	rows := readGuardRecentHistory(t, db, r.clock.Now().Add(-time.Second))
	if len(rows) != len(keys) {
		t.Fatalf("history has %d rows, want %d, got %+v", len(rows), len(keys), rows)
	}
	want := make(map[dispatch.Key]bool)
	for _, key := range keys {
		want[key] = true
	}
	for _, row := range rows {
		key := keyOf(row.Chat, row.User)
		if row.Result != ResultChatClosed || !want[key] {
			t.Errorf("unexpected closure = %+v", row)
		}
		delete(want, key)
	}
}

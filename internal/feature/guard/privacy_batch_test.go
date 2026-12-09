package guard

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/INKCR0W/yabot/internal/platform/dispatch"
	"github.com/INKCR0W/yabot/internal/platform/store"
	"github.com/INKCR0W/yabot/internal/tenant/contract"
)

type privacyBatchStore struct {
	*store.Store
	observe      atomic.Bool
	beforeWrite  func()
	beforeCommit func()
	afterCommit  func()
}

func (s *privacyBatchStore) WriteWait(ctx context.Context, op store.Op) error {
	if !s.observe.Load() {
		return s.Store.WriteWait(ctx, op)
	}
	if s.beforeWrite != nil {
		s.beforeWrite()
	}
	err := s.Store.WriteWait(ctx, func(tx *sql.Tx) error {
		if err := op(tx); err != nil {
			return err
		}
		if s.beforeCommit != nil {
			s.beforeCommit()
		}
		return nil
	})
	if err == nil && s.afterCommit != nil {
		s.afterCommit()
	}
	return err
}

func newPrivacyBatchRuntime(t *testing.T, db *privacyBatchStore) *runtimeHarness {
	t.Helper()
	return newRuntime(t, func(d *Deps, dispatcher *dispatch.Deps) {
		d.Store = db
		d.Verifiers = guardVerifierRegistry(t, apiVerifier{})
		dispatcher.Shards = 2
	})
}

func openPrivacySession(t *testing.T, r *runtimeHarness, chat, user, update int64, query string) {
	t.Helper()
	if err := r.accept(chat, user, update, query).Wait(runtimeWait); err != nil {
		t.Fatal(err)
	}
	r.send().Done(runtimeShutdownResult())
	r.flush(keyOf(chat, user))
	assertPrivacyOpen(t, r, chat, user, query, http.StatusOK)
}

func assertPrivacyOpen(t *testing.T, r *runtimeHarness, chat, user int64, query string, want int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), runtimeWait)
	defer cancel()
	response := r.guardRequestFor(ctx, "open", chat, user, query, r.clock.Now(), `{}`)
	if response.Code != want {
		t.Errorf("open status = %d, want %d (body %s)", response.Code, want, response.Body.String())
	}
}

func TestPrivacyDeleteUserClearsEveryShardBeforeBatching(t *testing.T) {
	var r *runtimeHarness
	var secondChat int64
	base := newGuardTestStore(t)
	var submissions, commits int
	db := &privacyBatchStore{Store: base, beforeWrite: func() {
		submissions++
		if submissions != 1 {
			return
		}
		assertPrivacyOpen(t, r, apiChat, apiUser, apiQuery, http.StatusNotFound)
		assertPrivacyOpen(t, r, secondChat, apiUser, "second-query", http.StatusNotFound)
		assertPrivacyOpen(t, r, apiChat, apiUser+1, "other-query", http.StatusOK)
	}, afterCommit: func() { commits++ }}
	r = newPrivacyBatchRuntime(t, db)
	secondChat = privacyChatOnOtherShard(t, r, apiChat, apiUser)
	openPrivacySession(t, r, apiChat, apiUser, 1, apiQuery)
	openPrivacySession(t, r, secondChat, apiUser, 2, "second-query")
	openPrivacySession(t, r, apiChat, apiUser+1, 3, "other-query")
	seedPrivacyHistory(t, base, apiChat, apiUser, r.clock.Now(), 999)
	db.observe.Store(true)

	ctx, cancel := context.WithTimeout(t.Context(), runtimeWait)
	defer cancel()
	if err := r.g.DeleteUser(ctx, apiUser); err != nil {
		t.Fatal(err)
	}
	if submissions != 3 || commits != 3 {
		t.Errorf("deleted 1001 rows with %d submissions and %d commits, want 3 each", submissions, commits)
	}
	assertPrivacyRowCounts(t, base, apiChat, 1, 0)
	assertPrivacyRowCounts(t, base, secondChat, 0, 0)
}

func privacyChatOnOtherShard(t *testing.T, r *runtimeHarness, chat, user int64) int64 {
	t.Helper()
	var first, current int
	r.onShard(keyOf(chat, user), func(sh *dispatch.Shard) { first = sh.Index() })
	for candidate := chat - 1; candidate >= chat-128; candidate-- {
		r.onShard(keyOf(candidate, user), func(sh *dispatch.Shard) { current = sh.Index() })
		if first != current {
			return candidate
		}
	}
	t.Fatal("did not find a chat on the other shard")
	return 0
}

func TestPrivacyPurgeChatRevalidatesBetweenBatches(t *testing.T) {
	for _, tc := range []struct {
		name            string
		validInitially  bool
		abortAfterFirst bool
		wantErr         error
		wantSession     int
		wantHistory     int
	}{
		{name: "invalid before memory", wantErr: contract.ErrAborted, wantSession: 1, wantHistory: 501},
		{name: "invalid after first commit", validInitially: true, abortAfterFirst: true, wantErr: contract.ErrAborted, wantHistory: 2},
		{name: "complete purge", validInitially: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const otherChat = apiChat - 1
			base := newGuardTestStore(t)
			var valid atomic.Bool
			valid.Store(tc.validInitially)
			db := &privacyBatchStore{Store: base, afterCommit: func() {
				if tc.abortAfterFirst {
					valid.Store(false)
				}
			}}
			r := newPrivacyBatchRuntime(t, db)
			openPrivacySession(t, r, apiChat, apiUser, 1, apiQuery)
			openPrivacySession(t, r, otherChat, apiUser, 2, "other-query")
			// Chat erasure allows receive times later than the current clock.
			seedPrivacyHistory(t, base, apiChat, apiUser, r.clock.Now().Add(time.Millisecond), 501)
			seedPrivacyHistory(t, base, otherChat, apiUser, r.clock.Now(), 1)
			db.observe.Store(true)

			ctx, cancel := context.WithTimeout(t.Context(), runtimeWait)
			defer cancel()
			if err := r.g.PurgeChat(ctx, apiChat, valid.Load); !errors.Is(err, tc.wantErr) {
				t.Errorf("PurgeChat = %v, want %v", err, tc.wantErr)
			}
			assertPrivacyRowCounts(t, base, apiChat, tc.wantSession, tc.wantHistory)
			assertPrivacyRowCounts(t, base, otherChat, 1, 1)
			wantStatus := http.StatusNotFound
			if tc.wantSession != 0 {
				wantStatus = http.StatusOK
			}
			assertPrivacyOpen(t, r, apiChat, apiUser, apiQuery, wantStatus)
			assertPrivacyOpen(t, r, otherChat, apiUser, "other-query", http.StatusOK)
		})
	}
}

func TestPrivacyPurgeChatAbortsQueuedBatchWhenInvalidated(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		base := newGuardTestStore(t)
		r := newPrivacyBatchRuntime(t, &privacyBatchStore{Store: base})
		openPrivacySession(t, r, apiChat, apiUser, 1, apiQuery)
		seedPrivacyHistory(t, base, apiChat, apiUser, r.clock.Now(), 1)

		paused, resume := make(chan struct{}), make(chan struct{})
		release := sync.OnceFunc(func() { close(resume) })
		defer release()
		settled := make(chan error, 1)
		if err := base.Write(func(*sql.Tx) error {
			close(paused)
			<-resume
			return nil
		}, func(err error) { settled <- err }); err != nil {
			t.Fatal(err)
		}
		takeRuntime(t, paused)

		var valid atomic.Bool
		valid.Store(true)
		result := make(chan error, 1)
		go func() { result <- r.g.PurgeChat(t.Context(), apiChat, valid.Load) }()
		// The purge can clear its shards and enqueue, but the writer cannot start its batch yet.
		synctest.Wait()
		assertFlowEmpty(t, result)
		valid.Store(false)

		release()
		if err := takeRuntime(t, settled); err != nil {
			t.Fatal(err)
		}
		err := takeRuntime(t, result)
		if _, ok := errors.AsType[*store.OpError](err); !ok || !errors.Is(err, contract.ErrAborted) {
			t.Errorf("PurgeChat = %v, want store operation error wrapping %v", err, contract.ErrAborted)
		}
		assertPrivacyRowCounts(t, base, apiChat, 1, 1)
	})
}

func TestPrivacyDeleteUserCanRetryFailedBatch(t *testing.T) {
	base := newGuardTestStore(t)
	r := newPrivacyBatchRuntime(t, &privacyBatchStore{Store: base})
	openPrivacySession(t, r, apiChat, apiUser, 1, apiQuery)
	seedPrivacyHistory(t, base, apiChat, apiUser, r.clock.Now(), 1)
	execGuardSQL(t, base, `CREATE TRIGGER reject_delete BEFORE DELETE ON guard_history
BEGIN SELECT RAISE(FAIL, 'cannot delete history'); END`)

	ctx, cancel := context.WithTimeout(t.Context(), runtimeWait)
	defer cancel()
	var opErr *store.OpError
	if err := r.g.DeleteUser(ctx, apiUser); !errors.As(err, &opErr) {
		t.Fatalf("DeleteUser = %v, want OpError", err)
	}
	assertPrivacyRowCounts(t, base, apiChat, 1, 1)
	assertPrivacyOpen(t, r, apiChat, apiUser, apiQuery, http.StatusNotFound)

	execGuardSQL(t, base, `DROP TRIGGER reject_delete`)
	if err := r.g.DeleteUser(ctx, apiUser); err != nil {
		t.Fatal(err)
	}
	assertPrivacyRowCounts(t, base, apiChat, 0, 0)
}

func TestPrivacyDeleteUserWaitsForQueuedBatchOnCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		base := newGuardTestStore(t)
		paused, resume := make(chan struct{}), make(chan struct{})
		release := sync.OnceFunc(func() { close(resume) })
		defer release()
		db := &privacyBatchStore{Store: base, beforeCommit: sync.OnceFunc(func() {
			close(paused)
			<-resume
		})}
		r := newPrivacyBatchRuntime(t, db)
		seedPrivacyHistory(t, base, apiChat, apiUser, r.clock.Now(), 501)
		db.observe.Store(true)

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- r.g.DeleteUser(ctx, apiUser) }()
		takeRuntime(t, paused)
		cancel()
		synctest.Wait()
		select {
		case err := <-done:
			t.Fatalf("DeleteUser returned %v before the batch settled", err)
		default:
		}
		assertPrivacyRowCounts(t, base, apiChat, 0, 501)
		release()
		if err := takeRuntime(t, done); !errors.Is(err, context.Canceled) {
			t.Errorf("DeleteUser = %v, want context cancellation", err)
		}
		assertPrivacyRowCounts(t, base, apiChat, 0, 1)
	})
}

func TestPrivacyDeleteUserExecutesBatchQueuedBehindPriorTransactionAfterCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		base := newGuardTestStore(t)
		var submissions int
		db := &privacyBatchStore{Store: base, beforeWrite: func() { submissions++ }}
		r := newPrivacyBatchRuntime(t, db)
		seedPrivacyHistory(t, base, apiChat, apiUser, r.clock.Now(), 501)
		db.observe.Store(true)

		paused, resume := make(chan struct{}), make(chan struct{})
		release := sync.OnceFunc(func() { close(resume) })
		defer release()
		prior := make(chan error, 1)
		if err := base.Write(func(*sql.Tx) error {
			close(paused)
			<-resume
			return nil
		}, func(err error) { prior <- err }); err != nil {
			t.Fatal(err)
		}
		takeRuntime(t, paused)

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- r.g.DeleteUser(ctx, apiUser) }()
		synctest.Wait()
		if submissions != 1 {
			t.Fatalf("deletion submitted %d batches while the writer was blocked, want one", submissions)
		}
		assertFlowEmpty(t, done)
		cancel()
		synctest.Wait()
		assertFlowEmpty(t, done)
		assertPrivacyRowCounts(t, base, apiChat, 0, 501)

		release()
		if err := takeRuntime(t, prior); err != nil {
			t.Fatal(err)
		}
		if err := takeRuntime(t, done); !errors.Is(err, context.Canceled) {
			t.Errorf("DeleteUser = %v, want context cancellation", err)
		}
		if submissions != 1 {
			t.Errorf("deletion submitted %d batches, want one", submissions)
		}
		assertPrivacyRowCounts(t, base, apiChat, 0, 1)
	})
}

func TestPrivacyDeleteUserWaitsForStartedShardOnCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		base := newGuardTestStore(t)
		r := newPrivacyBatchRuntime(t, &privacyBatchStore{Store: base})
		openPrivacySession(t, r, apiChat, apiUser, 1, apiQuery)
		paused, resume := make(chan struct{}), make(chan struct{})
		release := sync.OnceFunc(func() { close(resume) })
		defer release()
		k := keyOf(apiChat, apiUser)
		r.onShard(k, func(sh *dispatch.Shard) {
			sh.Hold(k)
			sh.DeferInternal(k, dispatch.Item{
				Run: func(context.Context, *dispatch.Shard) {},
				Abort: func(error) {
					close(paused)
					<-resume
				},
			})
		})

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- r.g.DeleteUser(ctx, apiUser) }()
		takeRuntime(t, paused)
		cancel()
		synctest.Wait()
		select {
		case err := <-done:
			t.Fatalf("DeleteUser returned %v before shard cleanup settled", err)
		default:
		}
		release()
		if err := takeRuntime(t, done); !errors.Is(err, context.Canceled) {
			t.Errorf("DeleteUser = %v, want context cancellation", err)
		}
		assertPrivacyRowCounts(t, base, apiChat, 1, 0)
		assertPrivacyOpen(t, r, apiChat, apiUser, apiQuery, http.StatusNotFound)
	})
}

func TestPrivacyDeleteUserReturnsBusyWhenWriteQueueIsFull(t *testing.T) {
	base := newGuardTestStore(t)
	r := newPrivacyBatchRuntime(t, &privacyBatchStore{Store: base})
	openPrivacySession(t, r, apiChat, apiUser, 1, apiQuery)
	paused, resume := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(resume) })
	defer release()
	settled := make(chan error, 1)
	if err := base.Write(func(*sql.Tx) error {
		close(paused)
		<-resume
		return nil
	}, func(err error) { settled <- err }); err != nil {
		t.Fatal(err)
	}
	takeRuntime(t, paused)
	for i := 0; ; i++ {
		if i == 128 {
			t.Fatal("could not fill the write queue")
		}
		err := base.Write(func(*sql.Tx) error { return nil }, func(err error) {
			if err != nil {
				t.Errorf("queued write: %v", err)
			}
		})
		if errors.Is(err, store.ErrBusy) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	result := make(chan error, 1)
	go func() { result <- r.g.DeleteUser(t.Context(), apiUser) }()
	if err := takeRuntime(t, result); !errors.Is(err, store.ErrBusy) {
		t.Errorf("DeleteUser = %v, want ErrBusy", err)
	}
	assertPrivacyOpen(t, r, apiChat, apiUser, apiQuery, http.StatusNotFound)
	release()
	if err := takeRuntime(t, settled); err != nil {
		t.Fatal(err)
	}
	assertPrivacyRowCounts(t, base, apiChat, 1, 0)
}

func seedPrivacyHistory(t *testing.T, db *store.Store, chat, user int64, recvAt time.Time, n int) {
	t.Helper()
	s := Session{Chat: chat, User: user, State: StatePresenting, RecvAt: recvAt, PresentBy: recvAt}
	writes := newSessionWrites(db)
	writeGuardOp(t, db, func(tx *sql.Tx) error {
		for range n {
			if err := writes.insertHistory(tx, s, ResultExpired, recvAt.Add(time.Second)); err != nil {
				return err
			}
		}
		return nil
	})
}

func assertPrivacyRowCounts(t *testing.T, db *store.Store, chat int64, wantSessions, wantHistory int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), runtimeWait)
	defer cancel()
	var sessions, history int
	err := db.Read().QueryRowContext(ctx, `SELECT
		(SELECT count(*) FROM guard_sessions WHERE chat_id = ?),
		(SELECT count(*) FROM guard_history WHERE chat_id = ?)`, chat, chat).Scan(&sessions, &history)
	if err != nil {
		t.Fatal(err)
	}
	if sessions != wantSessions || history != wantHistory {
		t.Errorf("chat %d has (%d sessions, %d history), want (%d, %d)", chat, sessions, history, wantSessions, wantHistory)
	}
}

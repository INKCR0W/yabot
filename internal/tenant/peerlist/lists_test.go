package peerlist_test

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/INKCR0W/yabot/internal/platform/obs"
	"github.com/INKCR0W/yabot/internal/platform/store"
	"github.com/INKCR0W/yabot/internal/platform/store/storetest"
	"github.com/INKCR0W/yabot/internal/tenant/contract"
	"github.com/INKCR0W/yabot/internal/tenant/peerlist"
	"github.com/VictoriaMetrics/metrics"
)

func openStore(t *testing.T, dir string) *store.Store {
	t.Helper()
	ctx := t.Context()
	s, err := store.Open(ctx, store.Deps{
		Dir: dir, CacheKiB: 8000, WriteQueue: 8, CheckpointInterval: time.Hour, BackupKeep: 1,
		Metrics: metrics.NewSet(), Health: obs.NewHealth(),
		Fatal: func(component string, err error) { t.Errorf("%s fatal: %v", component, err) },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { stopStore(t, s) })
	if err := s.Migrate(ctx, peerlist.Migrations()); err != nil {
		t.Fatal(err)
	}
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	return s
}

func stopStore(t *testing.T, s *store.Store) {
	t.Helper()
	if err := s.Stop(context.Background()); err != nil {
		t.Error(err)
	}
}

func startLists(t *testing.T, s peerlist.Store, now func() time.Time) *peerlist.Lists {
	t.Helper()
	lists, err := peerlist.New(peerlist.Deps{Store: s, Now: now})
	if err != nil {
		t.Fatal(err)
	}
	if err := lists.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	return lists
}

func execSQL(t *testing.T, s *store.Store, query string, args ...any) {
	t.Helper()
	if err := s.WriteWait(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.Exec(query, args...)
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

func seedPeers(t *testing.T, s *store.Store, kind peerlist.Kind, chatID int64, count int) {
	t.Helper()
	execSQL(t, s, `WITH RECURSIVE ids(id) AS (VALUES (1) UNION ALL SELECT id + 1 FROM ids WHERE id < ?)
		INSERT INTO peer_lists (list, chat_id, peer_id, added_at) SELECT ?, ?, id, 123 FROM ids`, count, kind, chatID)
}

func addPeer(t *testing.T, lists *peerlist.Lists, kind peerlist.Kind, chatID, peerID int64) {
	t.Helper()
	if err := lists.Add(t.Context(), kind, chatID, peerID, nil); err != nil {
		t.Fatalf("add %s peer %d in chat %d: %v", kind, peerID, chatID, err)
	}
}

func readPage(t *testing.T, lists *peerlist.Lists, kind peerlist.Kind, chatID, after int64) ([]peerlist.Entry, int64, bool) {
	t.Helper()
	entries, next, more, err := lists.Page(t.Context(), kind, chatID, after)
	if err != nil {
		t.Fatal(err)
	}
	return entries, next, more
}

func readAll(t *testing.T, lists *peerlist.Lists, kind peerlist.Kind, chatID int64) []peerlist.Entry {
	t.Helper()
	var all []peerlist.Entry
	for after, more := int64(math.MinInt64), true; more; {
		var entries []peerlist.Entry
		entries, after, more = readPage(t, lists, kind, chatID, after)
		all = append(all, entries...)
	}
	return all
}

func assertPeer(t *testing.T, lists *peerlist.Lists, chatID, peerID int64, wantBlacklisted, wantOperator bool) {
	t.Helper()
	if got := lists.Blacklisted(chatID, peerID); got != wantBlacklisted {
		t.Errorf("Blacklisted(%d, %d) = %t, want %t", chatID, peerID, got, wantBlacklisted)
	}
	if got := lists.Operator(chatID, peerID); got != wantOperator {
		t.Errorf("Operator(%d, %d) = %t, want %t", chatID, peerID, got, wantOperator)
	}
}

func TestMembershipSurvivesRestart(t *testing.T) {
	const chat, otherChat = int64(-100), int64(-200)
	dir := storetest.TempDir(t)
	s := openStore(t, dir)
	lists := startLists(t, s, nil)
	addPeer(t, lists, peerlist.Blacklist, chat, 1)
	assertPeer(t, lists, chat, 1, true, false)
	addPeer(t, lists, peerlist.Operators, chat, 1)
	addPeer(t, lists, peerlist.Blacklist, otherChat, 1)
	addPeer(t, lists, peerlist.Blacklist, chat, 2)
	addPeer(t, lists, peerlist.Operators, otherChat, 2)
	addPeer(t, lists, peerlist.Blacklist, peerlist.Global, 3)
	addPeer(t, lists, peerlist.Blacklist, peerlist.Global, otherChat)

	for _, wantRemoved := range []bool{true, false} {
		removed, err := lists.Remove(t.Context(), peerlist.Blacklist, chat, 1, nil)
		if err != nil || removed != wantRemoved {
			t.Fatalf("Remove = (%t, %v), want (%t, nil)", removed, err, wantRemoved)
		}
	}
	addPeer(t, lists, peerlist.Operators, chat, 2)
	assertPeer(t, lists, chat, 2, true, true)
	if removed, err := lists.Remove(t.Context(), peerlist.Operators, chat, 2, nil); err != nil || !removed {
		t.Fatalf("Remove operator = (%t, %v), want (true, nil)", removed, err)
	}
	assertPeer(t, lists, chat, 2, true, false)

	check := func(lists *peerlist.Lists) {
		t.Helper()
		assertPeer(t, lists, chat, 1, false, true)
		assertPeer(t, lists, otherChat, 1, true, false)
		assertPeer(t, lists, chat, 2, true, false)
		assertPeer(t, lists, otherChat, 2, false, true)
		assertPeer(t, lists, chat, 3, true, false)
		assertPeer(t, lists, otherChat, 3, true, false)
		if lists.Banned(chat) || !lists.Banned(otherChat) {
			t.Error("unexpected banned chat membership")
		}
		for _, tc := range []struct {
			kind         peerlist.Kind
			chatID, peer int64
			want         bool
		}{
			{peerlist.Operators, chat, 1, true}, {peerlist.Blacklist, chat, 1, false}, {peerlist.Blacklist, chat, 2, true},
			{peerlist.Blacklist, chat, 3, false}, {peerlist.Blacklist, peerlist.Global, 3, true}, {peerlist.Operators, peerlist.Global, 3, false},
		} {
			if got := lists.Listed(tc.kind, tc.chatID, tc.peer); got != tc.want {
				t.Errorf("Listed(%s, %d, %d) = %t, want %t", tc.kind, tc.chatID, tc.peer, got, tc.want)
			}
		}
	}
	check(lists)
	stopStore(t, s)
	lists = startLists(t, openStore(t, dir), nil)
	check(lists)
	if removed, err := lists.Remove(t.Context(), peerlist.Blacklist, peerlist.Global, otherChat, nil); err != nil || !removed {
		t.Fatalf("Remove banned chat = (%t, %v), want (true, nil)", removed, err)
	}
	if lists.Banned(otherChat) {
		t.Error("chat is still banned after its removal")
	}
}

func TestListCapacityAndIdempotency(t *testing.T) {
	const chat = int64(-100)
	s := openStore(t, storetest.TempDir(t))
	limits := map[peerlist.Kind]int64{peerlist.Blacklist: 100_000, peerlist.Operators: 1000}
	for kind, limit := range limits {
		seedPeers(t, s, kind, chat, int(limit)-1)
	}
	seedPeers(t, s, peerlist.Blacklist, peerlist.Global, 100_000)
	now := time.Unix(200, 999)
	lists := startLists(t, s, func() time.Time { return now })
	for kind, limit := range limits {
		t.Run(string(kind), func(t *testing.T) {
			ctx := t.Context()
			contains := lists.Blacklisted
			if kind == peerlist.Operators {
				contains = lists.Operator
			}
			addedAt := now.Unix()
			addPeer(t, lists, kind, chat, limit)
			now = now.Add(time.Hour)
			addPeer(t, lists, kind, chat, limit)
			if err := lists.Add(ctx, kind, chat, limit+1, nil); !errors.Is(err, peerlist.ErrFull) {
				t.Fatalf("Add to full list = %v, want ErrFull", err)
			}
			entries, _, more := readPage(t, lists, kind, chat, limit-1)
			if len(entries) != 1 || entries[0].PeerID != limit || !entries[0].AddedAt.Equal(time.Unix(addedAt, 0)) || more {
				t.Fatalf("Page after rejected addition = %v, more=%t, want peer %d at %d", entries, more, limit, addedAt)
			}
			if contains(chat, limit+1) {
				t.Error("rejected peer is present in the cache")
			}
			if removed, err := lists.Remove(ctx, kind, chat, 1, nil); err != nil || !removed {
				t.Fatalf("Remove = (%t, %v), want (true, nil)", removed, err)
			}
			addPeer(t, lists, kind, chat, limit+1)
			if !contains(chat, limit+1) {
				t.Error("accepted peer is absent from the cache")
			}
			entries, _, more = readPage(t, lists, kind, chat, limit)
			if len(entries) != 1 || entries[0].PeerID != limit+1 || more {
				t.Fatalf("Page after freeing capacity = %v, more=%t, want peer %d", entries, more, limit+1)
			}
		})
	}
	addPeer(t, lists, peerlist.Blacklist, peerlist.Global, 100_001)
	assertPeer(t, lists, -200, 100_001, true, false)
	entries, _, more := readPage(t, lists, peerlist.Blacklist, peerlist.Global, 100_000)
	if len(entries) != 1 || entries[0].PeerID != 100_001 || more {
		t.Errorf("global Page = %v, more=%t, want peer 100001", entries, more)
	}
}

func TestStaleWritesLeaveListsUnchanged(t *testing.T) {
	const chat = int64(-100)
	s := openStore(t, storetest.TempDir(t))
	seedPeers(t, s, peerlist.Blacklist, chat, 1000)
	lists := startLists(t, s, nil)
	invalid := func() bool { return false }
	for _, peerID := range []int64{1000, 1001} {
		if err := lists.Add(t.Context(), peerlist.Blacklist, chat, peerID, invalid); !errors.Is(err, peerlist.ErrStale) {
			t.Errorf("stale Add(%d) = %v, want ErrStale", peerID, err)
		}
		removed, err := lists.Remove(t.Context(), peerlist.Blacklist, chat, peerID, invalid)
		if removed || !errors.Is(err, peerlist.ErrStale) {
			t.Errorf("stale Remove(%d) = (%t, %v), want (false, ErrStale)", peerID, removed, err)
		}
	}
	assertPeer(t, lists, chat, 1000, true, false)
	assertPeer(t, lists, chat, 1001, false, false)
	entries, _, more := readPage(t, lists, peerlist.Blacklist, chat, 999)
	if len(entries) != 1 || entries[0].PeerID != 1000 || entries[0].AddedAt.Unix() != 123 || more {
		t.Errorf("Page after stale writes = %v, more=%t, want original peer 1000", entries, more)
	}
}

func TestCommitFailureLeavesListsUnchanged(t *testing.T) {
	const chat = int64(-100)
	for _, tc := range []struct {
		name, action string
		write        func(context.Context, *peerlist.Lists) error
	}{
		{"add", "INSERT", func(ctx context.Context, lists *peerlist.Lists) error {
			return lists.Add(ctx, peerlist.Blacklist, chat, 2, nil)
		}},
		{"remove", "DELETE", func(ctx context.Context, lists *peerlist.Lists) error {
			removed, err := lists.Remove(ctx, peerlist.Blacklist, chat, 1, nil)
			if removed {
				return errors.New("remove reported a rolled-back deletion")
			}
			return err
		}},
		{"purge", "DELETE", func(ctx context.Context, lists *peerlist.Lists) error {
			return lists.PurgeChat(ctx, chat, func() bool { return true })
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := openStore(t, storetest.TempDir(t))
			seedPeers(t, s, peerlist.Blacklist, chat, 1)
			lists := startLists(t, s, nil)
			execSQL(t, s, `CREATE TABLE parent (id INTEGER PRIMARY KEY);
				CREATE TABLE child (id INTEGER REFERENCES parent(id) DEFERRABLE INITIALLY DEFERRED);
				CREATE TRIGGER reject_commit AFTER `+tc.action+` ON peer_lists
				BEGIN INSERT INTO child VALUES (1); END;`)
			if err := tc.write(t.Context(), lists); !errors.Is(err, store.ErrAborted) {
				t.Fatalf("write = %v, want batch commit failure", err)
			}
			assertPeer(t, lists, chat, 1, true, false)
			assertPeer(t, lists, chat, 2, false, false)
			entries, _, more := readPage(t, lists, peerlist.Blacklist, chat, math.MinInt64)
			if len(entries) != 1 || entries[0].PeerID != 1 || entries[0].AddedAt.Unix() != 123 || more {
				t.Errorf("Page after rollback = %v, more=%t, want original peer 1", entries, more)
			}
		})
	}
}

func TestPageBoundariesAndSignedOrder(t *testing.T) {
	for _, tc := range []struct {
		name        string
		rows, first int
		next        int64
		more        bool
	}{
		{name: "empty"},
		{name: "exact page", rows: 50, first: 50, next: 48},
		{name: "one extra", rows: 51, first: 50, next: 48, more: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := openStore(t, storetest.TempDir(t))
			if tc.rows != 0 {
				seedPeers(t, s, peerlist.Blacklist, peerlist.Global, tc.rows-2)
				execSQL(t, s, `INSERT INTO peer_lists VALUES ('blacklist', 0, -1, 123), ('blacklist', 0, -2, 123)`)
			}
			lists := startLists(t, s, nil)
			entries, next, more := readPage(t, lists, peerlist.Blacklist, peerlist.Global, math.MinInt64)
			if len(entries) != tc.first || next != tc.next || more != tc.more {
				t.Fatalf("first page = (%d entries, next=%d, more=%t), want (%d, %d, %t)", len(entries), next, more, tc.first, tc.next, tc.more)
			}
			for i, entry := range entries {
				wantID := int64(i - 1)
				if i < 2 {
					wantID--
				}
				if entry.PeerID != wantID || entry.AddedAt.Unix() != 123 {
					t.Fatalf("entry %d = %+v, want peer %d at 123", i, entry, wantID)
				}
			}
			if tc.more {
				entries, next, more = readPage(t, lists, peerlist.Blacklist, peerlist.Global, next)
				if len(entries) != 1 || entries[0].PeerID != 49 || next != 49 || more {
					t.Errorf("second page = (%v, next=%d, more=%t), want peer 49 with no continuation", entries, next, more)
				}
			}
		})
	}
}

func TestPurgeChatRemovesOnlyCommittedBatchRows(t *testing.T) {
	const chat, otherChat = int64(-100), int64(-200)
	for _, tc := range []struct {
		name          string
		abortAt       int
		wantRemaining int
		wantErr       error
	}{
		{name: "complete"},
		{name: "abort between batches", abortAt: 2, wantRemaining: 101, wantErr: contract.ErrAborted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := openStore(t, storetest.TempDir(t))
			seedPeers(t, s, peerlist.Blacklist, chat, 400)
			seedPeers(t, s, peerlist.Operators, chat, 201)
			seedPeers(t, s, peerlist.Blacklist, otherChat, 1)
			seedPeers(t, s, peerlist.Operators, otherChat, 1)
			lists := startLists(t, s, nil)
			addPeer(t, lists, peerlist.Blacklist, peerlist.Global, chat)
			checks := 0
			err := lists.PurgeChat(t.Context(), chat, func() bool {
				checks++
				return checks != tc.abortAt
			})
			if !errors.Is(err, tc.wantErr) || checks != 2 {
				t.Fatalf("PurgeChat = %v after %d checks, want %v after 2 checks", err, checks, tc.wantErr)
			}
			blacklist := readAll(t, lists, peerlist.Blacklist, chat)
			operators := readAll(t, lists, peerlist.Operators, chat)
			if n := len(blacklist) + len(operators); n != tc.wantRemaining {
				t.Fatalf("PurgeChat left %d rows, want %d", n, tc.wantRemaining)
			}
			blackIDs, operatorIDs := make(map[int64]bool), make(map[int64]bool)
			for _, entry := range blacklist {
				blackIDs[entry.PeerID] = true
			}
			for _, entry := range operators {
				operatorIDs[entry.PeerID] = true
			}
			for id := int64(1); id <= 400; id++ {
				assertPeer(t, lists, chat, id, blackIDs[id], operatorIDs[id])
			}
			assertPeer(t, lists, otherChat, 1, true, true)
			if !lists.Banned(chat) {
				t.Error("PurgeChat removed the global ban from memory")
			}
			for _, scope := range []struct {
				kind     peerlist.Kind
				chat, id int64
			}{
				{peerlist.Blacklist, otherChat, 1},
				{peerlist.Operators, otherChat, 1},
				{peerlist.Blacklist, peerlist.Global, chat},
			} {
				entries, _, more := readPage(t, lists, scope.kind, scope.chat, math.MinInt64)
				if len(entries) != 1 || entries[0].PeerID != scope.id || more {
					t.Errorf("unrelated list (%s, %d) = %v, more=%t, want peer %d", scope.kind, scope.chat, entries, more, scope.id)
				}
			}
		})
	}
}

func TestWritesCheckValidityInTransaction(t *testing.T) {
	const chat = int64(-100)
	for _, tc := range []struct {
		name  string
		write func(context.Context, *peerlist.Lists, func() bool) error
		want  error
	}{
		{"add", func(ctx context.Context, lists *peerlist.Lists, valid func() bool) error {
			return lists.Add(ctx, peerlist.Blacklist, chat, 2, valid)
		}, peerlist.ErrStale},
		{"remove", func(ctx context.Context, lists *peerlist.Lists, valid func() bool) error {
			_, err := lists.Remove(ctx, peerlist.Blacklist, chat, 1, valid)
			return err
		}, peerlist.ErrStale},
		{"purge", func(ctx context.Context, lists *peerlist.Lists, valid func() bool) error {
			return lists.PurgeChat(ctx, chat, valid)
		}, contract.ErrAborted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := openStore(t, storetest.TempDir(t))
			seedPeers(t, s, peerlist.Blacklist, chat, 1)
			revoked := false
			lists := startLists(t, hookedStore{Store: s, beforeWrite: func() { revoked = true }}, nil)
			if err := tc.write(t.Context(), lists, func() bool { return !revoked }); !errors.Is(err, tc.want) {
				t.Errorf("write invalidated before its transaction = %v, want %v", err, tc.want)
			}
			assertPeer(t, lists, chat, 1, true, false)
			assertPeer(t, lists, chat, 2, false, false)
		})
	}
}

func TestWriterPublishesMembership(t *testing.T) {
	const chat = int64(-100)
	s := openStore(t, storetest.TempDir(t))
	var published []bool
	var lists *peerlist.Lists
	lists = startLists(t, hookedStore{Store: s, settled: func() {
		published = append(published, lists.Blacklisted(chat, 1))
	}}, nil)
	ctx, cancel := context.WithCancel(t.Context())
	readMembership := func() {
		lists.Blacklisted(chat, 1)
		lists.Operator(chat, 1)
		lists.Banned(chat)
	}
	started := make(chan struct{})
	var reader sync.WaitGroup
	reader.Go(func() {
		readMembership()
		close(started)
		for ctx.Err() == nil {
			readMembership()
		}
	})
	defer reader.Wait()
	defer cancel()
	<-started
	valid := func() bool { return true }
	if err := lists.Add(t.Context(), peerlist.Blacklist, chat, 1, valid); err != nil {
		t.Fatal(err)
	}
	if removed, err := lists.Remove(t.Context(), peerlist.Blacklist, chat, 1, valid); err != nil || !removed {
		t.Fatalf("Remove = (%t, %v), want (true, nil)", removed, err)
	}
	addPeer(t, lists, peerlist.Blacklist, chat, 1)
	if err := lists.PurgeChat(t.Context(), chat, valid); err != nil {
		t.Fatal(err)
	}
	if want := []bool{true, false, true, false}; !slices.Equal(published, want) {
		t.Errorf("membership after each callback = %v, want %v", published, want)
	}
}

func TestCanceledAddSkipsEnqueue(t *testing.T) {
	s := openStore(t, storetest.TempDir(t))
	lists := startLists(t, hookedStore{Store: s, beforeWrite: func() { t.Error("canceled Add was enqueued") }}, nil)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := lists.Add(ctx, peerlist.Blacklist, -100, 1, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("Add = %v, want context.Canceled", err)
	}
}

func TestAcceptedAddWaitsForCallbackAfterCancellation(t *testing.T) {
	dir := storetest.TempDir(t)
	synctest.Test(t, func(t *testing.T) {
		s := openStore(t, dir)
		committed, callback := make(chan struct{}), make(chan struct{})
		release := sync.OnceFunc(func() { close(callback) })
		defer release()
		lists := startLists(t, callbackGate{Store: s, committed: committed, callback: callback}, nil)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		result := make(chan error, 1)
		go func() { result <- lists.Add(ctx, peerlist.Blacklist, -100, 1, nil) }()
		select {
		case <-committed:
		case err := <-result:
			t.Fatalf("Add returned before commit: %v", err)
		}
		if lists.Blacklisted(-100, 1) {
			t.Error("Add published membership before its completion callback")
		}
		cancel()
		synctest.Wait()
		select {
		case err := <-result:
			t.Fatalf("Add returned after cancellation before its callback: %v", err)
		default:
		}
		release()
		if err := <-result; err != nil {
			t.Fatalf("committed Add = %v, want nil", err)
		}
		if !lists.Blacklisted(-100, 1) {
			t.Error("committed Add was not visible when it returned")
		}
	})
}

type callbackGate struct {
	*store.Store
	committed chan<- struct{}
	callback  <-chan struct{}
}

func (g callbackGate) Write(op store.Op, done func(error)) error {
	return g.Store.Write(op, func(err error) {
		close(g.committed)
		<-g.callback
		done(err)
	})
}

type hookedStore struct {
	*store.Store
	beforeWrite, settled func()
}

func (h hookedStore) Write(op store.Op, done func(error)) error {
	if h.beforeWrite != nil {
		h.beforeWrite()
	}
	if h.settled == nil {
		return h.Store.Write(op, done)
	}
	finished := make(chan struct{})
	err := h.Store.Write(op, func(err error) {
		done(err)
		h.settled()
		close(finished)
	})
	if err == nil {
		<-finished
	}
	return err
}

func TestUpgradeKeepsExistingLists(t *testing.T) {
	dir := storetest.TempDir(t)
	open := func(migrations []store.Migration) *store.Store {
		s, err := store.Open(t.Context(), store.Deps{
			Dir: dir, CacheKiB: 8000, WriteQueue: 8, CheckpointInterval: time.Hour, BackupKeep: 1,
			Metrics: metrics.NewSet(), Health: obs.NewHealth(), Fatal: func(name string, err error) { t.Errorf("%s: %v", name, err) },
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Migrate(t.Context(), migrations); err != nil {
			t.Fatal(err)
		}
		if err := s.Start(t.Context()); err != nil {
			t.Fatal(err)
		}
		return s
	}
	old := open(peerlist.Migrations()[:1])
	seedPeers(t, old, peerlist.Blacklist, peerlist.Global, 2)
	seedPeers(t, old, peerlist.Blacklist, -5, 3)
	seedPeers(t, old, peerlist.Operators, -5, 1)
	stopStore(t, old)

	s := open(peerlist.Migrations())
	t.Cleanup(func() { stopStore(t, s) })
	lists := startLists(t, s, nil)
	if global, chat, operators := lists.Count(peerlist.Blacklist, peerlist.Global), lists.Count(peerlist.Blacklist, -5), lists.Count(peerlist.Operators, -5); global != 2 || chat != 3 || operators != 1 {
		t.Errorf("lists after the upgrade = %d global, %d blacklist, %d operators; want 2, 3, 1", global, chat, operators)
	}
	if entries := readAll(t, lists, peerlist.Blacklist, -5); entries[0].AddedAt.Unix() != 123 {
		t.Errorf("added at %v, want the stored time", entries[0].AddedAt)
	}
	addPeer(t, lists, peerlist.Managers, -5, 9)
	if got := lists.ChatsListing(peerlist.Managers, 9); !slices.Equal(got, []int64{-5}) {
		t.Errorf("chats listing 9 = %v, want [-5]", got)
	}
}

func TestDeleteUserLeavesOtherAdminsAndLists(t *testing.T) {
	const chatCount = 501 // More than one batch.
	s := openStore(t, storetest.TempDir(t))
	execSQL(t, s, `WITH RECURSIVE ids(id) AS (VALUES (1) UNION ALL SELECT id + 1 FROM ids WHERE id < ?)
		INSERT INTO peer_lists (list, chat_id, peer_id, added_at) SELECT 'admins', -id, 7, 1 FROM ids`, chatCount)
	lists := startLists(t, s, nil)
	addPeer(t, lists, peerlist.Admins, -1, 8)
	addPeer(t, lists, peerlist.Managers, -1, 7)
	if err := lists.DeleteUser(t.Context(), 7); err != nil {
		t.Fatal(err)
	}
	if got := lists.ChatsListing(peerlist.Admins, 7); len(got) != 0 {
		t.Errorf("%d chats still list the user as an administrator", len(got))
	}
	for _, entry := range []struct {
		kind peerlist.Kind
		id   int64
	}{{peerlist.Admins, 8}, {peerlist.Managers, 7}} {
		if got := readAll(t, lists, entry.kind, -1); len(got) != 1 || got[0].PeerID != entry.id {
			t.Errorf("%s = %v, want only %d", entry.kind, got, entry.id)
		}
	}
}

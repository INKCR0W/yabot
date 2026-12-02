package guard

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/INKCR0W/yabot/internal/platform/store"
)

const (
	privacySessionKeys = `SELECT chat_id, user_id FROM guard_sessions`
	privacyHistoryKeys = `SELECT chat_id, user_id FROM guard_history`
)

func TestPrivacyDeletionScope(t *testing.T) {
	// Deletion compares whole milliseconds, so a request later in the same millisecond is also deleted.
	cutoff := time.Unix(1_700_000_000, 900_000).UTC()
	sessions := []Session{
		{Chat: -31, User: 11, State: StatePresenting, RecvAt: cutoff.Add(-time.Millisecond), PresentBy: cutoff.Add(-time.Millisecond)},
		{Chat: -32, User: 11, State: StatePresenting, RecvAt: cutoff.Add(50 * time.Microsecond), PresentBy: cutoff},
		{Chat: -33, User: 11, State: StatePresenting, RecvAt: cutoff.Add(time.Millisecond), PresentBy: cutoff.Add(time.Millisecond)},
		{Chat: -31, User: 12, State: StatePresenting, RecvAt: cutoff, PresentBy: cutoff},
		{Chat: -32, User: 12, State: StatePresenting, RecvAt: cutoff, PresentBy: cutoff},
	}

	for _, tc := range []struct {
		name      string
		delete    func(*int) store.Op
		survivors [][2]int64
	}{
		{
			name:      "user",
			delete:    func(deleted *int) store.Op { return deleteUserBatch(11, cutoff, deleted) },
			survivors: [][2]int64{{-33, 11}, {-31, 12}, {-32, 12}},
		},
		{
			name:      "chat",
			delete:    func(deleted *int) store.Op { return deleteChatBatch(-31, deleted) },
			survivors: [][2]int64{{-32, 11}, {-33, 11}, {-32, 12}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := newGuardTestStore(t)
			seedGuardPrivacyRows(t, db, sessions, sessions, cutoff.Add(time.Hour))

			var deleted int
			writeGuardOp(t, db, tc.delete(&deleted))
			if deleted != 4 {
				t.Fatalf("deleted %d rows, want 4", deleted)
			}
			want := make(map[[2]int64]int, len(tc.survivors))
			for _, key := range tc.survivors {
				want[key]++
			}
			for _, query := range []string{privacySessionKeys, privacyHistoryKeys} {
				if got := guardPrivacyKeys(t, db.Read(), query); !maps.Equal(got, want) {
					t.Errorf("rows for %q = %v, want %v", query, got, want)
				}
			}
		})
	}
}

func TestPrivacyDeletionBatchesShareLimit(t *testing.T) {
	cutoff := time.Unix(1_700_000_000, 0).UTC()
	type batch struct{ deleted, remaining int }
	shapes := []struct {
		sessions, history int
		batches           []batch
	}{
		{490, 16, []batch{{500, 6}, {6, 0}, {0, 0}}},
		{501, 1, []batch{{500, 2}, {2, 0}, {0, 0}}},
	}
	for _, tc := range []struct {
		name   string
		pair   func(int) (chat, user int64)
		delete func(*int) store.Op
	}{
		{
			name:   "user",
			pair:   func(i int) (int64, int64) { return -1000 - int64(i), 11 },
			delete: func(deleted *int) store.Op { return deleteUserBatch(11, cutoff, deleted) },
		},
		{
			name:   "chat",
			pair:   func(i int) (int64, int64) { return -31, 1000 + int64(i) },
			delete: func(deleted *int) store.Op { return deleteChatBatch(-31, deleted) },
		},
	} {
		for _, shape := range shapes {
			t.Run(fmt.Sprintf("%s with %d sessions", tc.name, shape.sessions), func(t *testing.T) {
				db := newGuardTestStore(t)
				rows := make([]Session, shape.sessions)
				for i := range rows {
					chat, user := tc.pair(i)
					rows[i] = Session{Chat: chat, User: user, State: StatePresenting, RecvAt: cutoff, PresentBy: cutoff}
				}
				seedGuardPrivacyRows(t, db, rows, rows[:shape.history], cutoff.Add(time.Hour))

				for _, batch := range shape.batches {
					var deleted int
					writeGuardOp(t, db, tc.delete(&deleted))
					if deleted != batch.deleted {
						t.Fatalf("deleted %d rows, want %d", deleted, batch.deleted)
					}
					var remaining int
					err := db.Read().QueryRowContext(t.Context(), `SELECT
						(SELECT count(*) FROM guard_sessions) + (SELECT count(*) FROM guard_history)`).Scan(&remaining)
					if err != nil {
						t.Fatal(err)
					}
					if remaining != batch.remaining {
						t.Fatalf("%d rows remain, want %d", remaining, batch.remaining)
					}
				}
			})
		}
	}
}

func TestPrivacyDeletionRollsBackWhenHistoryFails(t *testing.T) {
	cutoff := time.Unix(1_700_000_000, 0).UTC()
	row := Session{Chat: -31, User: 11, State: StatePresenting, RecvAt: cutoff, PresentBy: cutoff}
	for name, del := range map[string]func(*int) store.Op{
		"user": func(deleted *int) store.Op { return deleteUserBatch(11, cutoff, deleted) },
		"chat": func(deleted *int) store.Op { return deleteChatBatch(-31, deleted) },
	} {
		t.Run(name, func(t *testing.T) {
			db := newGuardTestStore(t)
			seedGuardPrivacyRows(t, db, []Session{row}, []Session{row}, cutoff)
			execGuardSQL(t, db, `CREATE TRIGGER reject_delete BEFORE DELETE ON guard_history
BEGIN SELECT RAISE(FAIL, 'cannot delete history'); END`)
			ctx, cancel := context.WithTimeout(t.Context(), guardTestWait)
			defer cancel()
			var deleted int
			var opErr *store.OpError
			if err := db.WriteWait(ctx, del(&deleted)); !errors.As(err, &opErr) {
				t.Fatalf("delete = %v, want OpError", err)
			}
			want := map[[2]int64]int{{-31, 11}: 1}
			for _, query := range []string{privacySessionKeys, privacyHistoryKeys} {
				if got := guardPrivacyKeys(t, db.Read(), query); !maps.Equal(got, want) {
					t.Errorf("rows for %q after rollback = %v, want %v", query, got, want)
				}
			}
		})
	}
}

func TestDeleteExpiredHistory(t *testing.T) {
	db := newGuardTestStore(t)
	cutoff := time.Unix(1_700_000_000, 0).UTC()
	session := Session{Chat: -31, User: 11, State: StatePresenting, RecvAt: cutoff.Add(-time.Hour), PresentBy: cutoff.Add(-time.Hour)}
	before := cutoff.Add(-time.Millisecond)
	after := cutoff.Add(time.Millisecond)
	for _, closedAt := range []time.Time{before, before, cutoff, after} {
		writeGuardOp(t, db, closeOp(session, ResultExpired, closedAt))
	}
	writeGuardOp(t, db, upsertOp(session))

	sweep := deleteExpiredHistory(cutoff)
	for _, batch := range []struct {
		limit, deleted int
		remaining      []time.Time
	}{
		{0, 0, []time.Time{before, before, cutoff, after}},
		{1, 1, []time.Time{before, cutoff, after}},
		{5, 1, []time.Time{cutoff, after}},
		{5, 0, []time.Time{cutoff, after}},
	} {
		var deleted int
		writeGuardOp(t, db, func(tx *sql.Tx) error {
			var err error
			deleted, err = sweep(tx, batch.limit)
			return err
		})
		if deleted != batch.deleted {
			t.Fatalf("with limit %d deleted %d rows, want %d", batch.limit, deleted, batch.deleted)
		}
		var remaining []time.Time
		err := readRecentHistory(t.Context(), db.Read(), before.Add(-time.Second), func(row historyRow) error {
			remaining = append(remaining, row.ClosedAt)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(remaining, batch.remaining) {
			t.Fatalf("with limit %d remaining closure times = %v, want %v", batch.limit, remaining, batch.remaining)
		}
	}
	if got := guardPrivacyKeys(t, db.Read(), privacySessionKeys); !maps.Equal(got, map[[2]int64]int{{-31, 11}: 1}) {
		t.Errorf("active sessions after retention cleanup = %v, want the existing session", got)
	}
}

func seedGuardPrivacyRows(t *testing.T, db *store.Store, sessions, history []Session, closedAt time.Time) {
	t.Helper()
	writeGuardOp(t, db, func(tx *sql.Tx) error {
		for _, row := range history {
			if err := closeOp(row, ResultExpired, closedAt)(tx); err != nil {
				return err
			}
		}
		for _, row := range sessions {
			if err := upsertOp(row)(tx); err != nil {
				return err
			}
		}
		return nil
	})
}

func guardPrivacyKeys(t *testing.T, db *sql.DB, query string) map[[2]int64]int {
	t.Helper()
	rows, err := db.QueryContext(t.Context(), query)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := rows.Close(); err != nil {
			t.Errorf("close rows for %q: %v", query, err)
		}
	}()
	keys := make(map[[2]int64]int)
	for rows.Next() {
		var key [2]int64
		if err := rows.Scan(&key[0], &key[1]); err != nil {
			t.Fatal(err)
		}
		keys[key]++
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return keys
}

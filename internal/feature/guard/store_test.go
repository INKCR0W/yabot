package guard

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/INKCR0W/yabot/internal/platform/dispatch"
	"github.com/INKCR0W/yabot/internal/platform/obs"
	"github.com/INKCR0W/yabot/internal/platform/store"
	"github.com/INKCR0W/yabot/internal/platform/store/storetest"
	"github.com/INKCR0W/yabot/internal/tenant/contract"
	"github.com/VictoriaMetrics/metrics"
)

const guardTestWait = 10 * time.Second

func newSessionWrites(db guardStore) sessionWrites {
	return prepareSessionWrites(db, time.UTC)
}

func newGuardTestStore(t *testing.T, extra ...[]store.Migration) *store.Store {
	t.Helper()
	return openGuardTestStore(t, storetest.TempDir(t), extra...)
}

func openGuardTestStore(t *testing.T, dir string, extra ...[]store.Migration) *store.Store {
	t.Helper()
	return openGuardSchema(t, dir, append([][]store.Migration{Migrations()}, extra...)...)
}

func openGuardSchema(t *testing.T, dir string, sets ...[]store.Migration) *store.Store {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), guardTestWait)
	defer cancel()
	db, err := store.Open(ctx, store.Deps{
		Dir: dir, CacheKiB: 8000, WriteQueue: 8, CheckpointInterval: time.Hour,
		BackupKeep: 1, Metrics: metrics.NewSet(), Health: obs.NewHealth(),
		Fatal: func(component string, err error) { t.Errorf("unexpected fatal error in %s: %v", component, err) },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), guardTestWait)
		defer cancel()
		if err := db.Stop(ctx); err != nil {
			t.Error(err)
		}
	})
	if err := db.Migrate(ctx, sets...); err != nil {
		t.Fatal(err)
	}
	if err := db.Start(ctx); err != nil {
		t.Fatal(err)
	}
	return db
}

func writeGuardOp(t *testing.T, db *store.Store, op store.Op) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), guardTestWait)
	defer cancel()
	if err := db.WriteWait(ctx, op); err != nil {
		t.Fatal(err)
	}
}

func execGuardSQL(t *testing.T, db *store.Store, query string, args ...any) {
	t.Helper()
	writeGuardOp(t, db, func(tx *sql.Tx) error {
		_, err := tx.Exec(query, args...)
		return err
	})
}

func readGuardSessions(t *testing.T, db *store.Store) []Session {
	t.Helper()
	var sessions []Session
	if err := readSessions(t.Context(), db.Read(), func(s Session) error {
		sessions = append(sessions, s)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return sessions
}

func readGuardRecentHistory(t *testing.T, db *store.Store, since time.Time) []historyRow {
	t.Helper()
	var history []historyRow
	if err := readRecentHistory(t.Context(), db.Read(), since, func(row historyRow) error {
		history = append(history, row)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return history
}

func TestSessionsRoundTripAndUpsert(t *testing.T) {
	db := newGuardTestStore(t)
	at := time.UnixMilli(1712345678123).UTC()
	for _, s := range []Session{
		{Chat: -10020, User: 17, Name: "Dana Reyes", Username: "invented_one", QueryID: "presenting", State: StatePresenting, ReqDate: 1712345678,
			UpdateID: 1, RecvAt: time.UnixMilli(0).UTC(), PresentBy: at, P0Ambiguous: true, Seq: 1},
		{Chat: -10020, User: 17, Name: "Renamed", Username: "invented_two", QueryID: "presented", State: StatePresented, Opened: true, ReqDate: 1712345679,
			UpdateID: 2, RecvAt: at, PresentBy: at.Add(time.Second), Deadline: at.Add(time.Minute), Seq: 2},
		{Chat: -10020, User: 17, QueryID: "verifying", State: StateVerifying, Attempts: 2, Inflight: true, Opened: true,
			ReqDate: 1712345680, UpdateID: 3, RecvAt: at, PresentBy: at, Deadline: at.Add(time.Minute), Seq: math.MaxUint32},
		{Chat: -10020, User: 17, QueryID: "deciding", State: StateDeciding, Attempts: 1, ReqDate: 1712345681,
			UpdateID: 4, RecvAt: at, PresentBy: at, Deadline: at.Add(time.Minute), Decision: DecisionDecline,
			Reason: ReasonClientFailed, ClientError: "600010", DecidingSince: at.Add(2 * time.Second), P0Ambiguous: true, Seq: 4},
		{Chat: -10020, User: 17, QueryID: "pre-decision", State: StateDeciding, ReqDate: 1712345682, UpdateID: 5,
			RecvAt: at, PresentBy: at, Decision: DecisionQueue, Reason: ReasonDisabled, DecidingSince: at, Seq: 5},
	} {
		t.Run(s.QueryID, func(t *testing.T) {
			writeGuardOp(t, db, newSessionWrites(db).upsertOp(s))
			s.Inflight = false
			if got := readGuardSessions(t, db); !slices.Equal(got, []Session{s}) {
				t.Fatalf("sessions = %+v, want %+v", got, s)
			}
		})
	}
}

func TestPrivateModeMigrationKeepsExistingRowsAsQuery(t *testing.T) {
	dir := storetest.TempDir(t)
	at := time.UnixMilli(1712345678123).UTC()
	s := Session{Chat: -10020, User: 17, QueryID: "before upgrade", State: StatePresented, Opened: true, ReqDate: 1712345678,
		UpdateID: 3, RecvAt: at, PresentBy: at, Deadline: at.Add(time.Minute), Seq: 2}

	ctx, cancel := context.WithTimeout(t.Context(), guardTestWait)
	defer cancel()
	old, err := store.Open(ctx, store.Deps{
		Dir: dir, CacheKiB: 8000, WriteQueue: 8, CheckpointInterval: time.Hour,
		BackupKeep: 1, Metrics: metrics.NewSet(), Health: obs.NewHealth(),
		Fatal: func(component string, err error) { t.Errorf("unexpected fatal error in %s: %v", component, err) },
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := old.Migrate(ctx, Migrations()[:2]); err != nil {
		t.Fatal(err)
	}
	if err := old.Start(ctx); err != nil {
		t.Fatal(err)
	}
	execGuardSQL(t, old, `INSERT INTO guard_sessions (chat_id, user_id, query_id, state, attempts, opened, req_date, update_id,
recv_at, present_by, deadline, decision, reason, deciding_since, p0_ambiguous, seq)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, s.Chat, s.User, s.QueryID, s.State, s.Attempts, s.Opened, s.ReqDate,
		s.UpdateID, storedTime(s.RecvAt), storedTime(s.PresentBy), storedTime(s.Deadline), s.Decision, s.Reason,
		storedTime(s.DecidingSince), s.P0Ambiguous, s.Seq)
	execGuardSQL(t, old, `INSERT INTO guard_history (chat_id, user_id, query_hash, req_date, update_id, result, reason,
recv_at, closed_at) VALUES (?, ?, X'00', ?, ?, ?, ?, ?, ?)`, s.Chat, 18, s.ReqDate, s.UpdateID, ResultDeclined,
		ReasonBlacklisted, at.UnixMilli(), at.UnixMilli())
	if err := old.Stop(ctx); err != nil {
		t.Fatal(err)
	}

	db := openGuardTestStore(t, dir)
	if got := readGuardSessions(t, db); !slices.Equal(got, []Session{s}) || got[0].Mode != ModeQuery || got[0].UserChatID != 0 {
		t.Fatalf("sessions after upgrade = %+v, want %+v", got, s)
	}
	var mode string
	if err := db.Read().QueryRowContext(t.Context(), `SELECT mode FROM guard_history`).Scan(&mode); err != nil || mode != "query" {
		t.Fatalf("history mode after upgrade = %q, %v", mode, err)
	}
	for name, query := range map[string]string{
		"session": `UPDATE guard_sessions SET mode = 'group'`,
		"history": `UPDATE guard_history SET mode = 'group'`,
	} {
		err := db.WriteWait(ctx, func(tx *sql.Tx) error {
			_, err := tx.Exec(query)
			return err
		})
		if err == nil || !strings.Contains(err.Error(), "CHECK") {
			t.Fatalf("%s with an unknown mode: %v, want a CHECK failure", name, err)
		}
	}
}

func TestMigrationsLeaveNewHistoryFieldsEmpty(t *testing.T) {
	dir := storetest.TempDir(t)
	at := time.UnixMilli(1712345678123).UTC()
	s := Session{Chat: apiChat, User: 17, QueryID: "before upgrade", State: StateDeciding, ReqDate: 1712345678, UpdateID: 3,
		RecvAt: at, PresentBy: at, Deadline: at.Add(time.Minute), Decision: DecisionDecline, Reason: ReasonClientFailed, DecidingSince: at, Seq: 2}
	old := openGuardSchema(t, dir, Migrations()[:4])
	execGuardSQL(t, old, `INSERT INTO guard_sessions (chat_id, user_id, query_id, state, attempts, opened, req_date, update_id,
recv_at, present_by, deadline, decision, reason, deciding_since, p0_ambiguous, seq, mode, user_chat_id)
VALUES (?, ?, ?, ?, 0, 0, ?, ?, ?, ?, ?, ?, ?, ?, 0, ?, 'query', 0)`, s.Chat, s.User, s.QueryID, s.State, s.ReqDate, s.UpdateID,
		storedTime(s.RecvAt), storedTime(s.PresentBy), storedTime(s.Deadline), s.Decision, s.Reason, storedTime(s.DecidingSince), s.Seq)
	execGuardSQL(t, old, `INSERT INTO guard_history (chat_id, user_id, query_hash, req_date, update_id, result, reason,
recv_at, closed_at, mode) VALUES (?, 18, X'00', ?, ?, ?, ?, ?, ?, 'query'), (?, 19, X'00', ?, ?, ?, ?, ?, ?, 'query')`,
		s.Chat, s.ReqDate, s.UpdateID, ResultDeclined, ReasonClientFailed, at.UnixMilli(), at.UnixMilli(),
		s.Chat, s.ReqDate, s.UpdateID, ResultDeclined, ReasonTimeout, at.UnixMilli()-1, at.UnixMilli())
	if err := old.Stop(t.Context()); err != nil {
		t.Fatal(err)
	}

	db := openGuardTestStore(t, dir)
	if got := readGuardSessions(t, db); !slices.Equal(got, []Session{s}) {
		t.Fatalf("sessions after upgrade = %+v, want %+v", got, s)
	}
	r := newRuntime(t, func(d *Deps, _ *dispatch.Deps) { d.Store = db })
	entries, _, err := r.g.Applications(t.Context(), apiChat, contract.ApplicationQuery{Limit: 50})
	if err != nil || len(entries) != 3 || entries[1].Reason != string(ReasonClientFailed) || entries[1].ClientError != "" ||
		entries[2].Reason != string(ReasonTimeout) {
		t.Fatalf("applications after upgrade = %+v, %v, want the old rows without a client error or whether the page was opened", entries, err)
	}
}

func TestCloseOpDeletesActiveRowAndRecordsHistory(t *testing.T) {
	db := newGuardTestStore(t)
	at := time.UnixMilli(1712345678123).UTC()
	closedAt := at.Add(2 * time.Minute)
	neighbours := []Session{
		{Chat: -10, User: 5, QueryID: "other chat", State: StatePresenting, RecvAt: at, PresentBy: at},
		{Chat: -9, User: 7, QueryID: "other user", State: StatePresenting, RecvAt: at, PresentBy: at},
	}
	for _, s := range neighbours {
		writeGuardOp(t, db, newSessionWrites(db).upsertOp(s))
	}
	for _, tc := range []struct {
		name   string
		user   int64
		active bool
	}{
		{"existing session", 5, true},
		{"missing session", 6, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := Session{Chat: -9, User: tc.user, QueryID: tc.name, State: StateDeciding,
				ReqDate: 1712345678, UpdateID: 17, RecvAt: at, PresentBy: at, Deadline: at.Add(time.Minute),
				Decision: DecisionDecline, Reason: ReasonAttemptsExhausted, DecidingSince: at.Add(time.Second)}
			if tc.active {
				writeGuardOp(t, db, newSessionWrites(db).upsertOp(s))
			}
			s.State = StateClosed
			writeGuardOp(t, db, newSessionWrites(db).closeOp(s, ResultDeclined, closedAt))
			if got := readGuardSessions(t, db); !slices.Equal(got, neighbours) {
				t.Fatalf("sessions after closing = %+v, want %+v", got, neighbours)
			}
			var row struct {
				id, chat, user, reqDate, updateID, recvAt, deadline, decidingSince, closedAt int64
				result                                                                       Result
				reason                                                                       Reason
				hash                                                                         []byte
			}
			err := db.Read().QueryRowContext(t.Context(), `SELECT id, chat_id, user_id, query_hash, req_date, update_id,
result, reason, recv_at, deadline, deciding_since, closed_at FROM guard_history WHERE user_id = ?`, s.User).Scan(
				&row.id, &row.chat, &row.user, &row.hash, &row.reqDate, &row.updateID, &row.result, &row.reason,
				&row.recvAt, &row.deadline, &row.decidingSince, &row.closedAt)
			if err != nil {
				t.Fatal(err)
			}
			hash := hashQuery(s.QueryID)
			if row.id <= 0 || row.chat != s.Chat || row.user != s.User || !slices.Equal(row.hash, hash[:]) ||
				row.reqDate != s.ReqDate || row.updateID != s.UpdateID || row.result != ResultDeclined || row.reason != s.Reason ||
				row.recvAt != s.RecvAt.UnixMilli() || row.deadline != s.Deadline.UnixMilli() ||
				row.decidingSince != s.DecidingSince.UnixMilli() || row.closedAt != closedAt.UnixMilli() {
				t.Fatalf("incorrect history row: %+v", row)
			}
		})
	}
}

func TestSupersedeOpReplacesActiveRowAndRecordsPreviousRequest(t *testing.T) {
	db := newGuardTestStore(t)
	at := time.UnixMilli(1712345678123).UTC()
	old := Session{Chat: -15, User: 12, QueryID: "old", State: StatePresented, ReqDate: 1712345678, UpdateID: 1, RecvAt: at, PresentBy: at}
	next := Session{Chat: old.Chat, User: old.User, QueryID: "new", State: StatePresenting,
		ReqDate: old.ReqDate + 1, UpdateID: 2, RecvAt: at.Add(time.Second), PresentBy: at.Add(time.Second)}
	writeGuardOp(t, db, newSessionWrites(db).upsertOp(old))
	writeGuardOp(t, db, newSessionWrites(db).supersedeOp(old, next, next.RecvAt))
	checkDaily(t, db)
	if got := readGuardSessions(t, db); !slices.Equal(got, []Session{next}) {
		t.Fatalf("sessions = %+v, want %+v", got, next)
	}
	want := historyRow{Chat: old.Chat, User: old.User, Order: old.Order(), RecvAt: old.RecvAt,
		QueryHash: hashQuery(old.QueryID), Result: ResultSuperseded, ClosedAt: next.RecvAt}
	if got := readGuardRecentHistory(t, db, at); !slices.Equal(got, []historyRow{want}) {
		t.Fatalf("history = %+v, want %+v", got, want)
	}
}

func TestSessionOpsRollBackOnSecondStatementFailure(t *testing.T) {
	for _, name := range []string{"close", "supersede"} {
		t.Run(name, func(t *testing.T) {
			db := newGuardTestStore(t)
			at := time.UnixMilli(1712345678123).UTC()
			old := Session{Chat: -15, User: 12, QueryID: "kept", State: StatePresented, RecvAt: at, PresentBy: at, Deadline: at.Add(time.Minute)}
			writeGuardOp(t, db, newSessionWrites(db).upsertOp(old))
			var op store.Op
			if name == "close" {
				execGuardSQL(t, db, `CREATE TRIGGER reject_history BEFORE INSERT ON guard_history
BEGIN SELECT RAISE(FAIL, 'cannot record history'); END`)
				op = newSessionWrites(db).closeOp(old, ResultApproved, at)
			} else {
				next := Session{Chat: old.Chat, User: old.User, QueryID: "invalid replacement", State: StateClosed,
					RecvAt: at, PresentBy: at}
				op = newSessionWrites(db).supersedeOp(old, next, at)
			}
			ctx, cancel := context.WithTimeout(t.Context(), guardTestWait)
			defer cancel()
			var opErr *store.OpError
			if err := db.WriteWait(ctx, op); !errors.As(err, &opErr) {
				t.Fatalf("write = %v, want OpError", err)
			}
			if got := readGuardSessions(t, db); !slices.Equal(got, []Session{old}) {
				t.Errorf("sessions after rollback = %+v, want %+v", got, old)
			}
			if got := readGuardRecentHistory(t, db, time.Time{}); len(got) != 0 {
				t.Errorf("history after rollback = %+v, want empty", got)
			}
		})
	}
}

func TestReadSessionsStopsWhenVisitorFails(t *testing.T) {
	db := newGuardTestStore(t)
	at := time.UnixMilli(1712345678123).UTC()
	for user := int64(1); user <= 2; user++ {
		writeGuardOp(t, db, newSessionWrites(db).upsertOp(Session{Chat: -10, User: user, State: StatePresenting, RecvAt: at, PresentBy: at}))
	}
	stop := errors.New("stop session callback")
	visited := 0
	err := readSessions(t.Context(), db.Read(), func(Session) error {
		visited++
		return stop
	})
	if !errors.Is(err, stop) || visited != 1 {
		t.Fatalf("read sessions: visited %d, error %v, want one visit and %v", visited, err, stop)
	}
}

func TestReadSessionsRejectsInvalidStoredValues(t *testing.T) {
	db := newGuardTestStore(t)
	at := time.UnixMilli(1712345678123).UTC()
	s := Session{Chat: -10, User: 11, QueryID: "private-query-id", State: StatePresenting, RecvAt: at, PresentBy: at}
	for _, tc := range []struct{ name, update, want string }{
		{"state", `UPDATE guard_sessions SET state = 'closed'`, "state"},
		{"decision", `UPDATE guard_sessions SET decision = query_id`, "decision"},
		{"scan", `UPDATE guard_sessions SET seq = query_id`, "decode"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writeGuardOp(t, db, newSessionWrites(db).upsertOp(s))
			writeGuardOp(t, db, func(tx *sql.Tx) (err error) {
				if _, err := tx.Exec(`PRAGMA ignore_check_constraints = ON`); err != nil {
					return err
				}
				defer func() {
					_, resetErr := tx.Exec(`PRAGMA ignore_check_constraints = OFF`)
					err = errors.Join(err, resetErr)
				}()
				_, err = tx.Exec(tc.update)
				return err
			})
			err := readSessions(t.Context(), db.Read(), func(Session) error {
				t.Error("invalid session reached visitor")
				return nil
			})
			if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "chat -10 user 11") ||
				strings.Contains(err.Error(), s.QueryID) {
				t.Fatalf("expected a located, redacted %s error, got %v", tc.name, err)
			}
		})
	}
}

func TestReadRecentHistoryVisitsOnlyRowsAfterCutoff(t *testing.T) {
	db := newGuardTestStore(t)
	cutoff := time.UnixMilli(1712345678123).UTC()
	for _, offset := range []time.Duration{-time.Millisecond, 0, time.Millisecond, 2 * time.Millisecond} {
		id := int64(offset/time.Millisecond) + 2
		s := Session{Chat: -12, User: 22, QueryID: offset.String(), ReqDate: 1712345670, UpdateID: id, RecvAt: cutoff.Add(-time.Second)}
		writeGuardOp(t, db, newSessionWrites(db).closeOp(s, ResultQueued, cutoff.Add(offset)))
	}
	want := []historyRow{
		{Chat: -12, User: 22, Order: dispatch.Order{Date: 1712345670, ID: 3}, RecvAt: cutoff.Add(-time.Second),
			QueryHash: hashQuery("1ms"), Result: ResultQueued, ClosedAt: cutoff.Add(time.Millisecond)},
		{Chat: -12, User: 22, Order: dispatch.Order{Date: 1712345670, ID: 4}, RecvAt: cutoff.Add(-time.Second),
			QueryHash: hashQuery("2ms"), Result: ResultQueued, ClosedAt: cutoff.Add(2 * time.Millisecond)},
	}
	if got := readGuardRecentHistory(t, db, cutoff); !slices.Equal(got, want) {
		t.Fatalf("recent history = %+v, want %+v", got, want)
	}
}

func TestReadRecentHistoryPreservesReasons(t *testing.T) {
	db := newGuardTestStore(t)
	at := time.UnixMilli(1712345678123).UTC()
	want := []Reason{ReasonTimeout, "unknown_reason", ""}
	for i, reason := range want {
		s := Session{Chat: -8, User: int64(i) + 1, RecvAt: at, Reason: reason}
		writeGuardOp(t, db, newSessionWrites(db).closeOp(s, ResultDeclined, at.Add(time.Duration(i)*time.Millisecond)))
	}
	var got []Reason
	for _, row := range readGuardRecentHistory(t, db, at.Add(-time.Millisecond)) {
		got = append(got, row.Reason)
	}
	if !slices.Equal(got, want) {
		t.Fatalf("reasons = %q, want %q", got, want)
	}
}

func TestReadRecentHistoryAcceptsEveryResult(t *testing.T) {
	db := newGuardTestStore(t)
	at := time.UnixMilli(1712345678123).UTC()
	want := []Result{ResultApproved, ResultDeclined, ResultQueued, ResultExpired, ResultMissed, ResultWithdrawn,
		ResultSuperseded, ResultChatClosed, ResultBotLostRights, ResultError}
	for i, result := range want {
		writeGuardOp(t, db, newSessionWrites(db).closeOp(Session{Chat: -8, User: int64(i) + 1, RecvAt: at}, result, at.Add(time.Duration(i)*time.Millisecond)))
	}
	var got []Result
	for _, row := range readGuardRecentHistory(t, db, at.Add(-time.Millisecond)) {
		got = append(got, row.Result)
	}
	if !slices.Equal(got, want) {
		t.Fatalf("results = %v, want %v", got, want)
	}
}

func TestReadRecentHistoryDeliversRowsBeforeCorruption(t *testing.T) {
	db := newGuardTestStore(t)
	at := time.UnixMilli(1712345678123).UTC()
	first := Session{Chat: -8, User: 4, UpdateID: 2, QueryID: "first", RecvAt: at}
	second := Session{Chat: -8, User: 9, UpdateID: 3, QueryID: "private-query-id", RecvAt: at}
	writeGuardOp(t, db, newSessionWrites(db).closeOp(first, ResultApproved, at))
	writeGuardOp(t, db, newSessionWrites(db).closeOp(second, ResultQueued, at.Add(time.Millisecond)))
	execGuardSQL(t, db, `UPDATE guard_history SET result = ? WHERE update_id = 3`, second.QueryID)
	var visited []int64
	err := readRecentHistory(t.Context(), db.Read(), at.Add(-time.Millisecond), func(row historyRow) error {
		visited = append(visited, row.Order.ID)
		return nil
	})
	if !slices.Equal(visited, []int64{2}) {
		t.Errorf("visited updates = %v, want [2]", visited)
	}
	if err == nil || !strings.Contains(err.Error(), "result") || !strings.Contains(err.Error(), "chat -8 user 9 update 3") ||
		strings.Contains(err.Error(), second.QueryID) {
		t.Fatalf("expected a located, redacted result error, got %v", err)
	}
}

func TestGuardWritesWithPreparedStatementsOfItsStore(t *testing.T) {
	db := newGuardTestStore(t)
	r := newRuntime(t, func(d *Deps, _ *dispatch.Deps) { d.Store = db })
	if r.g.writes.upsert != db.Statement(upsertSession) || r.g.writes.delete != db.Statement(deleteSessionSQL) ||
		r.g.writes.history != db.Statement(insertHistorySQL) {
		t.Error("guard did not use its store's session and history statements")
	}
}

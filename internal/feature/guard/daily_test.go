package guard

import (
	"database/sql"
	"slices"
	"testing"
	"time"

	"github.com/INKCR0W/yabot/internal/platform/dispatch"
	"github.com/INKCR0W/yabot/internal/platform/store"
	"github.com/INKCR0W/yabot/internal/platform/store/storetest"
)

type dailyRow struct {
	chat, day, approved, declined, queued int64
}

func checkDaily(t *testing.T, db *store.Store, want ...dailyRow) {
	t.Helper()
	var got []dailyRow
	err := readRows(t.Context(), db.Read(), "daily counts",
		"SELECT chat_id, day, approved, declined, queued FROM guard_daily ORDER BY chat_id, day",
		func(rows *sql.Rows) (dailyRow, error) {
			var r dailyRow
			err := rows.Scan(&r.chat, &r.day, &r.approved, &r.declined, &r.queued)
			return r, err
		}, func(r dailyRow) error {
			got = append(got, r)
			return nil
		})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got, want) {
		t.Fatalf("daily counts = %v, want %v", got, want)
	}
}

func TestDailyResults(t *testing.T) {
	for _, tc := range []struct {
		result                     Result
		approved, declined, queued int64
	}{
		{ResultApproved, 1, 0, 0},
		{ResultDeclined, 0, 1, 0},
		{ResultQueued, 0, 0, 1},
		{ResultMissed, 0, 0, 1},
		{ResultExpired, 0, 0, 0},
		{ResultWithdrawn, 0, 0, 0},
		{ResultSuperseded, 0, 0, 0},
		{ResultChatClosed, 0, 0, 0},
		{ResultBotLostRights, 0, 0, 0},
		{ResultError, 0, 0, 0},
	} {
		t.Run(string(tc.result), func(t *testing.T) {
			db := newGuardTestStore(t)
			at := time.Unix(0, 0)
			seedHistory(t, db, -7, 1, tc.result, "", at, at)
			if tc.approved+tc.declined+tc.queued == 0 {
				checkDaily(t, db)
			} else {
				checkDaily(t, db, dailyRow{-7, 0, tc.approved, tc.declined, tc.queued}, dailyRow{0, 0, tc.approved, tc.declined, tc.queued})
			}
		})
	}
}

func TestDailyUsesLocalClosingDate(t *testing.T) {
	closed := time.Date(1970, 1, 1, 16, 0, 0, 0, time.UTC)
	s := historySession(-1, 1, closed.Add(-time.Millisecond), ReasonBlacklisted)
	for _, tc := range []struct {
		zone *time.Location
		want int64
	}{{time.UTC, 0}, {time.FixedZone("UTC+8", 8*3600), 1}} {
		t.Run(tc.zone.String(), func(t *testing.T) {
			r, db := newPrivacyRuntime(t, func(d *Deps, _ *dispatch.Deps) { d.StatsLocation = tc.zone })
			writeGuardOp(t, db.Store, r.g.writes.closeOp(s, ResultDeclined, closed))
			checkDaily(t, db.Store, dailyRow{-1, tc.want, 0, 1, 0}, dailyRow{0, tc.want, 0, 1, 0})
		})
	}
}

func TestDailyFailureRollsBackHistoryAndAllowsRetry(t *testing.T) {
	db := newGuardTestStore(t)
	at := time.Unix(0, 0)
	s := historySession(-1, 1, at, ReasonVerified)
	w := newSessionWrites(db)
	writeGuardOp(t, db, w.upsertOp(s))
	execGuardSQL(t, db, `CREATE TRIGGER reject_total BEFORE INSERT ON guard_daily WHEN NEW.chat_id = 0
BEGIN SELECT RAISE(ABORT, 'reject total'); END`)
	closeOp := w.closeOp(s, ResultApproved, at)
	if err := db.WriteWait(t.Context(), closeOp); err == nil {
		t.Fatal("close succeeded despite failed total")
	}
	if len(historyUsers(t, db, s.Chat)) != 0 || len(readGuardSessions(t, db)) != 1 {
		t.Fatal("failed close changed application records")
	}
	checkDaily(t, db)
	execGuardSQL(t, db, "DROP TRIGGER reject_total")
	writeGuardOp(t, db, closeOp)
	checkDaily(t, db, dailyRow{-1, 0, 1, 0, 0}, dailyRow{0, 0, 1, 0, 0})
	if len(historyUsers(t, db, s.Chat)) != 1 || len(readGuardSessions(t, db)) != 0 {
		t.Fatal("retry did not close exactly one application")
	}
}

func TestDailyMigrationCountsExistingHistoryOnce(t *testing.T) {
	dir := storetest.TempDir(t)
	if !t.Run("existing history", func(t *testing.T) {
		db := openGuardSchema(t, dir, Migrations()[:3])
		execGuardSQL(t, db, `INSERT INTO guard_history(chat_id,user_id,query_hash,req_date,update_id,result,reason,recv_at,closed_at) VALUES
(-2,1,X'00',1,1,'approved','',0,86399999),
(-2,2,X'00',1,2,'declined','',0,86400000),
(-1,3,X'00',1,3,'missed','',0,86400000),
(-1,4,X'00',1,4,'queued','',0,86400001),
(-3,5,X'00',1,5,'expired','',0,86400001)`)
	}) {
		return
	}
	for _, name := range []string{"upgrade", "restart"} {
		t.Run(name, func(t *testing.T) {
			db := openGuardTestStore(t, dir)
			checkDaily(t, db, dailyRow{-2, 0, 1, 0, 0}, dailyRow{-2, 1, 0, 1, 0}, dailyRow{-1, 1, 0, 0, 2},
				dailyRow{0, 0, 1, 0, 0}, dailyRow{0, 1, 0, 1, 2})
		})
	}
}

func TestDailySurvivesUserDeletionAndPurgesOnlyOneChat(t *testing.T) {
	r, db := newHistoryRuntime(t)
	at := time.Unix(0, 0)
	seedHistory(t, db, -2, 1, ResultApproved, "", at, at)
	seedHistory(t, db, -1, 1, ResultDeclined, "", at, at)
	if err := r.g.DeleteUser(t.Context(), 1); err != nil {
		t.Fatal(err)
	}
	checkDaily(t, db, dailyRow{-2, 0, 1, 0, 0}, dailyRow{-1, 0, 0, 1, 0}, dailyRow{0, 0, 1, 1, 0})
	execGuardSQL(t, db, `WITH RECURSIVE days(n) AS (VALUES(1) UNION ALL SELECT n+1 FROM days WHERE n < 501)
INSERT INTO guard_daily SELECT -2,n,1,0,0 FROM days`)
	if err := r.g.PurgeChat(t.Context(), -2, func() bool { return true }); err != nil {
		t.Fatal(err)
	}
	checkDaily(t, db, dailyRow{-1, 0, 0, 1, 0}, dailyRow{0, 0, 1, 1, 0})
}

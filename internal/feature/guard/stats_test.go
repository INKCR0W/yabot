package guard

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/INKCR0W/yabot/internal/platform/dispatch"
	"github.com/INKCR0W/yabot/internal/tenant/contract"
)

func TestStatsAcrossChatsAndDaylightSaving(t *testing.T) {
	zone, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, time.March, 9, 4, 0, 0, 0, time.UTC)
	r, db := newPrivacyRuntime(t, func(d *Deps, _ *dispatch.Deps) {
		d.StatsLocation = zone
		d.Now = func() time.Time { return now }
	})
	for i, row := range []struct {
		chat   int64
		result Result
		age    time.Duration
	}{
		{-1, ResultDeclined, 200 * day},
		{-1, ResultDeclined, 6 * day},
		{-1, ResultApproved, 6*day - time.Hour},
		{-2, ResultMissed, time.Millisecond},
		{-1, ResultDeclined, 0},
		{-2, ResultDeclined, 0},
		{-3, ResultDeclined, 0},
		{-3, ResultQueued, 0},
	} {
		at := now.Add(-row.age)
		s := historySession(row.chat, int64(i+1), at, "")
		writeGuardOp(t, db.Store, r.g.writes.closeOp(s, row.result, at))
	}
	execGuardSQL(t, db.Store, "DELETE FROM guard_history")
	ids := []int64{-1, -2}
	for id := int64(-4); id > -40000; id-- {
		ids = append(ids, id)
	}
	got, err := r.g.WeeklyStats(t.Context(), ids)
	want := [7]contract.DailyStats{
		{Date: "2026-03-03", Approved: 1},
		{Date: "2026-03-04"},
		{Date: "2026-03-05"},
		{Date: "2026-03-06"},
		{Date: "2026-03-07"},
		{Date: "2026-03-08", Queued: 1},
		{Date: "2026-03-09", Declined: 2},
	}
	if err != nil || got.Days != want {
		t.Fatalf("weekly statistics = %+v, %v, want %+v", got, err, want)
	}
	for _, tc := range []struct{ chat, total, today int64 }{{-1, 3, 1}, {-2, 1, 1}, {-4, 0, 0}} {
		total, today, err := r.g.Blocked(t.Context(), tc.chat)
		if err != nil || total != tc.total || today != tc.today {
			t.Errorf("chat %d blocked = %d, %d, %v, want %d, %d", tc.chat, total, today, err, tc.total, tc.today)
		}
	}
}

func TestStatsHonorCanceledRead(t *testing.T) {
	r, _ := newHistoryRuntime(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := r.g.WeeklyStats(ctx, []int64{-1}); !errors.Is(err, context.Canceled) {
		t.Errorf("weekly statistics error = %v", err)
	}
	if _, _, err := r.g.Blocked(ctx, -1); !errors.Is(err, context.Canceled) {
		t.Errorf("blocked error = %v", err)
	}
}

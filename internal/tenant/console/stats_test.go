package console

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"testing"

	"github.com/INKCR0W/yabot/internal/tenant/contract"
)

const weeklyJSON = `{"days":[
	{"date":"2026-12-07","approved":1,"declined":0,"queued":0},
	{"date":"2026-12-08","approved":0,"declined":0,"queued":0},
	{"date":"2026-12-09","approved":0,"declined":0,"queued":0},
	{"date":"2026-12-10","approved":0,"declined":0,"queued":0},
	{"date":"2026-12-11","approved":0,"declined":0,"queued":0},
	{"date":"2026-12-12","approved":0,"declined":0,"queued":0},
	{"date":"2026-12-13","approved":0,"declined":3,"queued":2}
]}`

type fixtureStats struct {
	week func(context.Context, []int64) (contract.Stats, error)
	err  error
}

func (s fixtureStats) WeeklyStats(ctx context.Context, ids []int64) (contract.Stats, error) {
	if s.week != nil {
		return s.week(ctx, ids)
	}
	var stats contract.Stats
	err := json.Unmarshal([]byte(weeklyJSON), &stats)
	return stats, err
}

func (fixtureStats) Verifying(id int64) int {
	if id == -1001234567890 {
		return 2
	}
	return 0
}

func (s fixtureStats) Blocked(_ context.Context, id int64) (int64, int64, error) {
	if id == -1001234567890 {
		return 15, 3, s.err
	}
	return 0, 0, s.err
}

func TestStatsReadFailureAndScope(t *testing.T) {
	var calls int
	f := newReadFixture(t, func(d *Deps) {
		d.Stats = fixtureStats{err: context.DeadlineExceeded, week: func(ctx context.Context, ids []int64) (contract.Stats, error) {
			calls++
			if _, ok := ctx.Deadline(); !ok {
				t.Error("unbounded statistics read")
			}
			if !slices.Equal(ids, []int64{-1001234567890, -8, -7}) {
				t.Errorf("statistics scope = %v", ids)
			}
			return contract.Stats{}, context.DeadlineExceeded
		}}
	})
	auth := signedAuthorization(ownerID, "en", f.now)
	assertResponse(t, f.get(t, listPath, auth, "en"), http.StatusOK, `{"chats":[
		{"id":-1001234567890,"title":"Main room","type":"supergroup","state":"active","guard_assigned":true},
		{"id":-8,"title":"News group","type":"supergroup","state":"degraded","guard_assigned":false},
		{"id":-7,"title":"A new room","type":"group","state":"onboarding","guard_assigned":false}
	],"shared":[],"maintainer":false,"language":""}`)
	f.assertBusinessLogs(t, "console request failed")
	assertResponse(t, f.get(t, listPath, signedAuthorization(otherUserID, "en", f.now), "en"), http.StatusOK, `{"chats":[],"shared":[],"maintainer":false,"language":""}`)
	if calls != 1 {
		t.Errorf("weekly reads = %d, want 1", calls)
	}
	assertResponse(t, f.get(t, detailPath, auth, "en"), http.StatusServiceUnavailable, errorJSON("busy", "The server is busy. Try again later."))
}

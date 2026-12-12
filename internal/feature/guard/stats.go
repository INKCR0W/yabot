package guard

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"

	"github.com/INKCR0W/yabot/internal/tenant/contract"
)

const weeklyStatsSQL = `SELECT day, sum(approved), sum(declined), sum(queued)
FROM guard_daily
WHERE chat_id IN (SELECT value FROM json_each(?)) AND day BETWEEN ? AND ?
GROUP BY day`

const blockedSQL = `SELECT coalesce(sum(declined), 0), coalesce(sum(declined) FILTER (WHERE day = ?), 0)
FROM guard_daily WHERE chat_id = ?`

func (g *Guard) WeeklyStats(ctx context.Context, chatIDs []int64) (contract.Stats, error) {
	var stats contract.Stats
	today := calendarDay(g.deps.Now(), g.deps.StatsLocation)
	first := today - int64(len(stats.Days)-1)
	for i := range stats.Days {
		stats.Days[i].Date = time.Unix((first+int64(i))*86400, 0).UTC().Format(time.DateOnly)
	}
	ids, err := json.Marshal(chatIDs)
	if err != nil {
		return contract.Stats{}, err
	}
	type counts struct {
		day, approved, declined, queued int64
	}
	err = readRows(ctx, g.deps.Store.Read(), "weekly statistics", weeklyStatsSQL, func(rows *sql.Rows) (counts, error) {
		var c counts
		err := rows.Scan(&c.day, &c.approved, &c.declined, &c.queued)
		return c, err
	}, func(c counts) error {
		d := &stats.Days[c.day-first]
		d.Approved, d.Declined, d.Queued = c.approved, c.declined, c.queued
		return nil
	}, string(ids), first, today)
	return stats, err
}

func (g *Guard) Blocked(ctx context.Context, chatID int64) (total, today int64, err error) {
	date := calendarDay(g.deps.Now(), g.deps.StatsLocation)
	err = g.deps.Store.Read().QueryRowContext(ctx, blockedSQL, date, chatID).Scan(&total, &today)
	return total, today, err
}

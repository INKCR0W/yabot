package guard

import (
	"database/sql"
	"time"
)

const dailySchemaSQL = `CREATE TABLE guard_daily (
    chat_id INTEGER NOT NULL,
    day INTEGER NOT NULL,
    approved INTEGER NOT NULL,
    declined INTEGER NOT NULL,
    queued INTEGER NOT NULL,
    PRIMARY KEY (chat_id, day)
) WITHOUT ROWID;

INSERT INTO guard_daily (chat_id, day, approved, declined, queued)
SELECT chat_id, closed_at / 86400000 - (closed_at % 86400000 < 0) AS day,
       sum(result = 'approved'), sum(result = 'declined'), sum(result IN ('queued', 'missed'))
FROM guard_history
WHERE result IN ('approved', 'declined', 'queued', 'missed')
GROUP BY chat_id, day;

INSERT INTO guard_daily (chat_id, day, approved, declined, queued)
SELECT 0, day, sum(approved), sum(declined), sum(queued)
FROM guard_daily GROUP BY day;`

const incrementDailySQL = `INSERT INTO guard_daily (chat_id, day, approved, declined, queued)
VALUES (?, ?, ?, ?, ?)
ON CONFLICT (chat_id, day) DO UPDATE SET
    approved = approved + excluded.approved,
    declined = declined + excluded.declined,
    queued = queued + excluded.queued`

// Use UTC midnight for the local date so a daylight saving change cannot shift the day number.
func calendarDay(at time.Time, loc *time.Location) int64 {
	y, m, d := at.In(loc).Date()
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC).Unix() / 86400
}

func (w sessionWrites) countDaily(tx *sql.Tx, chat int64, result Result, closedAt time.Time) error {
	var approved, declined, queued int
	switch result {
	case ResultApproved:
		approved = 1
	case ResultDeclined:
		declined = 1
	case ResultQueued, ResultMissed:
		queued = 1
	default:
		return nil
	}
	date := calendarDay(closedAt, w.location)
	for _, id := range [...]int64{chat, 0} {
		if _, err := w.daily.Exec(tx, id, date, approved, declined, queued); err != nil {
			return err
		}
	}
	return nil
}

package guard

import (
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"time"

	"github.com/INKCR0W/yabot/internal/platform/dispatch"
	"github.com/INKCR0W/yabot/internal/platform/store"
)

//go:embed schema.sql
var schemaSQL string

// The history index serves per-chat paging and retention; PurgeChat uses its chat_id prefix.
const historyIndexSQL = `CREATE INDEX guard_history_chat_recv ON guard_history (chat_id, recv_at, id);
DROP INDEX guard_history_chat_id;`

// The applicant's private chat is kept only while the session is active.
const privateModeSQL = `ALTER TABLE guard_sessions ADD COLUMN mode TEXT NOT NULL DEFAULT 'query' CHECK (mode IN ('query', 'private'));
ALTER TABLE guard_sessions ADD COLUMN user_chat_id INTEGER NOT NULL DEFAULT 0;
ALTER TABLE guard_history ADD COLUMN mode TEXT NOT NULL DEFAULT 'query' CHECK (mode IN ('query', 'private'));`

const clientErrorSQL = `ALTER TABLE guard_sessions ADD COLUMN client_error TEXT NOT NULL DEFAULT '';
ALTER TABLE guard_history ADD COLUMN client_error TEXT NOT NULL DEFAULT '';`

// The applicant's name and username at the time of the request, to show and search the history.
const applicantNameSQL = `ALTER TABLE guard_sessions ADD COLUMN name TEXT NOT NULL DEFAULT '';
ALTER TABLE guard_sessions ADD COLUMN username TEXT NOT NULL DEFAULT '';
ALTER TABLE guard_history ADD COLUMN name TEXT NOT NULL DEFAULT '';
ALTER TABLE guard_history ADD COLUMN username TEXT NOT NULL DEFAULT '';`

// Whether the applicant opened the verification page. Null in records from before this column.
const historyOpenedSQL = `ALTER TABLE guard_history ADD COLUMN opened INTEGER;`

func Migrations() []store.Migration {
	return []store.Migration{
		{Component: "guard", Version: 1, SQL: schemaSQL},
		{Component: "guard", Version: 2, SQL: historyIndexSQL},
		{Component: "guard", Version: 3, SQL: privateModeSQL},
		{Component: "guard", Version: 4, SQL: dailySchemaSQL},
		{Component: "guard", Version: 5, SQL: clientErrorSQL},
		{Component: "guard", Version: 6, SQL: applicantNameSQL},
		{Component: "guard", Version: 7, SQL: historyOpenedSQL},
	}
}

const sessionColumns = `chat_id, user_id, query_id, state, attempts, opened, req_date, update_id,
recv_at, present_by, deadline, decision, reason, deciding_since, p0_ambiguous, seq, mode, user_chat_id, client_error, name, username`

const upsertSession = `INSERT INTO guard_sessions (` + sessionColumns + `)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (chat_id, user_id) DO UPDATE SET
    query_id = excluded.query_id,
    state = excluded.state,
    attempts = excluded.attempts,
    opened = excluded.opened,
    req_date = excluded.req_date,
    update_id = excluded.update_id,
    recv_at = excluded.recv_at,
    present_by = excluded.present_by,
    deadline = excluded.deadline,
    decision = excluded.decision,
    reason = excluded.reason,
    deciding_since = excluded.deciding_since,
    p0_ambiguous = excluded.p0_ambiguous,
    seq = excluded.seq,
    mode = excluded.mode,
    user_chat_id = excluded.user_chat_id,
    client_error = excluded.client_error,
    name = excluded.name,
    username = excluded.username`

const deleteSessionSQL = `DELETE FROM guard_sessions WHERE chat_id = ? AND user_id = ?`

const insertHistorySQL = `INSERT INTO guard_history
    (chat_id, user_id, query_hash, req_date, update_id, result, reason, recv_at, deadline, deciding_since, closed_at, mode, client_error, name, username, opened)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`

type sessionWrites struct {
	upsert, delete, history, daily *store.Statement
	location                       *time.Location
}

func prepareSessionWrites(db guardStore, loc *time.Location) sessionWrites {
	return sessionWrites{
		upsert:   db.Statement(upsertSession),
		delete:   db.Statement(deleteSessionSQL),
		history:  db.Statement(insertHistorySQL),
		daily:    db.Statement(incrementDailySQL),
		location: loc,
	}
}

func (w sessionWrites) upsertOp(s Session) store.Op {
	return func(tx *sql.Tx) error { return w.writeSession(tx, s) }
}

func (w sessionWrites) closeOp(s Session, result Result, closedAt time.Time) store.Op {
	return func(tx *sql.Tx) error {
		if _, err := w.delete.Exec(tx, s.Chat, s.User); err != nil {
			return err
		}
		return w.insertHistory(tx, s, result, closedAt)
	}
}

// supersedeOp requires old and next to belong to the same chat and user.
func (w sessionWrites) supersedeOp(old, next Session, closedAt time.Time) store.Op {
	return func(tx *sql.Tx) error {
		if err := w.insertHistory(tx, old, ResultSuperseded, closedAt); err != nil {
			return err
		}
		return w.writeSession(tx, next)
	}
}

func (w sessionWrites) writeSession(tx *sql.Tx, s Session) error {
	_, err := w.upsert.Exec(tx, s.Chat, s.User, s.QueryID, s.State, s.Attempts, s.Opened, s.ReqDate, s.UpdateID,
		storedTime(s.RecvAt), storedTime(s.PresentBy), storedTime(s.Deadline), s.Decision, s.Reason,
		storedTime(s.DecidingSince), s.P0Ambiguous, s.Seq, s.Mode, s.UserChatID, s.ClientError, s.Name, s.Username)
	return err
}

func (w sessionWrites) insertHistory(tx *sql.Tx, s Session, result Result, closedAt time.Time) error {
	hash := hashQuery(s.QueryID)
	_, err := w.history.Exec(tx, s.Chat, s.User, hash[:], s.ReqDate, s.UpdateID, result, s.Reason,
		storedTime(s.RecvAt), storedTime(s.Deadline), storedTime(s.DecidingSince), storedTime(closedAt), s.Mode, s.ClientError,
		s.Name, s.Username, s.Opened)
	if err != nil {
		return err
	}
	return w.countDaily(tx, s.Chat, result, closedAt)
}

func storedTime(t time.Time) sql.NullInt64 {
	if t.IsZero() {
		return sql.NullInt64{}
	}
	return sql.NullInt64{Int64: t.UnixMilli(), Valid: true}
}

func loadedTime(t sql.NullInt64) time.Time {
	if !t.Valid {
		return time.Time{}
	}
	return time.UnixMilli(t.Int64).UTC()
}

// readSessions calls visit for each row and stops at the first error. Recovery owns state transitions.
func readSessions(ctx context.Context, db *sql.DB, visit func(Session) error) error {
	return readRows(ctx, db, "guard sessions", `SELECT `+sessionColumns+` FROM guard_sessions`, scanSession, visit)
}

type historyRow struct {
	Chat, User int64
	Order      dispatch.Order
	RecvAt     time.Time
	QueryHash  [16]byte
	Result     Result
	Reason     Reason
	ClosedAt   time.Time
}

// readRecentHistory visits rows closed strictly after since in closure-time order, stopping at the first error.
func readRecentHistory(ctx context.Context, db *sql.DB, since time.Time, visit func(historyRow) error) error {
	return readRows(ctx, db, "guard history", `SELECT chat_id, user_id, req_date, update_id, recv_at, query_hash, result, reason, closed_at
FROM guard_history WHERE closed_at > ? ORDER BY closed_at`, scanRecentHistory, visit, since.UnixMilli())
}

type querier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

func readRows[T any](ctx context.Context, db querier, name, query string, scan func(*sql.Rows) (T, error), visit func(T) error, args ...any) (err error) {
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("query %s: %w", name, err)
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close %s rows: %w", name, closeErr))
		}
	}()
	for rows.Next() {
		row, err := scan(rows)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			return err
		}
		if err := visit(row); err != nil {
			return err
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("read %s: %w", name, err)
	}
	return nil
}

func scanSession(rows *sql.Rows) (Session, error) {
	var s Session
	var recvAt, presentBy, deadline, decidingSince sql.NullInt64
	if err := rows.Scan(&s.Chat, &s.User, &s.QueryID, &s.State, &s.Attempts, &s.Opened, &s.ReqDate, &s.UpdateID,
		&recvAt, &presentBy, &deadline, &s.Decision, &s.Reason, &decidingSince, &s.P0Ambiguous, &s.Seq, &s.Mode, &s.UserChatID,
		&s.ClientError, &s.Name, &s.Username); err != nil {
		// Scan errors can expose stored values.
		return Session{}, fmt.Errorf("decode guard session for chat %d user %d", s.Chat, s.User)
	}
	switch {
	case !validStoredState(s.State):
		return Session{}, fmt.Errorf("invalid state for guard session for chat %d user %d", s.Chat, s.User)
	case !validDecision(s.Decision):
		return Session{}, fmt.Errorf("invalid decision for guard session for chat %d user %d", s.Chat, s.User)
	}
	s.RecvAt, s.PresentBy = loadedTime(recvAt), loadedTime(presentBy)
	s.Deadline, s.DecidingSince = loadedTime(deadline), loadedTime(decidingSince)
	return s, nil
}

func scanRecentHistory(rows *sql.Rows) (historyRow, error) {
	var row historyRow
	var recvAt, closedAt sql.NullInt64
	var hash []byte
	if err := rows.Scan(&row.Chat, &row.User, &row.Order.Date, &row.Order.ID, &recvAt, &hash,
		&row.Result, &row.Reason, &closedAt); err != nil {
		return historyRow{}, fmt.Errorf("decode guard history for chat %d user %d update %d", row.Chat, row.User, row.Order.ID)
	}
	if len(hash) != len(row.QueryHash) {
		return historyRow{}, fmt.Errorf("invalid query hash for guard history for chat %d user %d update %d", row.Chat, row.User, row.Order.ID)
	}
	if !validResult(row.Result) {
		return historyRow{}, fmt.Errorf("invalid result for guard history for chat %d user %d update %d", row.Chat, row.User, row.Order.ID)
	}
	row.QueryHash = [16]byte(hash)
	row.RecvAt, row.ClosedAt = loadedTime(recvAt), loadedTime(closedAt)
	return row, nil
}

func validStoredState(s State) bool {
	switch s {
	case StatePresenting, StatePresented, StateVerifying, StateDeciding:
		return true
	}
	return false
}

func validDecision(d Decision) bool {
	switch d {
	case "", DecisionApprove, DecisionDecline, DecisionQueue:
		return true
	}
	return false
}

func validResult(r Result) bool {
	return r == ResultBotLostRights || r == ResultError || r.APIResult() != "error"
}

const privacyBatchRows = 500

// deleteUserBatch deletes up to 500 rows across both tables. Read deleted after a successful commit.
func deleteUserBatch(userID int64, cutoff time.Time, deleted *int) store.Op {
	return func(tx *sql.Tx) error {
		var err error
		*deleted, err = deleteBatch(tx, `DELETE FROM guard_sessions WHERE rowid IN (
    SELECT rowid FROM guard_sessions WHERE user_id = ? AND recv_at <= ? LIMIT ?
)`, `DELETE FROM guard_history WHERE id IN (
    SELECT id FROM guard_history WHERE user_id = ? AND recv_at <= ? LIMIT ?
)`, userID, cutoff.UnixMilli())
		return err
	}
}

const purgeChatHistorySQL = `DELETE FROM guard_history WHERE id IN (
    SELECT id FROM guard_history WHERE chat_id = ? LIMIT ?
)`

// Read deleted after a successful commit.
func deleteChatBatch(chatID int64, deleted *int) store.Op {
	return func(tx *sql.Tx) error {
		var err error
		*deleted, err = deleteBatch(tx, `DELETE FROM guard_sessions WHERE rowid IN (
    SELECT rowid FROM guard_sessions WHERE chat_id = ? LIMIT ?
)`, purgeChatHistorySQL, chatID)
		if err != nil || *deleted == privacyBatchRows {
			return err
		}
		daily, err := affectedRows(tx.Exec(`DELETE FROM guard_daily WHERE (chat_id, day) IN (
    SELECT chat_id, day FROM guard_daily WHERE chat_id = ? LIMIT ?
)`, chatID, privacyBatchRows-*deleted))
		*deleted += daily
		return err
	}
}

func deleteBatch(tx *sql.Tx, sessionsSQL, historySQL string, args ...any) (int, error) {
	sessions, err := affectedRows(tx.Exec(sessionsSQL, append(args, privacyBatchRows)...))
	if err != nil {
		return 0, err
	}
	history, err := affectedRows(tx.Exec(historySQL, append(args, privacyBatchRows-sessions)...))
	return sessions + history, err
}

func affectedRows(result sql.Result, err error) (int, error) {
	if err != nil {
		return 0, err
	}
	rows, err := result.RowsAffected()
	return int(rows), err
}

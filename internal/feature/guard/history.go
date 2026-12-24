package guard

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/INKCR0W/yabot/internal/platform/janitor"
	"github.com/INKCR0W/yabot/internal/tenant/contract"
)

const statusVerifying = "verifying"

const (
	nextHistoryChatSQL = `SELECT chat_id, recv_at FROM guard_history
WHERE chat_id > ? ORDER BY chat_id, recv_at LIMIT 1`
	expireHistorySQL = `DELETE FROM guard_history WHERE id IN (
    SELECT id FROM guard_history WHERE chat_id = ? AND recv_at < ? AND closed_at < ? LIMIT ?
)`
)

func activeApplicationsSQL(search string) string {
	return `SELECT user_id, recv_at, mode, name, username FROM guard_sessions
WHERE chat_id = ?` + search + ` ORDER BY recv_at DESC, user_id DESC`
}

// applicantSearch returns the condition for contract.ApplicationQuery.Search and its arguments.
func applicantSearch(search string) (condition string, args []any) {
	text := strings.TrimSpace(search)
	if text == "" {
		return "", nil
	}
	username := strings.TrimPrefix(text, "@")
	if username == "" {
		username = text // An empty string is part of every username.
	}
	condition, args = `instr(lower(name), lower(?)) OR instr(lower(username), lower(?))`, []any{text, username}
	if id, err := strconv.ParseUint(text, 10, 63); err == nil {
		condition, args = condition+` OR user_id = ?`, append(args, int64(id))
	}
	return ` AND (` + condition + `)`, args
}

func closedApplicationsSQL(filter contract.ApplicationFilter, search string) string {
	var condition string
	switch filter {
	case contract.ApprovedApplications:
		condition = ` AND result = 'approved'`
	case contract.DeclinedApplications:
		condition = ` AND result = 'declined'`
	case contract.MissedApplications:
		condition = ` AND result = 'missed'`
	case contract.OtherApplications:
		condition = ` AND result NOT IN ('approved', 'declined', 'missed')`
	}
	return `SELECT id, user_id, result, reason, recv_at, mode, client_error, name, username, opened FROM guard_history
WHERE chat_id = ? AND (recv_at, id) < (?, ?)` + condition + search + ` ORDER BY recv_at DESC, id DESC LIMIT ?`
}

// Applications reads committed rows only.
func (g *Guard) Applications(ctx context.Context, chatID int64, query contract.ApplicationQuery) ([]contract.Application, string, error) {
	at, id := int64(math.MaxInt64), int64(math.MaxInt64)
	if query.Before != "" {
		var ok bool
		if at, id, ok = parseHistoryCursor(query.Before); !ok {
			return nil, "", contract.ErrInvalidCursor
		}
	}
	// One transaction keeps an application that closes mid-read from appearing both active and closed.
	tx, err := g.deps.Store.Read().BeginTx(ctx, nil)
	if err != nil {
		return nil, "", fmt.Errorf("begin guard application read: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	search, searchArgs := applicantSearch(query.Search)
	var entries []contract.Application
	if query.Before == "" && (query.Filter == "" || query.Filter == contract.OtherApplications) {
		err := readRows(ctx, tx, "guard applications", activeApplicationsSQL(search), scanActiveApplication, func(a contract.Application) error {
			entries = append(entries, a)
			return nil
		}, append([]any{chatID}, searchArgs...)...)
		if err != nil {
			return nil, "", err
		}
	}

	var last historyCursor
	closed := 0
	args := append([]any{chatID, at, id}, searchArgs...)
	err = readRows(ctx, tx, "guard history", closedApplicationsSQL(query.Filter, search), scanClosedApplication, func(row closedApplication) error {
		if closed++; closed > query.Limit {
			return nil
		}
		entries = append(entries, row.Application)
		last = row.cursor
		return nil
	}, append(args, query.Limit+1)...)
	if err != nil {
		return nil, "", err
	}
	if closed <= query.Limit {
		return entries, "", nil
	}
	return entries, last.String(), nil
}

// applicantsSQL matches n user IDs. Sessions use their primary key. History is pinned to the user index: one user
// has few records while a busy chat can hold many, and without statistics the planner prefers the chat index.
func applicantsSQL(n int) string {
	marks := strings.Repeat(",?", n)[1:]
	return `SELECT user_id FROM guard_sessions WHERE chat_id = ? AND user_id IN (` + marks + `)
UNION SELECT user_id FROM guard_history INDEXED BY guard_history_user_id WHERE user_id IN (` + marks + `) AND chat_id = ?`
}

// Applicants reads committed rows only.
func (g *Guard) Applicants(ctx context.Context, chatID int64, userIDs []int64) ([]int64, error) {
	if len(userIDs) == 0 {
		return nil, nil
	}
	ids := make([]any, len(userIDs))
	for i, id := range userIDs {
		ids[i] = id
	}
	args := append(append(append([]any{chatID}, ids...), ids...), chatID)
	var found []int64
	err := readRows(ctx, g.deps.Store.Read(), "guard applicants", applicantsSQL(len(userIDs)), func(rows *sql.Rows) (int64, error) {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return 0, errors.New("decode guard applicant")
		}
		return id, nil
	}, func(id int64) error {
		found = append(found, id)
		return nil
	}, args...)
	return found, err
}

// applicantHistoryLimit bounds one applicant's records; a user rarely applies to one chat this often within retention.
const applicantHistoryLimit = 100

const (
	applicantSessionSQL = `SELECT user_id, recv_at, mode, name, username FROM guard_sessions WHERE chat_id = ? AND user_id = ?`
	applicantHistorySQL = `SELECT id, user_id, result, reason, recv_at, mode, client_error, name, username, opened
FROM guard_history INDEXED BY guard_history_user_id
WHERE user_id = ? AND chat_id = ? ORDER BY recv_at DESC, id DESC LIMIT ?`
)

// ApplicantHistory reads committed rows only.
func (g *Guard) ApplicantHistory(ctx context.Context, chatID, userID int64) ([]contract.Application, error) {
	// One transaction keeps an application that closes mid-read from appearing both active and closed.
	tx, err := g.deps.Store.Read().BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin guard applicant read: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var entries []contract.Application
	err = readRows(ctx, tx, "guard applicant session", applicantSessionSQL, scanActiveApplication, func(a contract.Application) error {
		entries = append(entries, a)
		return nil
	}, chatID, userID)
	if err != nil {
		return nil, err
	}
	err = readRows(ctx, tx, "guard applicant history", applicantHistorySQL, scanClosedApplication, func(row closedApplication) error {
		entries = append(entries, row.Application)
		return nil
	}, userID, chatID, applicantHistoryLimit-len(entries))
	if err != nil {
		return nil, err
	}
	return entries, nil
}

// RetentionDays is the chat's history setting.
func (g *Guard) RetentionDays(chatID int64) int {
	days, _ := strconv.Atoi(g.settings.Get(chatID).HistoryDays)
	return days
}

type historyCursor struct{ at, id int64 }

func (c historyCursor) String() string {
	return strconv.FormatInt(c.at, 10) + "." + strconv.FormatInt(c.id, 10)
}

// parseHistoryCursor accepts only the canonical form produced by historyCursor.
func parseHistoryCursor(s string) (at, id int64, ok bool) {
	head, tail, found := strings.Cut(s, ".")
	if !found {
		return 0, 0, false
	}
	at, errAt := strconv.ParseInt(head, 10, 64)
	id, errID := strconv.ParseInt(tail, 10, 64)
	if errAt != nil || errID != nil || at < 0 || id <= 0 || (historyCursor{at, id}).String() != s {
		return 0, 0, false
	}
	return at, id, true
}

type closedApplication struct {
	contract.Application
	cursor historyCursor
}

func scanActiveApplication(rows *sql.Rows) (contract.Application, error) {
	var a contract.Application
	var recvAt int64
	var mode Mode
	if err := rows.Scan(&a.UserID, &recvAt, &mode, &a.Name, &a.Username); err != nil {
		return contract.Application{}, errors.New("decode guard session for application list")
	}
	a.Status, a.RequestedAt, a.Mode = statusVerifying, time.UnixMilli(recvAt).UTC(), mode.String()
	return a, nil
}

func scanClosedApplication(rows *sql.Rows) (closedApplication, error) {
	var row closedApplication
	var result Result
	var reason Reason
	var mode Mode
	var opened sql.NullBool
	if err := rows.Scan(&row.cursor.id, &row.UserID, &result, &reason, &row.cursor.at, &mode, &row.ClientError,
		&row.Name, &row.Username, &opened); err != nil {
		return closedApplication{}, fmt.Errorf("decode guard history %d for application list", row.cursor.id)
	}
	row.Status, row.Reason = applicationStatus(result, reason)
	if row.Reason == string(ReasonTimeout) && opened.Valid {
		row.Reason = contract.TimeoutUnopened
		if opened.Bool {
			row.Reason = contract.TimeoutOpened
		}
	}
	row.RequestedAt, row.Mode = time.UnixMilli(row.cursor.at).UTC(), mode.String()
	return row, nil
}

// applicationStatus reports failures as "failed" with the result as reason; unknown results count as errors.
func applicationStatus(result Result, reason Reason) (status, why string) {
	switch result {
	case ResultApproved, ResultDeclined, ResultQueued, ResultMissed, ResultSuperseded, ResultExpired, ResultWithdrawn:
		return string(result), string(reason)
	case ResultChatClosed, ResultBotLostRights:
		return "failed", string(result)
	}
	return "failed", string(ResultError)
}

const historySweepBatch = 100

// historySweeper deletes expired history chat by chat within the janitor limits.
// The returned function keeps its position across runs; the janitor never runs one task concurrently.
// The time budget is measured with Deps.Now.
func (g *Guard) historySweeper() func(context.Context) (int, error) {
	after := int64(math.MinInt64)
	return func(ctx context.Context) (int, error) {
		now := g.deps.Now()
		total := 0
		for {
			if err := ctx.Err(); err != nil {
				return total, err
			}
			if total >= janitor.SweepRows || g.deps.Now().Sub(now) >= janitor.SweepBudget {
				return total, janitor.ErrBacklog
			}
			var chat, oldest int64
			err := g.deps.Store.Read().QueryRowContext(ctx, nextHistoryChatSQL, after).Scan(&chat, &oldest)
			if errors.Is(err, sql.ErrNoRows) {
				after = math.MinInt64
				return total, nil
			}
			if err != nil {
				return total, fmt.Errorf("find next chat in guard history: %w", err)
			}
			cutoff := now.Add(-time.Duration(g.RetentionDays(chat)) * 24 * time.Hour).UnixMilli()
			// Closure never precedes receipt, so a newer oldest receipt means nothing has expired.
			if oldest >= cutoff {
				after = chat
				continue
			}
			// The lookup may have waited for a read connection; stop before submitting a delete once the budget is spent.
			if g.deps.Now().Sub(now) >= janitor.SweepBudget {
				return total, janitor.ErrBacklog
			}
			limit := min(historySweepBatch, janitor.SweepRows-total)
			var deleted int
			if err := g.deps.Store.WriteWait(ctx, func(tx *sql.Tx) error {
				var err error
				deleted, err = affectedRows(tx.Exec(expireHistorySQL, chat, cutoff, cutoff, limit))
				return err
			}); err != nil {
				return total, err
			}
			total += deleted
			if deleted < limit {
				after = chat
			}
		}
	}
}

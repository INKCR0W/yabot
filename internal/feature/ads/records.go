package ads

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/a0love/yabot/internal/platform/classifier"
	"github.com/a0love/yabot/internal/tenant/contract"
	"github.com/a0love/yabot/internal/tenant/recordlist"
)

var _ contract.AdLog = (*Ads)(nil)

const maxAdsFrom = 20

const recordColumns = `id, message_id, user_id, name, username, content, text, sent_at, kind, part, source, message_state, member_state, dismissed, handled_by`

func (a *Ads) AdRecords(ctx context.Context, chatID int64, query contract.AdQuery) (records []contract.AdRecord, next string, err error) {
	before, err := recordlist.ParseCursor(query.Before)
	if err != nil {
		return nil, "", err
	}
	condition, args := "", []any{chatID, before.At, before.ID}
	if query.Kind != "" {
		condition, args = ` AND kind = ?`, append(args, query.Kind)
	}
	search, searchArgs := recordlist.Search(query.Search)
	args = append(append(args, searchArgs...), query.Limit+1)
	rows, err := a.deps.Store.Read().QueryContext(ctx, `SELECT `+recordColumns+` FROM ad_records
		WHERE chat_id = ? AND (sent_at, id) < (?, ?)`+condition+search+` ORDER BY sent_at DESC, id DESC LIMIT ?`, args...)
	if err != nil {
		return nil, "", fmt.Errorf("query ad records: %w", err)
	}
	records, err = scanRecords(rows)
	if len(records) > query.Limit {
		records = records[:query.Limit]
		last := records[query.Limit-1]
		next = recordlist.Cursor{At: last.SentAt.Unix(), ID: last.ID}.String()
	}
	return records, next, err
}

func (a *Ads) AdsFrom(ctx context.Context, chatID, userID int64) ([]contract.AdRecord, error) {
	// Left to itself, SQLite walks the chat's records to avoid sorting, all of them when the sender has only a few.
	rows, err := a.deps.Store.Read().QueryContext(ctx, `SELECT `+recordColumns+` FROM ad_records INDEXED BY ad_records_user
		WHERE user_id = ? AND chat_id = ? ORDER BY sent_at DESC, id DESC LIMIT ?`, userID, chatID, maxAdsFrom)
	if err != nil {
		return nil, fmt.Errorf("query ad records of a sender: %w", err)
	}
	return scanRecords(rows)
}

func (a *Ads) AdRecord(ctx context.Context, chatID, id int64) (contract.AdRecord, bool, error) {
	record, err := scanRecord(a.deps.Store.Read().QueryRowContext(ctx,
		`SELECT `+recordColumns+` FROM ad_records WHERE id = ? AND chat_id = ?`, id, chatID))
	if errors.Is(err, sql.ErrNoRows) {
		return contract.AdRecord{}, false, nil
	}
	return record, err == nil, err
}

// repeatsName reports whether r only says again that its sender has this name. What was done to a message is always recorded.
func (a *Ads) repeatsName(ctx context.Context, r record) bool {
	return r.part == classifier.Name && r.handled == handled{messageKept, memberUntouched} &&
		a.hasRecord(ctx, r.message, `name = ? AND kind = ? AND part = ? AND sent_at > ?`,
			r.name, string(r.kind), string(r.part), r.sentAt.Add(-sameNamePeriod).Unix())
}

// repeatsBio reports whether the AI has already got the sender recorded for their profile, with this bio. Records are
// deleted after a week.
func (a *Ads) repeatsBio(ctx context.Context, m message, bio string) bool {
	return a.hasRecord(ctx, m, `bio = ? AND part IN (?, ?) AND source = ?`,
		bio, string(classifier.Bio), string(classifier.Channel), string(byReview))
}

// hasRecord reports whether the sender has a record in the group that meets the condition.
func (a *Ads) hasRecord(ctx context.Context, m message, condition string, args ...any) (found bool) {
	if err := a.deps.Store.Read().QueryRowContext(context.WithoutCancel(ctx), `SELECT EXISTS (SELECT 1 FROM ad_records INDEXED BY ad_records_user
		WHERE user_id = ? AND chat_id = ? AND `+condition+`)`, append([]any{m.userID, m.chatID}, args...)...).Scan(&found); err != nil {
		a.deps.Log.Warn("earlier ad records could not be read", "chat_id", m.chatID, "error", err)
	}
	return found
}

func (a *Ads) AdsToday(ctx context.Context, chatID int64) (count int64, err error) {
	y, m, d := a.deps.Now().In(a.deps.StatsLocation).Date()
	err = a.deps.Store.Read().QueryRowContext(ctx, `SELECT count(*) FROM ad_records WHERE chat_id = ? AND sent_at >= ?`,
		chatID, time.Date(y, m, d, 0, 0, 0, 0, a.deps.StatsLocation).Unix()).Scan(&count)
	return count, err
}

func scanRecords(rows *sql.Rows) (records []contract.AdRecord, err error) {
	defer func() { err = errors.Join(err, rows.Close()) }()
	for rows.Next() {
		record, err := scanRecord(rows)
		if err != nil {
			return nil, err
		}
		records = append(records, record)
	}
	return records, rows.Err()
}

func scanRecord(row interface{ Scan(...any) error }) (contract.AdRecord, error) {
	var r contract.AdRecord
	var sentAt int64
	if err := row.Scan(&r.ID, &r.MessageID, &r.UserID, &r.Name, &r.Username, &r.Content, &r.Text, &sentAt, &r.Kind, &r.Part, &r.Source,
		&r.Message, &r.Member, &r.IsDismissed, &r.HandledBy); err != nil {
		return contract.AdRecord{}, fmt.Errorf("read ad record: %w", err)
	}
	r.SentAt = time.Unix(sentAt, 0).UTC()
	return r, nil
}

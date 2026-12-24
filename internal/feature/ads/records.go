package ads

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/INKCR0W/yabot/internal/tenant/contract"
	"github.com/INKCR0W/yabot/internal/tenant/recordlist"
)

var _ contract.AdLog = (*Ads)(nil)

const recordColumns = `id, message_id, user_id, name, username, text, sent_at, kind, source, message_state, member_state, dismissed`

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
	defer func() { err = errors.Join(err, rows.Close()) }()
	for rows.Next() {
		if len(records) == query.Limit {
			last := records[query.Limit-1]
			next = recordlist.Cursor{At: last.SentAt.Unix(), ID: last.ID}.String()
			break
		}
		record, err := scanRecord(rows)
		if err != nil {
			return nil, "", err
		}
		records = append(records, record)
	}
	return records, next, rows.Err()
}

func (a *Ads) AdRecord(ctx context.Context, chatID, id int64) (contract.AdRecord, bool, error) {
	record, err := scanRecord(a.deps.Store.Read().QueryRowContext(ctx,
		`SELECT `+recordColumns+` FROM ad_records WHERE id = ? AND chat_id = ?`, id, chatID))
	if errors.Is(err, sql.ErrNoRows) {
		return contract.AdRecord{}, false, nil
	}
	return record, err == nil, err
}

func (a *Ads) AdsToday(ctx context.Context, chatID int64) (count int64, err error) {
	y, m, d := a.deps.Now().In(a.deps.StatsLocation).Date()
	err = a.deps.Store.Read().QueryRowContext(ctx, `SELECT count(*) FROM ad_records WHERE chat_id = ? AND sent_at >= ?`,
		chatID, time.Date(y, m, d, 0, 0, 0, 0, a.deps.StatsLocation).Unix()).Scan(&count)
	return count, err
}

func scanRecord(row interface{ Scan(...any) error }) (contract.AdRecord, error) {
	var r contract.AdRecord
	var sentAt int64
	if err := row.Scan(&r.ID, &r.MessageID, &r.UserID, &r.Name, &r.Username, &r.Text, &sentAt, &r.Kind, &r.Source, &r.Message, &r.Member, &r.IsDismissed); err != nil {
		return contract.AdRecord{}, fmt.Errorf("read ad record: %w", err)
	}
	r.SentAt = time.Unix(sentAt, 0).UTC()
	return r, nil
}

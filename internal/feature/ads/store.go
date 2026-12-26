package ads

import (
	"database/sql"
	_ "embed"
	"fmt"
	"time"

	"github.com/a0love/yabot/internal/platform/classifier"
	"github.com/a0love/yabot/internal/platform/store"
	"github.com/a0love/yabot/internal/tenant/contract"
)

//go:embed schema.sql
var schemaSQL string

//go:embed part.sql
var partSQL string

//go:embed exempt.sql
var exemptSQL string

//go:embed versions.sql
var versionsSQL string

//go:embed channel.sql
var channelSQL string

//go:embed content.sql
var contentSQL string

func Migrations() []store.Migration {
	return []store.Migration{
		{Component: feature, Version: 1, SQL: schemaSQL},
		{Component: feature, Version: 2, SQL: partSQL},
		{Component: feature, Version: 3, SQL: exemptSQL},
		{Component: feature, Version: 4, SQL: versionsSQL},
		{Component: feature, Version: 5, SQL: channelSQL},
		{Component: feature, Version: 6, SQL: contentSQL},
	}
}

const (
	keepRecords       = contract.AdRetentionDays * 24 * time.Hour
	maxRecordsPerChat = 2000
	maxRecordRunes    = 1000
	// A name that gets every message of its sender recorded is recorded once in this time.
	sameNamePeriod = 24 * time.Hour
)

type messageState string

const (
	messageKept       messageState = "kept"
	messageDeleted    messageState = "deleted"
	messageNotDeleted messageState = "failed"
)

type memberState string

const (
	memberUntouched memberState = "none"
	memberBanned    memberState = "banned"
	memberNotBanned memberState = "failed" // They could not be removed or blacklisted.
)

type record struct {
	message
	bio, channel string
	kind         kind
	part         classifier.Part
	source       source
	handled
}

type handled struct {
	message messageState
	member  memberState
}

// insertRecord skips a version of a message that is already recorded, which happens when an update is delivered again
// after a crash.
func insertRecord(r record, valid func() bool) store.Op {
	return func(tx *sql.Tx) error {
		if !valid() {
			return nil
		}
		if _, err := tx.Exec(`INSERT INTO ad_records
			(chat_id, user_id, message_id, sent_at, edited_at, name, username, bio, channel, content, text, kind, part, source, message_state, member_state)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT (chat_id, message_id, edited_at) DO NOTHING`,
			r.chatID, r.userID, r.id, r.sentAt.Unix(), r.editedAt, r.name, r.username, r.bio, r.channel, string(r.content),
			truncate(r.text, maxRecordRunes), string(r.kind), string(r.part), string(r.source), string(r.handled.message), string(r.handled.member)); err != nil {
			return fmt.Errorf("insert ad record: %w", err)
		}
		if _, err := tx.Exec(`DELETE FROM ad_records WHERE chat_id = ?1 AND (sent_at, id) <= (
			SELECT sent_at, id FROM ad_records WHERE chat_id = ?1 ORDER BY sent_at DESC, id DESC LIMIT 1 OFFSET ?2
		)`, r.chatID, maxRecordsPerChat); err != nil {
			return fmt.Errorf("trim ad records: %w", err)
		}
		return nil
	}
}

func truncate(text string, limit int) string {
	runes := 0
	for i := range text {
		if runes == limit {
			return text[:i]
		}
		runes++
	}
	return text
}

func expireRecords(now func() time.Time) func(*sql.Tx, int) (int, error) {
	return func(tx *sql.Tx, limit int) (int, error) {
		return changeRows(tx, `DELETE FROM ad_records WHERE id IN (SELECT id FROM ad_records WHERE sent_at < ? LIMIT ?)`,
			now().Add(-keepRecords).Unix(), limit)
	}
}

func changeRows(tx *sql.Tx, query string, args ...any) (int, error) {
	result, err := tx.Exec(query, args...)
	if err != nil {
		return 0, err
	}
	rows, err := result.RowsAffected()
	return int(rows), err
}

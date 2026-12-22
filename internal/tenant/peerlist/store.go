package peerlist

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/INKCR0W/yabot/internal/platform/store"
)

const (
	componentName  = "peerlist"
	chatListLimit  = 1000
	pageSize       = 50
	purgeBatchSize = 500
)

const schema = `CREATE TABLE peer_lists (
    list TEXT NOT NULL CHECK (list IN ('blacklist', 'operators')),
    chat_id INTEGER NOT NULL,
    peer_id INTEGER NOT NULL,
    added_at INTEGER NOT NULL,
    PRIMARY KEY (chat_id, list, peer_id)
) WITHOUT ROWID;`

const managerListsSQL = `CREATE TABLE peer_lists_new (
    list TEXT NOT NULL CHECK (list IN ('blacklist', 'operators', 'managers', 'admins')),
    chat_id INTEGER NOT NULL,
    peer_id INTEGER NOT NULL,
    added_at INTEGER NOT NULL,
    PRIMARY KEY (chat_id, list, peer_id)
) WITHOUT ROWID;
INSERT INTO peer_lists_new (list, chat_id, peer_id, added_at) SELECT list, chat_id, peer_id, added_at FROM peer_lists;
DROP TABLE peer_lists;
ALTER TABLE peer_lists_new RENAME TO peer_lists;
CREATE INDEX peer_lists_admins ON peer_lists (peer_id) WHERE list = 'admins';`

func Migrations() []store.Migration {
	return []store.Migration{
		{Component: componentName, Version: 1, SQL: schema},
		{Component: componentName, Version: 2, SQL: managerListsSQL},
	}
}

func loadMembership(ctx context.Context, db *sql.DB) (_ membership, err error) {
	rows, err := db.QueryContext(ctx, `SELECT chat_id, list, peer_id FROM peer_lists`)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, rows.Close()) }()

	loaded := make(membership)
	for rows.Next() {
		var key listKey
		var peerID int64
		if err := rows.Scan(&key.chatID, &key.kind, &peerID); err != nil {
			return nil, err
		}
		loaded.add(key, peerID)
	}
	return loaded, rows.Err()
}

func insertPeer(tx *sql.Tx, key listKey, peerID int64, now func() time.Time) (bool, error) {
	var exists bool
	err := tx.QueryRow(`SELECT EXISTS (
		SELECT 1 FROM peer_lists WHERE chat_id = ? AND list = ? AND peer_id = ?
	)`, key.chatID, key.kind, peerID).Scan(&exists)
	if err != nil || exists {
		return false, err
	}
	if key.chatID != Global {
		var count int
		if err := tx.QueryRow(`SELECT count(*) FROM peer_lists WHERE chat_id = ? AND list = ?`,
			key.chatID, key.kind).Scan(&count); err != nil {
			return false, err
		}
		if count >= chatListLimit {
			return false, ErrFull
		}
	}
	_, err = tx.Exec(`INSERT INTO peer_lists (chat_id, list, peer_id, added_at) VALUES (?, ?, ?, ?)`,
		key.chatID, key.kind, peerID, now().Unix())
	return err == nil, err
}

func deletePeer(tx *sql.Tx, key listKey, peerID int64) (bool, error) {
	result, err := tx.Exec(`DELETE FROM peer_lists WHERE chat_id = ? AND list = ? AND peer_id = ?`,
		key.chatID, key.kind, peerID)
	if err != nil {
		return false, err
	}
	deleted, err := result.RowsAffected()
	return deleted != 0, err
}

// Page returns up to 50 entries with peer IDs greater than after, in ascending order.
// Pass math.MinInt64 for the first page. An empty page returns a zero next cursor.
func (l *Lists) Page(ctx context.Context, kind Kind, chatID, after int64) (entries []Entry, next int64, more bool, err error) {
	rows, err := l.store.Read().QueryContext(ctx, `SELECT peer_id, added_at FROM peer_lists
		WHERE chat_id = ? AND list = ? AND peer_id > ? ORDER BY peer_id LIMIT ?`, chatID, kind, after, pageSize+1)
	if err != nil {
		return nil, 0, false, err
	}
	defer func() { err = errors.Join(err, rows.Close()) }()

	for rows.Next() {
		if len(entries) == pageSize {
			more = true
			break
		}
		var entry Entry
		var addedAt int64
		if err := rows.Scan(&entry.PeerID, &addedAt); err != nil {
			return nil, 0, false, err
		}
		entry.AddedAt = time.Unix(addedAt, 0).UTC()
		entries = append(entries, entry)
		next = entry.PeerID
	}
	if err := rows.Err(); err != nil {
		return nil, 0, false, err
	}
	return entries, next, more, nil
}

type listPeer struct {
	kind   Kind
	peerID int64
}

func deleteChatPeers(tx *sql.Tx, chatID int64) (deleted []listPeer, err error) {
	rows, err := tx.Query(`DELETE FROM peer_lists WHERE (chat_id, list, peer_id) IN (
		SELECT chat_id, list, peer_id FROM peer_lists WHERE chat_id = ? LIMIT ?
	) RETURNING list, peer_id`, chatID, purgeBatchSize)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, rows.Close()) }()

	for rows.Next() {
		var peer listPeer
		if err := rows.Scan(&peer.kind, &peer.peerID); err != nil {
			return nil, err
		}
		deleted = append(deleted, peer)
	}
	return deleted, rows.Err()
}

func replacePeers(tx *sql.Tx, key listKey, peers map[int64]struct{}, now func() time.Time) error {
	if _, err := tx.Exec(`DELETE FROM peer_lists WHERE chat_id = ? AND list = ?`, key.chatID, key.kind); err != nil {
		return err
	}
	for peerID := range peers {
		if _, err := tx.Exec(`INSERT INTO peer_lists (chat_id, list, peer_id, added_at) VALUES (?, ?, ?, ?)`,
			key.chatID, key.kind, peerID, now().Unix()); err != nil {
			return err
		}
	}
	return nil
}

func deleteAdmin(tx *sql.Tx, userID int64) (chatIDs []int64, err error) {
	rows, err := tx.Query(`DELETE FROM peer_lists WHERE (chat_id, list, peer_id) IN (
		SELECT chat_id, list, peer_id FROM peer_lists WHERE list = 'admins' AND peer_id = ? LIMIT ?
	) RETURNING chat_id`, userID, purgeBatchSize)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	for rows.Next() {
		var chatID int64
		if err := rows.Scan(&chatID); err != nil {
			return nil, err
		}
		chatIDs = append(chatIDs, chatID)
	}
	return chatIDs, rows.Err()
}

package ads

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/go-telegram/bot/models"

	"github.com/a0love/yabot/internal/platform/dispatch"
	"github.com/a0love/yabot/internal/platform/store"
)

// exemptions holds the senders someone called harmless. They are not checked until they leave or join again, or until
// someone has their message deleted or has them banned after all, whether or not Telegram does it.
type exemptions map[dispatch.Key]struct{}

func (a *Ads) isExempt(sh *dispatch.Shard, k dispatch.Key) bool {
	_, ok := a.shards.Get(sh)[k]
	return ok
}

// handleMember does not wait in the mailbox, where a full one would lose the change.
func (a *Ads) handleMember(_ context.Context, sh *dispatch.Shard, u *models.Update, _ time.Time, _ dispatch.Ack) {
	k := keyOf(u.ChatMember.Chat.ID, memberOf(u.ChatMember).ID)
	a.looks.forget(k)
	if a.isExempt(sh, k) {
		a.endExemption(sh, k)
	}
}

func (a *Ads) endExemption(sh *dispatch.Shard, k dispatch.Key) {
	delete(a.shards.Get(sh), k)
	a.write(deleteExemption(k))
}

func (a *Ads) exempt(sh *dispatch.Shard, k dispatch.Key) {
	a.shards.Get(sh)[k] = struct{}{}
	a.write(saveExemption(k))
}

func saveExemption(k dispatch.Key) store.Op {
	return func(tx *sql.Tx) error {
		_, err := tx.Exec(`INSERT INTO ad_exempt (chat_id, user_id) VALUES (?, ?) ON CONFLICT DO NOTHING`, k.A, k.B)
		return err
	}
}

func deleteExemption(k dispatch.Key) store.Op {
	return func(tx *sql.Tx) error {
		_, err := tx.Exec(`DELETE FROM ad_exempt WHERE chat_id = ? AND user_id = ?`, k.A, k.B)
		return err
	}
}

// write does not wait. A lost write only matters after a restart: someone is checked again, or stays exempt although
// they left and came back.
func (a *Ads) write(op store.Op) {
	failed := func(err error) {
		if err != nil {
			a.countWriteError("exempt")
		}
	}
	if err := a.deps.Store.Write(op, failed); err != nil {
		failed(err)
	}
}

func (a *Ads) restoreExemptions(ctx context.Context) (err error) {
	rows, err := a.deps.Store.Read().QueryContext(ctx, `SELECT chat_id, user_id FROM ad_exempt`)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	for rows.Next() {
		var chatID, userID int64
		if err := rows.Scan(&chatID, &userID); err != nil {
			return errors.New("decode exempt sender")
		}
		k := keyOf(chatID, userID)
		if err := a.submit(ctx, k, func(_ context.Context, sh *dispatch.Shard) { a.shards.Get(sh)[k] = struct{}{} }); err != nil {
			return err
		}
	}
	return rows.Err()
}

func (a *Ads) submit(ctx context.Context, k dispatch.Key, task dispatch.Task) error {
	for {
		err := a.deps.Dispatcher.Submit(k, task)
		if !errors.Is(err, dispatch.ErrBusy) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Millisecond):
		}
	}
}

package ads

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"time"

	"github.com/go-telegram/bot/models"

	"github.com/INKCR0W/yabot/internal/platform/dispatch"
	"github.com/INKCR0W/yabot/internal/platform/store"
)

// progress holds how many messages of each sender have been checked, or passed when no more are. A sender who is
// missing is checked from the start. Only passed is stored, so a restart costs a few more checks.
type progress map[dispatch.Key]uint8

const passed = math.MaxUint8

// handleMember starts over with the member. It does not wait in the mailbox, where a full one would lose the change.
func (a *Ads) handleMember(_ context.Context, sh *dispatch.Shard, u *models.Update, _ time.Time, _ dispatch.Ack) {
	k, senders := keyOf(u.ChatMember.Chat.ID, memberOf(u.ChatMember).ID), a.shards.Get(sh)
	if senders[k] == passed {
		a.write(deletePassed(k))
	}
	delete(senders, k)
}

func (a *Ads) advance(sh *dispatch.Shard, k dispatch.Key, by int) {
	senders := a.shards.Get(sh)
	if n := int(senders[k]) + by; n < a.settings.Get(k.A).Messages {
		senders[k] = uint8(n)
		return
	}
	a.pass(sh, k)
}

func (a *Ads) pass(sh *dispatch.Shard, k dispatch.Key) {
	a.shards.Get(sh)[k] = passed
	a.write(savePassed(k))
}

func savePassed(k dispatch.Key) store.Op {
	return func(tx *sql.Tx) error {
		_, err := tx.Exec(`INSERT INTO ad_passed (chat_id, user_id) VALUES (?, ?) ON CONFLICT DO NOTHING`, k.A, k.B)
		return err
	}
}

func deletePassed(k dispatch.Key) store.Op {
	return func(tx *sql.Tx) error {
		_, err := tx.Exec(`DELETE FROM ad_passed WHERE chat_id = ? AND user_id = ?`, k.A, k.B)
		return err
	}
}

// write does not wait. A lost write only matters after a restart: someone is checked again, or passes although they
// left and came back.
func (a *Ads) write(op store.Op) {
	failed := func(err error) {
		if err != nil {
			a.countWriteError("passed")
		}
	}
	if err := a.deps.Store.Write(op, failed); err != nil {
		failed(err)
	}
}

func (a *Ads) restorePassed(ctx context.Context) (err error) {
	rows, err := a.deps.Store.Read().QueryContext(ctx, `SELECT chat_id, user_id FROM ad_passed`)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	for rows.Next() {
		var chatID, userID int64
		if err := rows.Scan(&chatID, &userID); err != nil {
			return errors.New("decode passed sender")
		}
		k := keyOf(chatID, userID)
		if err := a.submit(ctx, k, func(_ context.Context, sh *dispatch.Shard) { a.shards.Get(sh)[k] = passed }); err != nil {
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

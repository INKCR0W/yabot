package ads

import (
	"context"
	"database/sql"
	"maps"

	"github.com/INKCR0W/yabot/internal/platform/dispatch"
	"github.com/INKCR0W/yabot/internal/tenant/contract"
)

var (
	_ contract.UserEraser = (*Ads)(nil)
	_ contract.ChatPurger = (*Ads)(nil)
)

const deleteBatchRows = 500

func (a *Ads) DeleteUser(ctx context.Context, userID int64) error {
	valid := func() bool { return true }
	if err := a.forget(ctx, func(k dispatch.Key) bool { return k.B == userID }, valid); err != nil {
		return err
	}
	if err := a.deleteAll(ctx, valid, `DELETE FROM ad_passed WHERE user_id = ?1 AND chat_id IN (
		SELECT chat_id FROM ad_passed WHERE user_id = ?1 LIMIT ?2)`, userID); err != nil {
		return err
	}
	return a.deleteAll(ctx, valid, `DELETE FROM ad_records WHERE id IN (SELECT id FROM ad_records WHERE user_id = ? LIMIT ?)`, userID)
}

func (a *Ads) PurgeChat(ctx context.Context, chatID int64, valid func() bool) error {
	if err := a.forget(ctx, func(k dispatch.Key) bool { return k.A == chatID }, valid); err != nil {
		return err
	}
	if err := a.deleteAll(ctx, valid, `DELETE FROM ad_passed WHERE chat_id = ?1 AND user_id IN (
		SELECT user_id FROM ad_passed WHERE chat_id = ?1 LIMIT ?2)`, chatID); err != nil {
		return err
	}
	return a.deleteAll(ctx, valid, `DELETE FROM ad_records WHERE id IN (SELECT id FROM ad_records WHERE chat_id = ? LIMIT ?)`, chatID)
}

// forget leaves the rows to the caller.
func (a *Ads) forget(ctx context.Context, matches func(dispatch.Key) bool, valid func() bool) error {
	return a.deps.Dispatcher.RunOnAll(context.WithoutCancel(ctx), func(_ context.Context, sh *dispatch.Shard, done func(error)) {
		if !valid() {
			done(contract.ErrAborted)
			return
		}
		maps.DeleteFunc(a.shards.Get(sh), func(k dispatch.Key, _ uint8) bool { return matches(k) })
		done(nil)
	})
}

// deleteAll runs the query, which takes id and a row limit, until nothing is left.
func (a *Ads) deleteAll(ctx context.Context, valid func() bool, query string, id int64) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		var deleted int
		if err := a.deps.Store.WriteWait(context.WithoutCancel(ctx), func(tx *sql.Tx) error {
			if !valid() {
				return contract.ErrAborted
			}
			var err error
			deleted, err = deleteRows(tx, query, id, deleteBatchRows)
			return err
		}); err != nil {
			return err
		}
		if deleted < deleteBatchRows {
			return nil
		}
	}
}

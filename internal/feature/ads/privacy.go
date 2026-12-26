package ads

import (
	"context"
	"database/sql"
	"maps"

	"github.com/a0love/yabot/internal/platform/dispatch"
	"github.com/a0love/yabot/internal/tenant/contract"
)

var (
	_ contract.UserEraser = (*Ads)(nil)
	_ contract.ChatPurger = (*Ads)(nil)
)

const batchRows = 500

func (a *Ads) DeleteUser(ctx context.Context, userID int64) error {
	valid := func() bool { return true }
	if err := a.forget(ctx, func(k dispatch.Key) bool { return k.B == userID }, valid); err != nil {
		return err
	}
	if err := a.changeAll(ctx, valid, `DELETE FROM ad_exempt WHERE user_id = ?1 AND chat_id IN (
		SELECT chat_id FROM ad_exempt WHERE user_id = ?1 LIMIT ?2)`, userID); err != nil {
		return err
	}
	if err := a.changeAll(ctx, valid, `DELETE FROM ad_records WHERE id IN (SELECT id FROM ad_records WHERE user_id = ? LIMIT ?)`,
		userID); err != nil {
		return err
	}
	return a.changeAll(ctx, valid, `UPDATE ad_records SET handled_by = 0 WHERE id IN (
		SELECT id FROM ad_records WHERE handled_by = ? AND handled_by > 0 LIMIT ?)`, userID)
}

func (a *Ads) PurgeChat(ctx context.Context, chatID int64, valid func() bool) error {
	if err := a.forget(ctx, func(k dispatch.Key) bool { return k.A == chatID }, valid); err != nil {
		return err
	}
	if err := a.changeAll(ctx, valid, `DELETE FROM ad_exempt WHERE chat_id = ?1 AND user_id IN (
		SELECT user_id FROM ad_exempt WHERE chat_id = ?1 LIMIT ?2)`, chatID); err != nil {
		return err
	}
	return a.changeAll(ctx, valid, `DELETE FROM ad_records WHERE id IN (SELECT id FROM ad_records WHERE chat_id = ? LIMIT ?)`, chatID)
}

// forget leaves the rows to the caller.
func (a *Ads) forget(ctx context.Context, matches func(dispatch.Key) bool, valid func() bool) error {
	if err := a.deps.Dispatcher.RunOnAll(context.WithoutCancel(ctx), func(_ context.Context, sh *dispatch.Shard, done func(error)) {
		if !valid() {
			done(contract.ErrAborted)
			return
		}
		maps.DeleteFunc(a.shards.Get(sh), func(k dispatch.Key, _ struct{}) bool { return matches(k) })
		done(nil)
	}); err != nil {
		return err
	}
	a.looks.forgetAll(matches)
	return nil
}

// changeAll runs the query, which takes id and a row limit, until nothing is left to change.
func (a *Ads) changeAll(ctx context.Context, valid func() bool, query string, id int64) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		var changed int
		if err := a.deps.Store.WriteWait(context.WithoutCancel(ctx), func(tx *sql.Tx) error {
			if !valid() {
				return contract.ErrAborted
			}
			var err error
			changed, err = changeRows(tx, query, id, batchRows)
			return err
		}); err != nil {
			return err
		}
		if changed < batchRows {
			return nil
		}
	}
}

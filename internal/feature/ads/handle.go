package ads

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/a0love/yabot/internal/platform/dispatch"
	"github.com/a0love/yabot/internal/tenant/contract"
	"github.com/a0love/yabot/internal/tenant/moderation"
	"github.com/a0love/yabot/internal/tenant/peerlist"
)

// Telegram lets bots delete messages for this long.
const deletableFor = 48 * time.Hour

func (a *Ads) HandleAd(ctx context.Context, chatID, id int64, chosen contract.AdAction, valid func() bool, handler func() int64) (
	r contract.AdRecord, banOutcome string, err error) {
	chat, _ := a.deps.Chats.State(chatID)
	mark := a.deps.Erasure.Mark()
	r, found, err := a.AdRecord(ctx, chatID, id)
	if err != nil {
		return r, "", err
	}
	if !found {
		return r, "", contract.ErrNoAdRecord
	}
	k := keyOf(chatID, r.UserID)
	isDeletable := a.deps.Now().Sub(r.SentAt) < deletableFor
	switch chosen {
	case contract.DeleteAd:
		if !isDeletable {
			return r, "", contract.ErrAdTooOld
		}
		if !valid() {
			return r, "", peerlist.ErrStale
		}
		r.Message = string(a.deleteMessage(ctx, chatID, r.MessageID))
		err = a.updateRecord(ctx, id, handler, `message_state = ?, dismissed = 0`, r.Message)
	case contract.BanAdSender:
		outcome, banErr := a.ban(ctx, chatID, chat.Type, r.UserID, valid)
		if banErr != nil || outcome == moderation.TargetAdmin {
			return r, string(outcome), banErr
		}
		banOutcome = string(outcome)
		if r.Message != string(messageDeleted) && isDeletable {
			r.Message = string(a.deleteMessage(ctx, chatID, r.MessageID))
		}
		r.Member = string(memberStateOf(outcome))
		err = a.updateRecord(ctx, id, handler, `message_state = ?, member_state = ?, dismissed = 0`, r.Message, r.Member)
	case contract.DismissAd:
		// Someone who could not be removed is on the blacklist too.
		if _, err := a.deps.Lists.Remove(ctx, peerlist.Blacklist, chatID, r.UserID, valid); err != nil {
			return r, "", err
		}
		j := job{message: message{chatID: chatID, userID: r.UserID}, epoch: chat.MemberEpoch, mark: mark}
		if err := a.submit(ctx, k, func(_ context.Context, sh *dispatch.Shard) {
			if a.isCurrent(j) {
				a.exempt(sh, k)
			}
		}); err != nil {
			return r, "", err
		}
		r.Member = string(memberUntouched)
		err = a.updateRecord(ctx, id, handler, `member_state = ?, dismissed = 1`, r.Member)
	default:
		return r, "", fmt.Errorf("unknown ad action %q", chosen)
	}
	r.IsDismissed = chosen == contract.DismissAd
	if !r.IsDismissed {
		if submitErr := a.submit(ctx, k, func(_ context.Context, sh *dispatch.Shard) { a.endExemption(sh, k) }); err == nil {
			err = submitErr
		}
	}
	return r, banOutcome, err
}

// updateRecord also runs when the request was canceled, since the action itself has already happened.
func (a *Ads) updateRecord(ctx context.Context, id int64, handler func() int64, changes string, args ...any) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), recordTimeout)
	defer cancel()
	return a.deps.Store.WriteWait(ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec(`UPDATE ad_records SET `+changes+`, handled_by = ? WHERE id = ?`, append(args, handler(), id)...)
		return err
	})
}

package guard

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/INKCR0W/yabot/internal/platform/dispatch"
	"github.com/INKCR0W/yabot/internal/platform/miniapp/api"
	"github.com/INKCR0W/yabot/internal/platform/store"
	"github.com/INKCR0W/yabot/internal/tenant/contract"
)

var (
	_ contract.UserEraser = (*Guard)(nil)
	_ contract.ChatPurger = (*Guard)(nil)
)

var errDeleted = errors.New("guard: entity deleted")

type privacyMatch func(dispatch.Key, time.Time) bool

// DeleteUser uses the receive time in Unix milliseconds to bound deletion.
func (g *Guard) DeleteUser(ctx context.Context, userID int64) error {
	cutoff := g.deps.Now()
	return g.deleteData(ctx, func(k dispatch.Key, at time.Time) bool {
		return k.B == userID && at.UnixMilli() <= cutoff.UnixMilli()
	}, func() bool { return true }, func(deleted *int) store.Op {
		return deleteUserBatch(userID, cutoff, deleted)
	})
}

// PurgeChat calls valid before clearing each shard and before each write batch.
// valid must return quickly and must never wait for a shard or store write.
func (g *Guard) PurgeChat(ctx context.Context, chatID int64, valid func() bool) error {
	err := g.deleteData(ctx, func(k dispatch.Key, _ time.Time) bool {
		return k.A == chatID
	}, valid, func(deleted *int) store.Op {
		return deleteChatBatch(chatID, deleted)
	})
	if errors.Is(err, contract.ErrAborted) {
		return contract.ErrAborted
	}
	return err
}

func (g *Guard) deleteData(ctx context.Context, matches privacyMatch, valid func() bool, batch func(*int) store.Op) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := g.clearShards(ctx, matches, valid); err != nil {
		return err
	}
	// The writer processes pre-erasure proposals ahead of the first deletion batch.
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		var deleted int
		op := batch(&deleted)
		err := g.deps.Store.WriteWait(context.WithoutCancel(ctx), func(tx *sql.Tx) error {
			if !valid() {
				return contract.ErrAborted
			}
			return op(tx)
		})
		if err != nil {
			return err
		}
		if deleted < privacyBatchRows {
			return ctx.Err()
		}
	}
}

func (g *Guard) clearShards(ctx context.Context, matches privacyMatch, valid func() bool) error {
	// Clearing is brief, so cancellation does not leave a shard task running after return.
	return g.deps.Dispatcher.RunOnAll(context.WithoutCancel(ctx), func(_ context.Context, sh *dispatch.Shard, done func(error)) {
		if !valid() {
			done(contract.ErrAborted)
			return
		}
		g.clearShard(sh, matches)
		done(nil)
	})
}

func (g *Guard) clearShard(sh *dispatch.Shard, matches privacyMatch) {
	local := g.shards.Get(sh)
	for k, active := range local.sessions {
		if !matches(k, active.RecvAt) {
			continue
		}
		if active.waiter != nil {
			settleWaiter(&active, apiResponse{status: http.StatusNotFound, code: api.CodeNotFound})
			g.observe(active.Session, "api_removed", slog.LevelInfo)
		}
		delete(local.sessions, k)
		g.quota.release(k.A, quotaClaim{total: true, chat: usesChatSlot(active.Session)})
		g.metrics.addActive(-1)
		local.unindexIfEmpty(k)
		// A newer proposal still owns its hold and must be allowed to commit.
		if local.pending[k] == nil {
			sh.Drop(k, errDeleted)
		}
	}
	for k, pending := range local.pending {
		if !matches(k, pending.next.RecvAt) {
			continue
		}
		delete(local.pending, k)
		local.unindexIfEmpty(k)
		g.releaseClaim(pending.work)
		g.abort(pending.work, errDeleted)
		sh.Drop(k, errDeleted)
	}
	for k, elem := range local.recent.entries {
		entry := &elem.Value.(*recentEntry).value
		if matches(k, entry.RecvAt) {
			local.recent.evict(elem)
		} else if matches(k, time.Time{}) {
			// A newer application keeps its entry, but the user's cooldown goes whenever it started.
			entry.DeclinedAt = time.Time{}
		}
	}
}

package guard

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/INKCR0W/yabot/internal/platform/dispatch"
)

func (*Guard) Name() string { return "guard" }

// Start requires the store, dispatcher, scheduler and settings to be ready, chats to be preloaded, and the sender to be started.
// It loads every session before returning, while recovery writes and sends may still be in flight.
func (g *Guard) Start(ctx context.Context) error {
	startedAt := g.deps.Now()
	db := g.deps.Store.Read()
	var history, sessions int
	if err := readRecentHistory(ctx, db, startedAt.Add(-recentTTL), func(row historyRow) error {
		history++
		k := keyOf(row.Chat, row.User)
		return g.submitRecovery(ctx, k, func(_ context.Context, sh *dispatch.Shard) {
			restoreRecentHistory(g.shards.Get(sh).recent, k, row, startedAt)
		})
	}); err != nil {
		return fmt.Errorf("restore guard history: %w", err)
	}
	if err := readSessions(ctx, db, func(s Session) error {
		sessions++
		k := keyOf(s.Chat, s.User)
		return g.submitRecovery(ctx, k, func(_ context.Context, sh *dispatch.Shard) {
			g.restoreSession(sh, k, s)
		})
	}); err != nil {
		return fmt.Errorf("restore guard sessions: %w", err)
	}
	// The inbox is FIFO, so every load has run once this returns.
	if err := g.deps.Dispatcher.RunOnAll(ctx, func(_ context.Context, _ *dispatch.Shard, done func(error)) { done(nil) }); err != nil {
		return fmt.Errorf("finish guard recovery: %w", err)
	}
	g.deps.Log.InfoContext(ctx, "guard recovery complete", "sessions", sessions, "history_rows", history,
		"duration", g.deps.Now().Sub(startedAt))
	return nil
}

func (*Guard) Stop(context.Context) error { return nil }

func (g *Guard) submitRecovery(ctx context.Context, k dispatch.Key, task dispatch.Task) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := g.deps.Dispatcher.Submit(k, task)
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

func restoreRecentHistory(table *recentTable, k dispatch.Key, row historyRow, now time.Time) {
	prev, ok := table.get(k, now)
	newer := !ok || row.Order.After(prev.Order)
	declined := createsCooldown(row.Result, row.Reason) && row.ClosedAt.After(prev.DeclinedAt)
	if !newer && !declined {
		return
	}
	if newer {
		prev.Order, prev.RecvMilli = row.Order, row.RecvAt.UnixMilli()
		prev.QueryHash, prev.Result = row.QueryHash, row.Result
		prev.CooldownNotified = prev.CooldownNotified || row.Reason == ReasonCooldown
	}
	if declined {
		prev.DeclinedAt, prev.CooldownNotified = row.ClosedAt, false
	}
	// The history query streams in closure-time order, preserving expiry order in the table.
	table.put(k, prev, row.ClosedAt)
}

func (g *Guard) restoreSession(sh *dispatch.Shard, k dispatch.Key, s Session) {
	local := g.shards.Get(sh)
	g.quota.restore(s)
	local.index(k)
	g.install(local, k, s, persistEffect{}, g.deps.Now())
	sh.DeferInternal(k, g.item(&eventWork{source: s, event: event{Kind: eventRecover}}))
}

func (q *sessionQuota) restore(s Session) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.total++
	if usesChatSlot(s) {
		q.chats[s.Chat]++
	}
}

// spreadRecoveredExpiry spreads overdue expiries over 10 seconds by user ID.
func spreadRecoveredExpiry(k dispatch.Key, effects []effect, now time.Time) {
	for _, e := range effects {
		timer := e.ScheduleAt
		if timer == nil || timer.Kind != eventExpire || timer.At.After(now) {
			continue
		}
		timer.triggerAt = now.Add(time.Duration(k.B%100) * 100 * time.Millisecond)
	}
}

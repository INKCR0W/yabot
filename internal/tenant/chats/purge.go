package chats

import (
	"context"
	"errors"

	"github.com/INKCR0W/yabot/internal/platform/dispatch"
)

// Purge requires the membership epoch observed before live authorization. Once the shard
// starts processing, it can commit the request even after ctx ends.
func (c *Chats) Purge(ctx context.Context, chatID, userID int64, epoch uint64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	request := purgeRequested{userID: userID, epoch: epoch}
	snapshot, _ := c.State(chatID)
	if err := request.check(snapshot.State, snapshot.OwnerID, snapshot.MemberEpoch); err != nil {
		return err
	}
	k := keyOf(chatID)
	result := make(chan error, 1)
	work := &eventWork{event: request, caller: ctx, reply: func(err error) { result <- err }}
	err := c.dispatch.Submit(k, dispatch.SettleOnPanic(func(runCtx context.Context, sh *dispatch.Shard) {
		c.enqueueExternal(runCtx, sh, k, work)
	}, work.answer))
	switch {
	case errors.Is(err, dispatch.ErrBusy):
		c.count(`yabot_chats_overload_total{source="purge_inbox"}`)
		c.log.Info("chat purge inbox full", "chat_id", chatID)
		return ErrBusy
	case errors.Is(err, dispatch.ErrClosed):
		c.count(`yabot_chats_events_total{outcome="purge_dispatch_closed"}`)
		c.log.Info("chat purge could not be submitted", "chat_id", chatID)
		return err
	case err != nil:
		return err
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case err := <-result:
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return err
	}
}

func (r purgeRequested) check(state ChatState, ownerID int64, epoch uint64) error {
	if state == NoRecord || epoch != r.epoch {
		return ErrMembershipChanged
	}
	if ownerID == 0 || ownerID != r.userID {
		return ErrForbidden
	}
	switch state {
	case Active, Degraded, Removed:
		return nil
	default:
		return ErrForbidden
	}
}

func canLeaveForPurge(state ChatState, requested bool) bool {
	return requested && state.isPresent()
}

func (s *shardState) canProbePurge(state State) bool {
	record := state.Record
	return canLeaveForPurge(record.State, record.PurgeRequested) &&
		s.leaves[leaveFlight{chatID: record.ChatID, epoch: state.MemberEpoch}] == 0
}

func (s *step) leaveForPurge() {
	s.effects = append(s.effects, LeaveChat{
		Source: LeavePurge, Membership: s.next.MembershipSnapshot(),
	})
}

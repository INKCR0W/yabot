package chats

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"

	"github.com/INKCR0W/yabot/internal/platform/dispatch"
	"github.com/INKCR0W/yabot/internal/platform/store"
	"github.com/INKCR0W/yabot/internal/tenant/erasure"
)

const eraseBatchRows = 500

type ClaimToken struct {
	userID      int64
	chatID      int64
	ownerID     int64
	mark        erasure.Mark
	memberEpoch uint64
}

// ClaimToken must be taken before verifying the user's creator status with Telegram.
func (c *Chats) ClaimToken(userID, chatID int64) (ClaimToken, error) {
	mark := c.erasure.Mark()
	snapshot, _ := c.State(chatID)
	if userID <= 0 {
		return ClaimToken{}, c.rejectClaim(chatID, userID, "user_mismatch")
	}
	if !c.erasure.Clean(userID, mark) {
		return ClaimToken{}, c.rejectClaim(chatID, userID, "erasure")
	}
	return ClaimToken{
		userID: userID, chatID: chatID, ownerID: snapshot.OwnerID,
		mark: mark, memberEpoch: snapshot.MemberEpoch,
	}, nil
}

func (c *Chats) invalidClaimReason(token ClaimToken, chatID, userID int64, current *State) string {
	ownerID := current.Record.OwnerID
	switch {
	case userID <= 0 || token.userID != userID:
		return "user_mismatch"
	case token.chatID != chatID:
		return "chat_mismatch"
	case token.memberEpoch != current.MemberEpoch:
		return "membership_changed"
	case !c.erasure.Clean(userID, token.mark):
		return "erasure"
	case ownerID != 0 && ownerID != token.ownerID && ownerID != userID:
		return "owner_changed"
	default:
		return ""
	}
}

// DeleteUser must be called between Begin(userID) and its end on the shared erasure gate.
func (c *Chats) DeleteUser(ctx context.Context, userID int64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if userID == 0 {
		return nil
	}
	err := c.eraseShardOwners(ctx, userID)
	if err == nil {
		err = c.eraseStoredOwner(ctx, userID)
	} else if ctx.Err() == nil {
		c.reportEraseFailure(err)
	}
	if canceled := ctx.Err(); canceled != nil && !errors.Is(err, canceled) {
		err = errors.Join(canceled, err)
	}
	if err == nil {
		return nil
	}
	return fmt.Errorf("erase chat user data: %w", err)
}

func (c *Chats) reportEraseFailure(err error) {
	var opErr *store.OpError
	if !errors.As(err, &opErr) && (errors.Is(err, store.ErrBusy) || errors.Is(err, store.ErrAborted) ||
		errors.Is(err, dispatch.ErrBusy) || errors.Is(err, ErrBusy)) {
		c.log.Info("chat user erasure is busy")
		c.count(`yabot_chats_erase_failures_total{reason="busy"}`)
		return
	}
	c.log.Error("chat user erasure failed", "operation", "erase_owner", "sqlite_code", sqliteErrorCode(err))
	c.count(`yabot_chats_erase_failures_total{reason="error"}`)
}

func (c *Chats) eraseShardOwners(ctx context.Context, userID int64) error {
	ctx, cancel := context.WithCancel(ctx)
	var mu sync.Mutex
	var clearing sync.WaitGroup
	defer func() {
		// RunOnAll can return before already-running shard tasks settle.
		mu.Lock()
		cancel()
		mu.Unlock()
		clearing.Wait()
	}()
	return c.dispatch.RunOnAll(ctx, func(_ context.Context, sh *dispatch.Shard, done func(error)) {
		mu.Lock()
		err := ctx.Err()
		if err == nil {
			clearing.Add(1)
		}
		mu.Unlock()
		if err != nil {
			done(err)
			return
		}
		defer clearing.Done()
		c.eraseShardOwner(c.local(sh), userID)
		done(nil)
	})
}

func (c *Chats) eraseShardOwner(local *shardState, userID int64) {
	// Preserve the erasure's version change when a pending decision replaces the current state.
	for _, pending := range local.pending {
		next := &pending.decision.Next
		erased := pending.entity.state.Record.OwnerID == userID
		if next.Record.OwnerID == userID {
			next.Record.OwnerID = 0
			next.Record.PurgeRequested = false
			erased = true
		}
		if erased {
			next.Version++
		}
	}
	// For a pending write, the recorded entity is also its rollback state.
	for _, entity := range local.records {
		if entity.state.Record.OwnerID == userID {
			entity.state.Record.OwnerID = 0
			entity.state.Record.PurgeRequested = false
			entity.state.Version++
			c.publish(entity)
		}
	}
}

func (c *Chats) eraseStoredOwner(ctx context.Context, userID int64) error {
	// The shard barrier puts every queued upsert carrying the old owner ahead of this sweep.
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		affected, err := c.eraseOwnerBatch(userID)
		if err != nil {
			c.reportEraseFailure(err)
			return err
		}
		if affected == 0 {
			return nil
		}
	}
}

func (c *Chats) eraseOwnerBatch(userID int64) (_ int64, err error) {
	defer func() {
		if recover() != nil {
			err = errors.New("chat owner erasure submission panicked")
		}
	}()
	settled := make(chan error, 1)
	var affected int64
	if err := c.store.Write(func(tx *sql.Tx) error {
		result, err := tx.Exec(`UPDATE chats SET owner_id = NULL, purge_requested = 0
			WHERE chat_id IN (SELECT chat_id FROM chats WHERE owner_id = ? LIMIT ?)`, userID, eraseBatchRows)
		if err != nil {
			return err
		}
		affected, err = result.RowsAffected()
		return err
	}, func(err error) { settled <- err }); err != nil {
		return 0, err
	}
	if err := <-settled; err != nil {
		return 0, err
	}
	return affected, nil
}

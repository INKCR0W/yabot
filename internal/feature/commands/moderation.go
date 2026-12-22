package commands

import (
	"context"
	"errors"
	"log/slog"

	"github.com/go-telegram/bot/models"

	"github.com/INKCR0W/yabot/internal/platform/store"
	"github.com/INKCR0W/yabot/internal/tenant/authz"
	"github.com/INKCR0W/yabot/internal/tenant/chats"
	"github.com/INKCR0W/yabot/internal/tenant/moderation"
	"github.com/INKCR0W/yabot/internal/tenant/peerlist"
)

type permission struct {
	chatID   int64
	userID   int64
	epoch    uint64
	operator bool
	access   string
	wasOwner bool
}

func (c *Commands) authorize(ctx context.Context, chatID, userID int64, epoch uint64) (permission, bool) {
	snapshot, ok := c.deps.Chats.State(chatID)
	if !ok || !usableChat(snapshot, epoch) || ctx.Err() != nil {
		return permission{}, false
	}
	basis := permission{chatID: chatID, userID: userID, epoch: epoch}
	if c.deps.Lists.Operator(chatID, userID) {
		basis.operator = true
		return basis, true
	}
	basis.access = c.settings.Get(chatID).Access
	basis.wasOwner = snapshot.OwnerID == userID
	switch basis.access {
	case accessOwner:
		// Avoids a Telegram lookup and an authorization-denied log for every ordinary member.
		if !basis.wasOwner {
			return permission{}, false
		}
		_, err := c.deps.Authz.Authorize(ctx, userID, chatID, feature, authz.Edit)
		return basis, err == nil && ctx.Err() == nil
	case accessAdmins:
		member, err := c.deps.Authz.Member(ctx, userID, chatID)
		return basis, err == nil && member.CanBan && ctx.Err() == nil
	default:
		return permission{}, false
	}
}

func usableChat(snapshot chats.ChatSnapshot, epoch uint64) bool {
	return snapshot.MemberEpoch == epoch && (snapshot.State == chats.Active || snapshot.State == chats.Degraded)
}

func (c *Commands) stillAllowed(basis permission) bool {
	snapshot, ok := c.deps.Chats.State(basis.chatID)
	if !ok || !usableChat(snapshot, basis.epoch) || !c.enabled(basis.chatID) {
		return false
	}
	if basis.operator {
		return c.deps.Lists.Operator(basis.chatID, basis.userID)
	}
	if basis.wasOwner && snapshot.OwnerID != basis.userID {
		return false
	}
	return basis.access != accessAdmins || c.settings.Get(basis.chatID).Access == accessAdmins
}

func (c *Commands) validTarget(targetID int64) bool {
	return targetID > 0 && targetID <= peerlist.MaxPeerID && targetID != c.deps.BotID
}

func (c *Commands) execBan(ctx context.Context, basis permission, chatType models.ChatType, targetID int64) commandResult {
	if !c.validTarget(targetID) {
		return resultUsage
	}
	outcome, err := c.deps.Moderation.Ban(ctx, basis.chatID, chatType, targetID, func() bool { return c.stillAllowed(basis) })
	switch {
	case err != nil:
		return c.writeFailure(ctx, basis, banCommand, err)
	case outcome == moderation.TargetAdmin:
		return resultTargetAdmin
	default:
		return commandResult("ban_" + string(outcome))
	}
}

func (c *Commands) execUnban(ctx context.Context, basis permission, targetID int64) commandResult {
	if !c.validTarget(targetID) {
		return resultUsage
	}
	if ctx.Err() != nil {
		return resultUnavailable
	}
	removed, err := c.deps.Lists.Remove(ctx, peerlist.Blacklist, basis.chatID, targetID, func() bool { return c.stillAllowed(basis) })
	if err != nil {
		return c.writeFailure(ctx, basis, unbanCommand, err)
	}
	if !removed {
		return resultNotListed
	}
	return resultUnbanRemoved
}

func (c *Commands) writeFailure(ctx context.Context, basis permission, name commandName, err error) commandResult {
	switch {
	case errors.Is(err, peerlist.ErrStale):
		return resultDenied
	case errors.Is(err, peerlist.ErrFull):
		return resultFull
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded),
		errors.Is(err, authz.ErrUnavailable), errors.Is(err, chats.ErrMembershipChanged):
		// A failed member lookup is already counted and logged.
		return resultUnavailable
	case errors.Is(err, store.ErrAborted), errors.Is(err, store.ErrFaulted):
		// The writer already reports batch failures and fault transitions.
		return resultUnavailable
	case errors.Is(err, store.ErrBusy), errors.Is(err, store.ErrClosed):
		c.log(ctx, slog.LevelInfo, "chat blacklist write not accepted", basis.chatID, name, "unavailable")
		return resultUnavailable
	default:
		c.log(ctx, slog.LevelError, "chat blacklist write failed", basis.chatID, name, "unavailable")
		return resultUnavailable
	}
}

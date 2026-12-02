package commands

import (
	"context"
	"errors"
	"log/slog"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"

	"github.com/INKCR0W/yabot/internal/platform/sender"
	"github.com/INKCR0W/yabot/internal/platform/store"
	"github.com/INKCR0W/yabot/internal/platform/telegram"
	"github.com/INKCR0W/yabot/internal/tenant/authz"
	"github.com/INKCR0W/yabot/internal/tenant/chats"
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
	if !ok || !usableChat(snapshot, basis.epoch) {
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

const maxPeerID = 1<<52 - 1

func (c *Commands) validTarget(targetID int64) bool {
	return targetID > 0 && targetID <= maxPeerID && targetID != c.deps.BotID
}

func (c *Commands) execBan(ctx context.Context, basis permission, chatType models.ChatType, targetID int64) commandResult {
	if !c.validTarget(targetID) {
		return resultUsage
	}
	if ctx.Err() != nil {
		return resultUnavailable
	}
	member, err := c.deps.Authz.Member(ctx, targetID, basis.chatID)
	if err != nil {
		return resultUnavailable
	}
	if member.Admin {
		return resultTargetAdmin
	}
	if ctx.Err() != nil {
		return resultUnavailable
	}
	err = c.deps.Lists.Add(ctx, peerlist.Blacklist, basis.chatID, targetID, func() bool { return c.stillAllowed(basis) })
	if err != nil {
		return c.writeFailure(ctx, basis, banCommand, err)
	}

	result := resultBanAbsent
	if member.Present {
		result = c.kick(ctx, basis.chatID, chatType, targetID)
	}
	c.recordListChange(ctx, basis, banCommand, targetID, result)
	return result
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
	c.recordListChange(ctx, basis, unbanCommand, targetID, resultUnbanRemoved)
	return resultUnbanRemoved
}

func (c *Commands) kick(ctx context.Context, chatID int64, chatType models.ChatType, targetID int64) commandResult {
	deadline, ok := c.outboundDeadline(ctx)
	if !ok {
		return resultBanNotRemoved
	}
	request := sender.Request{Class: sender.Interactive, ChatID: chatID, Deadline: deadline, NoRetry: true}
	if chatType == models.ChatTypeSupergroup {
		request.Method = "unbanChatMember"
		request.Do = func(ctx context.Context, b *bot.Bot) error {
			_, err := b.UnbanChatMember(ctx, &bot.UnbanChatMemberParams{ChatID: chatID, UserID: targetID})
			return telegram.SafeError(err, b.Token())
		}
	} else {
		request.Method = "banChatMember"
		request.Do = func(ctx context.Context, b *bot.Bot) error {
			_, err := b.BanChatMember(ctx, &bot.BanChatMemberParams{ChatID: chatID, UserID: targetID})
			return telegram.SafeError(err, b.Token())
		}
	}
	result := sender.Call(c.deps.Sender, request)
	switch result.Outcome.Class {
	case telegram.OK:
		return resultBanRemoved
	case telegram.Permission:
		return resultBanNoPermission
	case telegram.Done:
		if result.Outcome.Reason == telegram.UserMissing {
			return resultBanAbsent
		}
	}
	return resultBanNotRemoved
}

func (c *Commands) writeFailure(ctx context.Context, basis permission, name commandName, err error) commandResult {
	switch {
	case errors.Is(err, peerlist.ErrStale):
		return resultDenied
	case errors.Is(err, peerlist.ErrFull):
		return resultFull
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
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

func (c *Commands) recordListChange(ctx context.Context, basis permission, name commandName, targetID int64, result commandResult) {
	c.deps.Log.Log(ctx, slog.LevelInfo, "chat blacklist updated",
		"chat_id", basis.chatID, "command", string(name), "outcome", result.outcome(),
		"user_id", basis.userID, "target_id", targetID)
}

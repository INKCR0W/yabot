// Package moderation bans users for the group commands and the Mini App alike.
package moderation

import (
	"context"
	"errors"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"

	"github.com/INKCR0W/yabot/internal/platform/sender"
	"github.com/INKCR0W/yabot/internal/platform/telegram"
	"github.com/INKCR0W/yabot/internal/tenant/authz"
	"github.com/INKCR0W/yabot/internal/tenant/peerlist"
)

// Outcome tells what happened to the target. The target is blacklisted with every outcome except TargetAdmin.
type Outcome string

const (
	Removed      Outcome = "removed"
	Absent       Outcome = "absent"
	NotRemoved   Outcome = "not_removed"
	Unconfirmed  Outcome = "unconfirmed" // The removal may still have happened.
	NoPermission Outcome = "no_permission"
	TargetAdmin  Outcome = "target_admin"
)

// Removals share the send rate with messages, so a burst of bans can queue for about a minute.
const removeTimeout = 60 * time.Second

type Deps struct {
	Authz interface {
		Member(ctx context.Context, userID, chatID int64) (authz.Member, error)
	}
	Lists interface {
		Add(ctx context.Context, kind peerlist.Kind, chatID, peerID int64, valid func() bool) error
	}
	// DeclinePending declines the user's undecided application in the chat, if any. It must return promptly.
	DeclinePending func(chatID, userID int64)
	Chats          interface{ ReportMigrated(oldID, newID int64) }
	Sender         interface{ Enqueue(sender.Request) error }
	Now            func() time.Time // Defaults to time.Now.
}

type Moderation struct{ deps Deps }

func New(d Deps) (*Moderation, error) {
	if d.Authz == nil || d.Lists == nil || d.DeclinePending == nil || d.Chats == nil || d.Sender == nil {
		return nil, errors.New("moderation: missing required dependency")
	}
	if d.Now == nil {
		d.Now = time.Now
	}
	return &Moderation{deps: d}, nil
}

// Block blacklists the user in the chat and declines their undecided application. valid is checked as in peerlist's Add.
func (m *Moderation) Block(ctx context.Context, chatID, userID int64, valid func() bool) error {
	if err := m.deps.Lists.Add(ctx, peerlist.Blacklist, chatID, userID, valid); err != nil {
		return err
	}
	// Later applications already see the committed blacklist.
	m.deps.DeclinePending(chatID, userID)
	return nil
}

// Ban blocks the user and removes them from the chat. The caller authorizes the request and validates userID.
// An error means the user was not blacklisted by this call.
func (m *Moderation) Ban(ctx context.Context, chatID int64, chatType models.ChatType, userID int64, valid func() bool) (Outcome, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	member, err := m.deps.Authz.Member(ctx, userID, chatID)
	if err != nil {
		return "", err
	}
	if member.Admin {
		return TargetAdmin, nil
	}
	if err := m.Block(ctx, chatID, userID, valid); err != nil {
		return "", err
	}
	if !member.Present {
		return Absent, nil
	}
	return m.remove(ctx, chatID, chatType, userID), nil
}

func (m *Moderation) remove(ctx context.Context, chatID int64, chatType models.ChatType, userID int64) Outcome {
	if ctx.Err() != nil {
		return NotRemoved
	}
	deadline := m.deps.Now().Add(removeTimeout)
	if end, ok := ctx.Deadline(); ok && end.Before(deadline) {
		deadline = end
	}
	method, call := "banChatMember", func(ctx context.Context, b *bot.Bot) error {
		_, err := b.BanChatMember(ctx, &bot.BanChatMemberParams{ChatID: chatID, UserID: userID})
		return err
	}
	if chatType == models.ChatTypeSupergroup {
		// Unbanning a supergroup member removes them without leaving a ban behind.
		method, call = "unbanChatMember", func(ctx context.Context, b *bot.Bot) error {
			_, err := b.UnbanChatMember(ctx, &bot.UnbanChatMemberParams{ChatID: chatID, UserID: userID})
			return err
		}
	}
	result := sender.CallContext(ctx, m.deps.Sender, sender.Request{
		Class: sender.Interactive, ChatID: chatID, Method: method, Deadline: deadline, NoRetry: true,
		Do: func(ctx context.Context, b *bot.Bot) error {
			return telegram.SafeError(call(ctx, b), b.Token())
		},
	})
	switch result.Outcome.Class {
	case telegram.OK:
		return Removed
	case telegram.Permission:
		return NoPermission
	case telegram.Migrated:
		m.deps.Chats.ReportMigrated(chatID, result.Outcome.MigrateTo)
	case telegram.Done:
		if result.Outcome.Reason == telegram.UserMissing {
			return Absent
		}
	}
	// Once the wait is canceled the accepted request may still run.
	if result.Ambiguous || ctx.Err() != nil {
		return Unconfirmed
	}
	return NotRemoved
}

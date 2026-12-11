package authz

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"

	"github.com/INKCR0W/yabot/internal/platform/sender"
	"github.com/INKCR0W/yabot/internal/platform/telegram"
	"github.com/INKCR0W/yabot/internal/tenant/chats"
)

const memberCheckTimeout = 5 * time.Second

type Member struct{ Admin, CanBan, Present bool }

type checkKind string

const (
	ownerCheck  checkKind = "owner"
	memberCheck checkKind = "member"
)

type chatMemberData struct {
	member    Member
	creator   bool
	anonymous bool
}

type chatMemberCheck struct {
	data chatMemberData
	err  error
}

// ConfirmOwner submits an independent live check. Claim callers must obtain their claim token first.
func (z *Authz) ConfirmOwner(ctx context.Context, userID, chatID int64) (creator, anonymous bool, err error) {
	checked, err := z.checkChatMember(ctx, userID, chatID, ownerCheck)
	return checked.creator, checked.anonymous, err
}

// Member performs an independent live lookup. An unknown user is reported as absent.
func (z *Authz) Member(ctx context.Context, userID, chatID int64) (Member, error) {
	checked, err := z.checkChatMember(ctx, userID, chatID, memberCheck)
	return checked.member, err
}

func (z *Authz) checkChatMember(ctx context.Context, userID, chatID int64, kind checkKind) (chatMemberData, error) {
	var data chatMemberData
	done := make(chan chatMemberCheck, 1)
	err := z.deps.Sender.Enqueue(sender.Request{
		Class:    sender.Interactive,
		ChatID:   chatID,
		Method:   "getChatMember",
		Deadline: z.deps.Now().Add(memberCheckTimeout),
		Do: func(callCtx context.Context, b *bot.Bot) error {
			var err error
			data, err = fetchChatMember(callCtx, b, userID, chatID, kind)
			return err
		},
		Done: func(result sender.Result) {
			done <- z.finishChatMemberCheck(ctx, chatID, kind, data, result)
		},
	})
	if err != nil {
		outcome, level := rejectedCheck(err)
		z.observeCheckFailure(ctx, chatID, kind, outcome, level)
		if err := ctx.Err(); err != nil {
			return chatMemberData{}, err
		}
		return chatMemberData{}, ErrUnavailable
	}
	select {
	case checked := <-done:
		if ctx.Err() == nil {
			return checked.data, checked.err
		}
	case <-ctx.Done():
	}
	z.observeCheckFailure(ctx, chatID, kind, "canceled", slog.LevelInfo)
	return chatMemberData{}, ctx.Err()
}

func (z *Authz) finishChatMemberCheck(ctx context.Context, chatID int64, kind checkKind, data chatMemberData, result sender.Result) chatMemberCheck {
	migrated := false
	if result.Dropped == 0 {
		switch result.Outcome.Class {
		case telegram.OK:
			z.countCheck(kind, kind.successOutcome(data))
			return chatMemberCheck{data: data}
		case telegram.Done:
			if kind == memberCheck && result.Outcome.Reason == telegram.UserMissing {
				z.countCheck(kind, "absent")
				return chatMemberCheck{}
			}
		case telegram.Migrated:
			if result.Outcome.MigrateTo != 0 {
				z.deps.Reporter.ReportMigrated(chatID, result.Outcome.MigrateTo)
				migrated = true
			}
		}
	}
	outcome, level := confirmationFailure(result)
	z.observeCheckFailure(ctx, chatID, kind, outcome, level)
	if migrated {
		// Migration is permanent, so a retry cannot succeed.
		return chatMemberCheck{err: chats.ErrMembershipChanged}
	}
	return chatMemberCheck{err: ErrUnavailable}
}

func fetchChatMember(ctx context.Context, b *bot.Bot, userID, chatID int64, kind checkKind) (chatMemberData, error) {
	member, err := b.GetChatMember(ctx, &bot.GetChatMemberParams{ChatID: chatID, UserID: userID})
	if err != nil {
		return chatMemberData{}, telegram.SafeError(err, b.Token())
	}
	if member == nil {
		return chatMemberData{}, errors.New("getChatMember returned no member")
	}
	if member.Type == models.ChatMemberTypeOwner {
		return chatMemberData{
			member: Member{Admin: true, CanBan: true, Present: true}, creator: true, anonymous: member.Owner.IsAnonymous,
		}, nil
	}
	if kind == ownerCheck {
		return chatMemberData{}, nil
	}
	decoded, err := decodeNonCreator(member)
	return chatMemberData{member: decoded}, err
}

func decodeNonCreator(member *models.ChatMember) (Member, error) {
	switch member.Type {
	case models.ChatMemberTypeAdministrator:
		return Member{Admin: true, CanBan: member.Administrator.CanRestrictMembers, Present: true}, nil
	case models.ChatMemberTypeMember:
		return Member{Present: true}, nil
	case models.ChatMemberTypeRestricted:
		return Member{Present: member.Restricted.IsMember}, nil
	case models.ChatMemberTypeLeft, models.ChatMemberTypeBanned:
		return Member{}, nil
	default:
		return Member{}, errors.New("getChatMember returned unknown status")
	}
}

func rejectedCheck(err error) (string, slog.Level) {
	switch {
	case errors.Is(err, sender.ErrBusy):
		return "busy", slog.LevelInfo
	case errors.Is(err, sender.ErrWouldMiss):
		return "would_miss", slog.LevelInfo
	case errors.Is(err, sender.ErrClosed):
		return "shutdown", slog.LevelInfo
	default:
		return "enqueue_error", slog.LevelError
	}
}

func confirmationFailure(result sender.Result) (string, slog.Level) {
	if result.Dropped != 0 {
		return result.Dropped.String(), slog.LevelInfo
	}
	switch result.Outcome.Class {
	case telegram.Fatal:
		if result.Attempts > 0 {
			// The sender already logged the failed attempt at Error.
			return result.Outcome.Class.String(), slog.LevelInfo
		}
		return result.Outcome.Class.String(), slog.LevelError
	case telegram.Unknown, telegram.Unauthorized, telegram.Conflict:
		return result.Outcome.Class.String(), slog.LevelError
	case telegram.Done:
		if result.Outcome.Reason != telegram.ChatGone && result.Outcome.Reason != telegram.UserMissing {
			return telegram.Fatal.String(), slog.LevelError
		}
	case telegram.Migrated:
		if result.Outcome.MigrateTo == 0 {
			return telegram.Fatal.String(), slog.LevelError
		}
	}
	if result.Outcome.Reason != telegram.ReasonNone {
		return result.Outcome.Reason.String(), slog.LevelInfo
	}
	return result.Outcome.Class.String(), slog.LevelInfo
}

func (z *Authz) countCheck(kind checkKind, outcome string) {
	z.count(fmt.Sprintf(`yabot_authz_%s_checks_total{outcome=%q}`, kind, outcome))
}

func (kind checkKind) successOutcome(data chatMemberData) string {
	if kind == ownerCheck {
		if data.creator {
			return "creator"
		}
		return "not_creator"
	}
	if data.member.Admin {
		return "admin"
	}
	if data.member.Present {
		return "member"
	}
	return "absent"
}

// observeCheckFailure leaves the user out: for a member check it can be a command target.
func (z *Authz) observeCheckFailure(ctx context.Context, chatID int64, kind checkKind, outcome string, level slog.Level) {
	z.countCheck(kind, outcome)
	if z.deps.Log == nil {
		return
	}
	message := "ownership check failed"
	if kind == memberCheck {
		message = "member check failed"
	}
	z.deps.Log.Log(context.WithoutCancel(ctx), level, message, "chat_id", chatID, "outcome", outcome)
}

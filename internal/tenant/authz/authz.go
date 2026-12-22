package authz

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"time"

	"github.com/VictoriaMetrics/metrics"
	"github.com/go-telegram/bot/models"
	"golang.org/x/sync/singleflight"

	"github.com/INKCR0W/yabot/internal/platform/sender"
	"github.com/INKCR0W/yabot/internal/tenant/access"
	"github.com/INKCR0W/yabot/internal/tenant/chats"
)

type Op uint8

const (
	// View and Edit are for the owner only. Edit confirms the ownership with Telegram.
	View Op = iota + 1
	Edit
	// Read and Moderate are open to managers too, whose standing in the group is confirmed with Telegram every time.
	// For the owner they are the same as View and Edit.
	Read
	Moderate
)

const (
	ErrForbidden   authzError = "authz: forbidden"
	ErrBotNotAdmin authzError = "authz: bot is not an administrator"
	ErrUnavailable authzError = "authz: ownership check unavailable"
)

type authzError string

func (e authzError) Error() string { return string(e) }

// Grant.Public is true only for an Edit confirmed with is_anonymous=false.
// Grant.Basis is None for the owner.
// Grant.Chat is the snapshot used for the authorization decision, taken before the Telegram check.
type Grant struct {
	Public bool
	Basis  access.Basis
	Chat   chats.ChatSnapshot
}

// Manager reports whether the user is someone other than the owner.
func (g Grant) Manager() bool { return g.Basis != access.None }

type ChatRef = chats.ChatRef

type Deps struct {
	Chats interface {
		State(chatID int64) (chats.ChatSnapshot, bool)
		OwnedBy(userID int64) []ChatRef
	}
	// Managers holds who the owners let manage their groups. Without it only owners pass.
	Managers interface {
		Basis(chatID, userID int64) access.Basis
		ChatsOf(userID int64) []int64
	}
	// Reporter methods must be non-blocking.
	Reporter interface {
		ReportOwnerStale(chatID int64)
		ReportMigrated(oldID, newID int64)
	}
	Sender interface{ Enqueue(sender.Request) error }
	// Log runs on shard and sender goroutines, so its handler must return promptly.
	Log interface {
		Log(context.Context, slog.Level, string, ...any)
	}
	Metrics interface{ GetOrCreateCounter(string) *metrics.Counter }
	Now     func() time.Time
}

type Authz struct {
	deps  Deps
	edits singleflight.Group
}

func New(deps Deps) (*Authz, error) {
	if deps.Chats == nil || deps.Reporter == nil || deps.Sender == nil {
		return nil, errors.New("authz: chats, reporter and sender are required")
	}
	if deps.Now == nil {
		deps.Now = time.Now
	}
	return &Authz{deps: deps}, nil
}

// Authorize reserves group for future permission rules.
func (z *Authz) Authorize(ctx context.Context, userID, chatID int64, group string, op Op) (grant Grant, err error) {
	defer func() { z.observeDecision(ctx, userID, chatID, op, err) }()

	grant, err = z.known(userID, chatID, op)
	if err != nil {
		return Grant{}, err
	}
	switch {
	case grant.Manager():
		if err := z.confirmManager(ctx, userID, chatID, grant.Basis); err != nil {
			return Grant{}, err
		}
	case op == Edit || op == Moderate:
		if grant.Public, err = z.authorizeEdit(ctx, userID, chatID); err != nil {
			return Grant{}, err
		}
	}
	return grant, nil
}

// Recheck repeats the part of Authorize that needs no Telegram call, for use after a grant. Only the basis of that
// grant counts, because Telegram confirmed no other.
func (z *Authz) Recheck(ctx context.Context, userID, chatID int64, op Op, basis access.Basis) (Grant, error) {
	grant, err := z.known(userID, chatID, op)
	if err == nil && grant.Basis != basis {
		grant, err = Grant{}, ErrForbidden
	}
	z.observeDecision(ctx, userID, chatID, op, err)
	return grant, err
}

func (z *Authz) known(userID, chatID int64, op Op) (Grant, error) {
	snapshot, exists := z.deps.Chats.State(chatID)
	if !exists || snapshot.Type == models.ChatTypeChannel || userID == 0 || op < View || op > Moderate {
		return Grant{}, ErrForbidden
	}
	usable := snapshot.State == chats.Active || snapshot.State == chats.Degraded
	if snapshot.OwnerID == userID {
		switch {
		case usable:
			return Grant{Chat: snapshot}, nil
		case snapshot.State == chats.Onboarding:
			return Grant{}, ErrBotNotAdmin
		}
		return Grant{}, ErrForbidden
	}
	if usable && z.deps.Managers != nil && (op == Read || op == Moderate) {
		if basis := z.deps.Managers.Basis(chatID, userID); basis != access.None {
			return Grant{Basis: basis, Chat: snapshot}, nil
		}
	}
	return Grant{}, ErrForbidden
}

func (z *Authz) confirmManager(ctx context.Context, userID, chatID int64, basis access.Basis) error {
	member, err := z.Member(ctx, userID, chatID)
	switch {
	case err != nil:
		return err
	case basis == access.Listed && member.Present, basis == access.Admin && member.CanBan:
		return nil
	default:
		return ErrForbidden
	}
}

// SharedWith lists the usable groups of other owners that the user may manage, by ascending ID.
func (z *Authz) SharedWith(userID int64) []ChatRef {
	refs := []ChatRef{}
	if z.deps.Managers == nil {
		return refs
	}
	for _, chatID := range z.deps.Managers.ChatsOf(userID) {
		if grant, err := z.known(userID, chatID, Read); err == nil && grant.Manager() {
			chat := grant.Chat
			refs = append(refs, ChatRef{
				ID: chatID, Title: chat.Title, Type: chat.Type, State: chat.State, GuardAssigned: chat.GuardAssigned, OwnerID: chat.OwnerID,
			})
		}
	}
	return refs
}

func (z *Authz) ChatsOf(userID int64) []ChatRef {
	return z.deps.Chats.OwnedBy(userID)
}

func (z *Authz) authorizeEdit(ctx context.Context, userID, chatID int64) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	key := strconv.FormatInt(chatID, 10) + ":" + strconv.FormatInt(userID, 10)
	result := z.edits.DoChan(key, func() (any, error) {
		owner, err := z.checkChatMember(context.Background(), userID, chatID, ownerCheck)
		if err != nil {
			return nil, err
		}
		if !owner.creator {
			z.deps.Reporter.ReportOwnerStale(chatID)
			return nil, ErrForbidden
		}
		return !owner.anonymous, nil
	})
	select {
	case <-ctx.Done():
		return false, ctx.Err()
	case checked := <-result:
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if checked.Err != nil {
			return false, checked.Err
		}
		return checked.Val.(bool), nil
	}
}

func (z *Authz) observeDecision(ctx context.Context, userID, chatID int64, op Op, err error) {
	operation := "unknown"
	switch op {
	case View:
		operation = "view"
	case Edit:
		operation = "edit"
	case Read:
		operation = "read"
	case Moderate:
		operation = "moderate"
	}
	var outcome string
	switch err {
	case nil:
		outcome = "ok"
	case ErrForbidden:
		outcome = "forbidden"
	case ErrBotNotAdmin:
		outcome = "bot_not_admin"
	case ErrUnavailable:
		outcome = "unavailable"
	case chats.ErrMembershipChanged:
		outcome = "migrated"
	default:
		outcome = "canceled"
	}
	z.count(fmt.Sprintf(`yabot_authz_decisions_total{op=%q,outcome=%q}`, operation, outcome))
	if err != nil && err != ErrUnavailable && z.deps.Log != nil {
		z.deps.Log.Log(context.WithoutCancel(ctx), slog.LevelInfo, "authorization denied", "user_id", userID, "chat_id", chatID,
			"op", operation, "outcome", outcome)
	}
}

func (z *Authz) count(name string) {
	if z.deps.Metrics != nil {
		z.deps.Metrics.GetOrCreateCounter(name).Inc()
	}
}

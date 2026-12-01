package authz

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"time"

	"github.com/VictoriaMetrics/metrics"
	"golang.org/x/sync/singleflight"

	"github.com/INKCR0W/yabot/internal/platform/sender"
	"github.com/INKCR0W/yabot/internal/tenant/chats"
)

type Op uint8

const (
	View Op = iota + 1
	Edit
)

const (
	ErrForbidden   authzError = "authz: forbidden"
	ErrBotNotAdmin authzError = "authz: bot is not an administrator"
	ErrUnavailable authzError = "authz: ownership check unavailable"
)

type authzError string

func (e authzError) Error() string { return string(e) }

// Grant.Public is true only for an Edit confirmed with is_anonymous=false.
// Grant.Chat is the snapshot used for the authorization decision.
type Grant struct {
	Public bool
	Chat   chats.ChatSnapshot
}

type ChatRef = chats.ChatRef

type Deps struct {
	Chats interface {
		State(chatID int64) (chats.ChatSnapshot, bool)
		OwnedBy(userID int64) []ChatRef
	}
	// Reporter methods must be non-blocking.
	Reporter interface {
		ReportOwnerStale(chatID int64)
		ReportMigrated(oldID, newID int64)
	}
	Sender interface{ Enqueue(sender.Request) error }
	Log    interface {
		// Enabled runs on the caller's path and must be non-blocking.
		Enabled(context.Context, slog.Level) bool
		Log(context.Context, slog.Level, string, ...any)
	}
	Metrics interface{ GetOrCreateCounter(string) *metrics.Counter }
	Now     func() time.Time
}

type Authz struct {
	deps  Deps
	edits singleflight.Group
	logs  logQueue
}

func New(deps Deps) (*Authz, error) {
	if deps.Chats == nil || deps.Reporter == nil || deps.Sender == nil {
		return nil, errors.New("authz: chats, reporter and sender are required")
	}
	if deps.Now == nil {
		deps.Now = time.Now
	}
	z := &Authz{deps: deps}
	if deps.Log != nil {
		z.logs.pending = make(chan logEntry, logQueueCapacity)
	}
	return z, nil
}

// Authorize reserves group for future permission rules.
func (z *Authz) Authorize(ctx context.Context, userID, chatID int64, group string, op Op) (grant Grant, err error) {
	defer func() { z.observeDecision(ctx, userID, chatID, op, err) }()

	snapshot, exists := z.deps.Chats.State(chatID)
	if !exists || snapshot.OwnerID == 0 || snapshot.OwnerID != userID {
		return Grant{}, ErrForbidden
	}
	switch snapshot.State {
	case chats.Onboarding:
		return Grant{}, ErrBotNotAdmin
	case chats.Active, chats.Degraded:
	default:
		return Grant{}, ErrForbidden
	}
	switch op {
	case View:
		return Grant{Chat: snapshot}, nil
	case Edit:
		public, err := z.authorizeEdit(ctx, userID, chatID)
		if err != nil {
			return Grant{}, err
		}
		return Grant{Public: public, Chat: snapshot}, nil
	default:
		return Grant{}, ErrForbidden
	}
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
		logCtx := context.Background()
		done, err := z.submitOwnerCheck(logCtx, userID, chatID)
		if err != nil {
			z.observeOwnerCheck(logCtx, userID, chatID, rejectedOwnerCheck(err))
			return nil, ErrUnavailable
		}
		owner, err := (<-done).result()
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
	default:
		outcome = "canceled"
	}
	z.count(fmt.Sprintf(`yabot_authz_decisions_total{op=%q,outcome=%q}`, operation, outcome))
	if err != nil && err != ErrUnavailable {
		z.queueLog(ctx, slog.LevelInfo, "authorization denied", "user_id", userID, "chat_id", chatID,
			"op", operation, "outcome", outcome)
	}
}

func (z *Authz) count(name string) {
	if z.deps.Metrics != nil {
		z.deps.Metrics.GetOrCreateCounter(name).Inc()
	}
}

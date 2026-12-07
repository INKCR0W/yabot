package peerlist

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"

	"github.com/INKCR0W/yabot/internal/platform/sender"
	"github.com/INKCR0W/yabot/internal/platform/telegram"
)

// NameTimeout bounds all live name lookups of one request.
const NameTimeout = 5 * time.Second

// PeerName is looked up live for display only; it must never be stored or logged.
type PeerName struct {
	Name     string
	Username string
}

func UserName(user *models.User) PeerName {
	if user == nil {
		return PeerName{}
	}
	return PeerName{Name: strings.TrimSpace(user.FirstName + " " + user.LastName), Username: user.Username}
}

// ChatName uses the title for groups and channels.
func ChatName(chat *models.ChatFullInfo) PeerName {
	if chat.Type != models.ChatTypePrivate {
		return PeerName{Name: chat.Title, Username: chat.Username}
	}
	return PeerName{Name: strings.TrimSpace(chat.FirstName + " " + chat.LastName), Username: chat.Username}
}

func memberUser(member *models.ChatMember) *models.User {
	switch member.Type {
	case models.ChatMemberTypeOwner:
		return member.Owner.User
	case models.ChatMemberTypeAdministrator:
		return &member.Administrator.User
	case models.ChatMemberTypeMember:
		return member.Member.User
	case models.ChatMemberTypeRestricted:
		return member.Restricted.User
	case models.ChatMemberTypeLeft:
		return member.Left.User
	case models.ChatMemberTypeBanned:
		return member.Banned.User
	default:
		return nil
	}
}

// NameLookup is a single Bot API call that yields a name.
type NameLookup struct {
	ChatID int64
	Method string
	Fetch  func(context.Context, *bot.Bot) (PeerName, error)
}

// MemberLookup reads the user's name through getChatMember in the given chat.
func MemberLookup(chatID, userID int64) NameLookup {
	return NameLookup{ChatID: chatID, Method: "getChatMember", Fetch: func(ctx context.Context, b *bot.Bot) (PeerName, error) {
		member, err := b.GetChatMember(ctx, &bot.GetChatMemberParams{ChatID: chatID, UserID: userID})
		if err != nil {
			return PeerName{}, err
		}
		if member == nil {
			return PeerName{}, errors.New("getChatMember returned no member")
		}
		return UserName(memberUser(member)), nil
	}}
}

type NameResult struct {
	PeerName
	// Result is zero when the lookup did not finish before the deadline.
	Result sender.Result
}

func (r NameResult) Found() bool {
	return r.Result.Dropped == 0 && r.Result.Outcome.Class == telegram.OK
}

// Missing reports that Telegram answered that the user or chat does not exist. A deactivated account counts as
// missing because a retry cannot succeed.
func (r NameResult) Missing() bool {
	outcome := r.Result.Outcome
	return r.Result.Dropped == 0 && (outcome.Class == telegram.Forbidden || outcome.Class == telegram.Done &&
		(outcome.Reason == telegram.UserMissing || outcome.Reason == telegram.ChatGone))
}

// LookupNames submits the lookups in order as Interactive requests without retries that share one deadline
// NameTimeout from the call. It returns when every accepted lookup has finished, at that deadline, or as soon as ctx
// ends. Results keep the order of lookups; only found results carry a name, and a lookup that was rejected, failed
// or had not finished when it returned has an empty name.
func LookupNames(ctx context.Context, q interface{ Enqueue(sender.Request) error }, lookups []NameLookup) []NameResult {
	results := make([]NameResult, len(lookups))
	type finished struct {
		index  int
		result NameResult
	}
	done := make(chan finished, len(lookups))
	deadline := time.Now().Add(NameTimeout)
	pending := 0
	for i, lookup := range lookups {
		var name PeerName
		// Enqueue counts its own rejections; a rejected lookup simply stays empty.
		if err := q.Enqueue(sender.Request{
			Class: sender.Interactive, ChatID: lookup.ChatID, Method: lookup.Method, Deadline: deadline, NoRetry: true,
			Do: func(ctx context.Context, b *bot.Bot) error {
				var err error
				name, err = lookup.Fetch(ctx, b)
				if err != nil {
					return telegram.SafeError(err, b.Token())
				}
				return nil
			},
			Done: func(result sender.Result) {
				found := NameResult{Result: result}
				if found.Found() {
					found.PeerName = name
				}
				done <- finished{i, found}
			},
		}); err == nil {
			pending++
		}
	}
	// The sender drops a queued request only when it next schedules, which can be after the deadline.
	wait, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	for ; pending > 0; pending-- {
		select {
		case f := <-done:
			results[f.index] = f.result
		case <-wait.Done():
			return results
		}
	}
	return results
}

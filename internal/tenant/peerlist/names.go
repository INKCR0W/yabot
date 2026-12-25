package peerlist

import (
	"context"
	"errors"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"

	"github.com/a0love/yabot/internal/platform/sender"
	"github.com/a0love/yabot/internal/platform/telegram"
)

// NameTimeout bounds all live name lookups of one request.
const NameTimeout = 5 * time.Second

// MaxNameIDs bounds the IDs of one name request.
const MaxNameIDs = 20

// PeerName must never be logged. A name looked up from Telegram must not be stored.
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

// MemberUser is the user a chat member entry describes, or nil for an unknown status.
func MemberUser(member *models.ChatMember) *models.User {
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
		return UserName(MemberUser(member)), nil
	}}
}

type NamedPeer struct {
	ID       int64  `json:"id"`
	Name     string `json:"name"`
	Username string `json:"username"`
}

// OrderedNames fills ids in request order. Results must correspond to known in lookup order.
func OrderedNames(ids, known []int64, results []NameResult) []NamedPeer {
	names := make([]NamedPeer, len(ids))
	for i, id := range ids {
		names[i].ID = id
		if at := slices.Index(known, id); at >= 0 {
			names[i].Name, names[i].Username = results[at].Name, results[at].Username
		}
	}
	return names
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

type queue interface{ Enqueue(sender.Request) error }

// LookupNames submits the lookups in order as Background requests without retries that share one deadline
// NameTimeout from the call, so list names use the Background worker share rather than the one live ownership
// checks use.
// It returns when every accepted lookup has finished, at that deadline, or as soon as ctx ends. Results keep the
// order of lookups; only found results carry a name, and a lookup that was rejected, failed or had not finished
// when it returned has an empty name.
func LookupNames(ctx context.Context, q queue, lookups []NameLookup) []NameResult {
	return lookupNames(ctx, q, sender.Background, lookups)
}

// PreviewName is LookupNames for the single lookup a user waits on before adding a peer, sent as an Interactive
// request like other answers to a user action.
func PreviewName(ctx context.Context, q queue, lookup NameLookup) NameResult {
	return lookupNames(ctx, q, sender.Interactive, []NameLookup{lookup})[0]
}

func lookupNames(ctx context.Context, q queue, class sender.Class, lookups []NameLookup) []NameResult {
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
			Class: class, ChatID: lookup.ChatID, Method: lookup.Method, Deadline: deadline, NoRetry: true,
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

// LookupChat returns what Telegram tells about a user or a public channel, or nil if it does not answer within NameTimeout.
func LookupChat(ctx context.Context, q queue, class sender.Class, id int64) *models.ChatFullInfo {
	ctx, cancel := context.WithTimeout(ctx, NameTimeout)
	defer cancel()
	deadline, _ := ctx.Deadline()
	var info *models.ChatFullInfo
	result := sender.CallContext(ctx, q, sender.Request{
		// The user or channel, not the group, is what a 429 pauses.
		Class: class, ChatID: id, Method: "getChat", Deadline: deadline, NoRetry: true,
		Do: func(ctx context.Context, b *bot.Bot) error {
			var err error
			info, err = b.GetChat(ctx, &bot.GetChatParams{ChatID: id})
			return telegram.SafeError(err, b.Token())
		},
	})
	if result.Outcome.Class != telegram.OK {
		return nil
	}
	return info
}

// ParseNameIDs reads the ids query parameter: 1 to MaxNameIDs distinct peer user IDs separated by commas.
func ParseNameIDs(rawQuery string) ([]int64, bool) {
	query, err := url.ParseQuery(rawQuery)
	if err != nil || len(query["ids"]) != 1 {
		return nil, false
	}
	fields := strings.Split(query.Get("ids"), ",")
	if len(fields) > MaxNameIDs {
		return nil, false
	}
	ids := make([]int64, 0, len(fields))
	for _, field := range fields {
		id, err := strconv.ParseInt(field, 10, 64)
		if err != nil || id <= 0 || id > MaxPeerID || slices.Contains(ids, id) {
			return nil, false
		}
		ids = append(ids, id)
	}
	return ids, true
}

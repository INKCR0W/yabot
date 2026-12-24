package console

import (
	"context"
	"encoding/base64"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"

	"github.com/INKCR0W/yabot/internal/platform/sender"
	"github.com/INKCR0W/yabot/internal/platform/telegram"
	"github.com/INKCR0W/yabot/internal/tenant/authz"
	"github.com/INKCR0W/yabot/internal/tenant/contract"
	"github.com/INKCR0W/yabot/internal/tenant/peerlist"
)

// applicantProfile is looked up live for display only; it must never be stored or logged.
type applicantProfile struct {
	FirstName    string        `json:"first_name,omitempty"`
	LastName     string        `json:"last_name,omitempty"`
	Usernames    []string      `json:"usernames,omitempty"`
	IsPremium    bool          `json:"is_premium,omitempty"`
	Language     string        `json:"language,omitempty"`
	Status       string        `json:"status,omitempty"`
	Until        int64         `json:"until,omitempty"`
	Title        string        `json:"title,omitempty"`
	Bio          string        `json:"bio,omitempty"`
	Birthdate    *birthdate    `json:"birthdate,omitempty"`
	PersonalChat *personalChat `json:"personal_chat,omitempty"`
	Rating       *int          `json:"rating,omitempty"`
	DC           int           `json:"dc,omitempty"`
}

type birthdate struct {
	Day   int `json:"day"`
	Month int `json:"month"`
	Year  int `json:"year,omitempty"`
}

type personalChat struct {
	Title    string `json:"title"`
	Username string `json:"username,omitempty"`
}

type applicantDetail struct {
	ID            int64              `json:"id"`
	Applications  []applicationEntry `json:"applications"`
	RetentionDays int                `json:"retention_days"`
	Blacklisted   bool               `json:"blacklisted"`
	Profile       *applicantProfile  `json:"profile"`
}

// readApplicant answers only for users with an application in this chat, so the endpoint cannot be used to read
// the profile of an arbitrary user. A valid ID without one gets 404 without a Telegram call.
func (c *Console) readApplicant(r *http.Request, chatID int64, _ authz.Grant) (viewResponse, error) {
	userID, err := strconv.ParseInt(r.PathValue("user_id"), 10, 64)
	if err != nil || userID <= 0 || userID > peerlist.MaxPeerID {
		return nil, errBadRequest
	}
	history, err := c.deps.Applications.ApplicantHistory(r.Context(), chatID, userID)
	if err != nil {
		return nil, err
	}
	if len(history) == 0 {
		return nil, errPeerNotFound
	}
	detail := applicantDetail{ID: userID, Applications: make([]applicationEntry, len(history)),
		RetentionDays: c.deps.Applications.RetentionDays(chatID)}
	for i, entry := range history {
		detail.Applications[i] = toApplicationEntry(entry)
	}
	member, info, memberResult := lookupApplicant(r.Context(), c.deps.Sender, chatID, userID)
	c.reportMigration(chatID, []peerlist.NameResult{{Result: memberResult}})
	detail.Profile = buildProfile(member, info)
	detail.Blacklisted = c.deps.Lists.Listed(peerlist.Blacklist, chatID, userID)
	return func(authz.Grant) any { return detail }, nil
}

// lookupApplicant runs getChatMember in the chat and getChat for the user concurrently as Interactive requests
// without retries, sharing one deadline. A lookup that failed or had not finished in time yields nil; the
// membership result is returned for migration reports and is zero when that lookup did not finish.
func lookupApplicant(ctx context.Context, q interface{ Enqueue(sender.Request) error }, chatID, userID int64) (
	member *models.ChatMember, info *models.ChatFullInfo, memberResult sender.Result) {
	type finished struct {
		method string
		result sender.Result
	}
	// Buffered so a Done that runs after this returns never blocks a sender goroutine.
	done := make(chan finished, 2)
	deadline := time.Now().Add(peerlist.NameTimeout)
	// Each fetch writes only its own variable, which is read after its Done arrives.
	var gotMember *models.ChatMember
	var gotInfo *models.ChatFullInfo
	// Each lookup is scoped to the chat it asks Telegram about, so a 429 on the user's profile does not pause the group.
	type fetch struct {
		chatID int64
		do     func(context.Context, *bot.Bot) error
	}
	fetches := map[string]fetch{
		"getChatMember": {chatID, func(ctx context.Context, b *bot.Bot) (err error) {
			gotMember, err = b.GetChatMember(ctx, &bot.GetChatMemberParams{ChatID: chatID, UserID: userID})
			return err
		}},
		"getChat": {userID, func(ctx context.Context, b *bot.Bot) (err error) {
			gotInfo, err = b.GetChat(ctx, &bot.GetChatParams{ChatID: userID})
			return err
		}},
	}
	pending := 0
	for method, lookup := range fetches {
		// A rejected lookup simply stays empty.
		if q.Enqueue(sender.Request{
			Class: sender.Interactive, ChatID: lookup.chatID, Method: method, Deadline: deadline, NoRetry: true,
			Do: func(ctx context.Context, b *bot.Bot) error {
				return telegram.SafeError(lookup.do(ctx, b), b.Token())
			},
			Done: func(result sender.Result) { done <- finished{method, result} },
		}) == nil {
			pending++
		}
	}
	keep := func(f finished) {
		found := peerlist.NameResult{Result: f.result}.Found()
		switch {
		case f.method == "getChatMember":
			memberResult = f.result
			if found {
				member = gotMember
			}
		case found:
			info = gotInfo
		}
	}
	// The sender drops a queued request only when it next schedules, which can be after the deadline.
	wait, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	for ; pending > 0; pending-- {
		select {
		case f := <-done:
			keep(f)
		case <-wait.Done():
			// select may pick the deadline over a result that has already arrived; keep those too.
			for ; pending > 0; pending-- {
				select {
				case f := <-done:
					keep(f)
				default:
					return member, info, memberResult
				}
			}
		}
	}
	return member, info, memberResult
}

// buildProfile prefers getChat for names, which also lists every active username; the membership lookup adds the
// status in the chat and the fields only User objects carry. It is nil when neither lookup succeeded.
func buildProfile(member *models.ChatMember, info *models.ChatFullInfo) *applicantProfile {
	if member == nil && info == nil {
		return nil
	}
	var p applicantProfile
	if member != nil {
		if user := peerlist.MemberUser(member); user != nil {
			p.FirstName, p.LastName = user.FirstName, user.LastName
			if user.Username != "" {
				p.Usernames = []string{user.Username}
			}
			p.IsPremium, p.Language = user.IsPremium, user.LanguageCode
		}
		p.Status, p.Until, p.Title = memberStatus(member)
	}
	if info != nil && info.Type == models.ChatTypePrivate {
		p.FirstName, p.LastName = info.FirstName, info.LastName
		switch {
		case len(info.ActiveUsernames) > 0:
			p.Usernames = info.ActiveUsernames
		case info.Username != "":
			p.Usernames = []string{info.Username}
		}
		p.Bio = info.Bio
		if b := info.Birthdate; b.Day > 0 && b.Month > 0 {
			p.Birthdate = &birthdate{Day: b.Day, Month: b.Month, Year: b.Year}
		}
		if pc := info.PersonalChat; pc != nil && pc.Title != "" {
			p.PersonalChat = &personalChat{Title: pc.Title, Username: pc.Username}
		}
		if info.Rating != nil {
			level := info.Rating.Level
			p.Rating = &level
		}
		if info.Photo != nil {
			p.DC = fileDC(info.Photo.BigFileID)
		}
	}
	return &p
}

// memberStatus reports a restricted user who is not in the chat as left, since that is what an owner asks about.
// until is in Unix milliseconds and zero when the status does not expire.
func memberStatus(m *models.ChatMember) (status string, until int64, title string) {
	seconds := 0
	switch m.Type {
	case models.ChatMemberTypeAdministrator:
		title = m.Administrator.CustomTitle
	case models.ChatMemberTypeRestricted:
		if !m.Restricted.IsMember {
			return string(models.ChatMemberTypeLeft), 0, ""
		}
		seconds = m.Restricted.UntilDate
	case models.ChatMemberTypeBanned:
		seconds = m.Banned.UntilDate
	case models.ChatMemberTypeOwner, models.ChatMemberTypeMember, models.ChatMemberTypeLeft:
	default:
		return "", 0, ""
	}
	if seconds > 0 {
		until = int64(seconds) * 1000
	}
	return string(m.Type), until, title
}

// maxDC is the highest production data center; a decoded value outside 1..maxDC is not reported.
const maxDC = 5

// fileDC infers the data center that stores a file from its Bot API file_id: URL-safe base64 of a payload whose
// zero bytes are run-length encoded, starting with a little-endian type and then the data center. The format is
// not documented, so only that header is decoded; one that is too short or names no known data center yields 0.
func fileDC(fileID string) int {
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(fileID, "="))
	if err != nil {
		return 0
	}
	var head [8]byte
	n := 0
	for i := 0; i < len(raw) && n < len(head); i++ {
		if raw[i] != 0 {
			head[n] = raw[i]
			n++
			continue
		}
		if i++; i == len(raw) {
			return 0
		}
		for zeros := int(raw[i]); zeros > 0 && n < len(head); zeros-- {
			n++
		}
	}
	if n < len(head) {
		return 0
	}
	dc := int(head[4]) | int(head[5])<<8 | int(head[6])<<16 | int(head[7])<<24
	if dc < 1 || dc > maxDC {
		return 0
	}
	return dc
}

func toApplicationEntry(entry contract.Application) applicationEntry {
	return applicationEntry{
		ID: entry.UserID, Name: entry.Name, Username: entry.Username, Status: entry.Status, Reason: entry.Reason, RequestedAt: entry.RequestedAt.UnixMilli(),
		Mode: entry.Mode, ClientError: entry.ClientError,
	}
}

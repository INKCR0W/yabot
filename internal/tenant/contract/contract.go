package contract

import (
	"context"
	"errors"
	"time"
)

var ErrAborted = errors.New("chat purge aborted")

// ErrInvalidCursor reports a malformed cursor of a record list.
var ErrInvalidCursor = errors.New("invalid record list cursor")

type Summarizer interface {
	Summary(ctx context.Context, chatID int64, lang string) (Summary, bool)
}

type Summary struct {
	Feature string
	Title   string
	Lines   []string
}

type UserEraser interface {
	// A nil return means the changes have committed.
	// Queued batches and started cleanup must settle before return, even on error or cancellation.
	DeleteUser(ctx context.Context, userID int64) error
}

type ChatPurger interface {
	// Calls valid before each batch and aborts if it is false, with errors.Is(err, ErrAborted) reporting true.
	// A nil return means the deletions have committed.
	PurgeChat(ctx context.Context, chatID int64, valid func() bool) error
}

type StatsReader interface {
	// WeeklyStats covers the given chats, oldest day first, ending today in the configured time zone.
	WeeklyStats(ctx context.Context, chatIDs []int64) (Stats, error)
	// Blocked returns the all-time and current-day decline counts for one chat.
	Blocked(ctx context.Context, chatID int64) (total, today int64, err error)
	// Verifying returns how many applicants of the chat are being verified now.
	Verifying(chatID int64) int
}

type Stats struct {
	Days [7]DailyStats `json:"days"`
}

type DailyStats struct {
	Date     string `json:"date"`
	Approved int64  `json:"approved"`
	Declined int64  `json:"declined"`
	Queued   int64  `json:"queued"`
}

// ApplicationFilter selects applications by outcome; the zero value selects all of them.
type ApplicationFilter string

const (
	ApprovedApplications ApplicationFilter = "approved"
	DeclinedApplications ApplicationFilter = "declined"
	MissedApplications   ApplicationFilter = "missed"
	OtherApplications    ApplicationFilter = "other" // None of the above, active ones included.
)

// Reasons that replace the guard reason timeout when it is known whether the applicant opened the verification page.
const (
	TimeoutUnopened = "timeout_unopened"
	TimeoutOpened   = "timeout_opened"
)

type ApplicationQuery struct {
	Filter ApplicationFilter
	// Search matches part of the name or username at the time of the request, ignoring ASCII case, or the whole
	// user ID. A username may start with @. Blank selects all.
	Search string
	Before string
	// Limit must be positive and bounds only the closed applications; the first page also holds every selected active one.
	Limit int
}

type ApplicationLog interface {
	// Applications returns active applications first (only when Before is empty), then closed ones
	// newest first by receive time; next is empty when there are no more.
	Applications(ctx context.Context, chatID int64, query ApplicationQuery) (entries []Application, next string, err error)
	// RetentionDays is the chat's history retention setting.
	RetentionDays(chatID int64) int
	// Applicants returns, in no particular order, those of userIDs with an active application or a kept history
	// record in the chat. userIDs must be distinct and few, such as one page of names.
	Applicants(ctx context.Context, chatID int64, userIDs []int64) ([]int64, error)
	// ApplicantHistory returns the user's applications in the chat in the order of Applications: the active one
	// first, then closed ones newest first, at most a bounded number. It is empty when the user has none.
	ApplicantHistory(ctx context.Context, chatID, userID int64) ([]Application, error)
}

type Application struct {
	UserID int64
	// Name and Username are those at the time of the request; both are empty in records older than their storage.
	Name, Username string
	// Status is verifying, approved, declined, queued, missed, superseded, expired, withdrawn or failed.
	Status string
	// Reason is the guard reason, TimeoutUnopened, TimeoutOpened, or chat_closed, bot_lost_rights or error when Status is failed; it may be empty.
	Reason      string
	RequestedAt time.Time
	// Mode is the channel the application was handled through: query or private. Status holds the outcome.
	Mode string
	// ClientError is the code the verification page reported when it gave up: unsupported, load_error, script_timeout,
	// widget_timeout, not_in_telegram, a 6-digit Turnstile code or other. It may be set with any Reason and is empty without a report.
	ClientError string
}

// AdRetentionDays is how long ad records are kept.
const AdRetentionDays = 7

type AdQuery struct {
	// Kind is ad, adult or unsure; empty selects all.
	Kind string
	// The rest works like in ApplicationQuery.
	Search string
	Before string
	Limit  int
}

type AdLog interface {
	// AdRecords returns the newest records first; next is empty when there are no more.
	AdRecords(ctx context.Context, chatID int64, query AdQuery) (records []AdRecord, next string, err error)
	// AdRecord returns false when the chat has no record with this ID.
	AdRecord(ctx context.Context, chatID, id int64) (AdRecord, bool, error)
	// AdsFrom returns the newest records of one sender.
	AdsFrom(ctx context.Context, chatID, userID int64) ([]AdRecord, error)
	// HandleAd does the action and returns the updated record, or ErrNoAdRecord or ErrAdTooOld. For BanAdSender it also
	// returns the moderation.Outcome. valid is checked as in peerlist's Add. handler returns the new HandledBy; it runs in
	// the update, so the returned record still has the old one. ctx must have a deadline.
	HandleAd(ctx context.Context, chatID, id int64, action AdAction, valid func() bool, handler func() int64) (
		r AdRecord, banOutcome string, err error)
	// AdsToday counts the records of messages sent on the current day in the configured time zone.
	AdsToday(ctx context.Context, chatID int64) (int64, error)
}

// AdAction is what someone chose to do about a record.
type AdAction string

const (
	DeleteAd    AdAction = "delete"
	BanAdSender AdAction = "ban"     // Also deletes the message, if that is still possible.
	DismissAd   AdAction = "dismiss" // The message was no advertisement: the sender is unblocked and no longer checked.
)

var (
	ErrNoAdRecord = errors.New("no such ad record")
	// ErrAdTooOld means that Telegram no longer lets bots delete the message.
	ErrAdTooOld = errors.New("message is too old to be deleted")
)

// AdRecord is a message that was not found to be normal.
type AdRecord struct {
	ID, UserID     int64
	MessageID      int
	Name, Username string // When the message was sent.
	// Content is text, sticker or contact. Text is then the message, the title of the sticker set or the name of the contact.
	Content, Text string
	SentAt        time.Time
	// Kind is ad, adult or unsure.
	Kind string
	// Part is what it was found in: text, name, bio or channel.
	Part string
	// Source is model or review, whichever gave the final verdict.
	Source string
	// Message is kept, deleted or failed; Member is none, banned or failed.
	Message, Member string
	// IsDismissed means that someone marked the record as a mistake.
	IsDismissed bool
	// HandledBy is the last person who chose an action, or 0 when nobody did or they deleted their data since.
	HandledBy int64
}

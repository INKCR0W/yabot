package guard

import (
	"crypto/sha256"
	"database/sql/driver"
	"errors"
	"time"

	"github.com/INKCR0W/yabot/internal/platform/dispatch"
)

type State string

const (
	StatePresenting State = "presenting"
	StatePresented  State = "presented"
	StateVerifying  State = "verifying"
	StateDeciding   State = "deciding"
	StateClosed     State = "closed"
)

type Decision string

const (
	DecisionApprove Decision = "approve"
	DecisionDecline Decision = "decline"
	DecisionQueue   Decision = "queue"
)

type Result string

const (
	ResultApproved      Result = "approved"
	ResultDeclined      Result = "declined"
	ResultQueued        Result = "queued"
	ResultExpired       Result = "expired"
	ResultMissed        Result = "missed"
	ResultWithdrawn     Result = "withdrawn"
	ResultSuperseded    Result = "superseded"
	ResultChatClosed    Result = "chat_closed"
	ResultBotLostRights Result = "bot_lost_rights"
	ResultError         Result = "error"
)

type Reason string

const (
	ReasonVerified          Reason = "verified"
	ReasonBlacklisted       Reason = "blacklisted"
	ReasonDegraded          Reason = "degraded"
	ReasonDisabled          Reason = "disabled"
	ReasonRaid              Reason = "raid"
	ReasonChatLimit         Reason = "chat_limit"
	ReasonVerifyFailed      Reason = "verify_failed"
	ReasonAttemptsExhausted Reason = "attempts_exhausted"
	ReasonVerifierError     Reason = "verifier_error"
	ReasonClientFailed      Reason = "client_failed"
	ReasonTimeout           Reason = "timeout"
	ReasonCooldown          Reason = "cooldown"
	ReasonAdminHandled      Reason = "admin_handled"
	ReasonAdName            Reason = "ad_name" // The name or the bio is an advertisement.
	ReasonAdBio             Reason = "ad_bio"
)

// Mode is how the applicant is reached: Telegram's join request query, or a private message
// for requests that arrive without one.
type Mode uint8

const (
	ModeQuery Mode = iota
	ModePrivate
)

func (m Mode) String() string {
	if m == ModePrivate {
		return "private"
	}
	return "query"
}

func (m Mode) Value() (driver.Value, error) { return m.String(), nil }

func (m *Mode) Scan(src any) error {
	var text string
	switch v := src.(type) {
	case string:
		text = v
	case []byte:
		text = string(v)
	}
	switch text {
	case "query":
		*m = ModeQuery
	case "private":
		*m = ModePrivate
	default:
		return errors.New("invalid guard mode")
	}
	return nil
}

type Session struct {
	Chat, User    int64
	Name          string // The applicant's name and username when they applied. Never logged.
	Username      string
	QueryID       string // Generated with privateQueryPrefix for private sessions.
	Mode          Mode
	UserChatID    int64 // Private chat with the applicant; only private sessions use it.
	State         State
	Result        Result // Set only after closure.
	Attempts      uint8  // Used attempts. The current API attempt is Attempts + 1.
	Inflight      bool   // Only held in memory.
	Opened        bool
	ReqDate       int64 // Telegram Unix seconds.
	UpdateID      int64
	RecvAt        time.Time
	PresentBy     time.Time
	Deadline      time.Time // Zero until the session enters Presented.
	Decision      Decision
	Reason        Reason
	ClientError   string // Normalized code of the report that decided the session.
	DecidingSince time.Time
	P0Ambiguous   bool
	Seq           uint32
}

// presentWindow reports whether the session's decision must reach Telegram before PresentBy:
// a decision made before a query session was presented.
func (s Session) presentWindow() bool {
	return s.Mode == ModeQuery && s.Deadline.IsZero()
}

func (s Session) Order() dispatch.Order {
	return dispatch.Order{Date: s.ReqDate, ID: s.UpdateID}
}

func (r Result) APIResult() string {
	switch r {
	case ResultApproved, ResultDeclined, ResultQueued:
		return string(r)
	case ResultExpired, ResultMissed, ResultWithdrawn, ResultSuperseded, ResultChatClosed:
		return "expired"
	default:
		return "error"
	}
}

func createsCooldown(result Result, reason Reason) bool {
	return result == ResultDeclined && (reason == ReasonVerifyFailed || reason == ReasonAttemptsExhausted || reason == ReasonTimeout)
}

func hashQuery(queryID string) [16]byte {
	sum := sha256.Sum256([]byte(queryID))
	return [16]byte(sum[:16])
}

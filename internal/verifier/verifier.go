package verifier

import (
	"context"
	"encoding/json"
	"time"
)

// Verifier methods may be called concurrently on the same instance.
type Verifier interface {
	Kind() string
	// Begin runs on the owning shard and must be pure computation.
	Begin(ctx context.Context, in BeginInput) (Challenge, error)
	// Check runs outside the shard and must return when ctx expires.
	// A service failure returns Retry with an error. A rejected submission returns an outcome with no error.
	Check(ctx context.Context, in CheckInput) (Outcome, error)
	Privacy(lang string) Privacy
}

type Privacy struct {
	Name, Data, PolicyURL string
}

type Challenge struct {
	Kind   string
	Public json.RawMessage
}

type BeginInput struct {
	ChatID, UserID int64
	QueryID        string
}

type CheckInput struct {
	ChatID, UserID int64
	QueryID        string
	Seq            uint32          // Reservation sequence, fixed for this check.
	ReceivedAt     time.Time       // Local receipt time of the join request.
	Payload        json.RawMessage // Untrusted client submission.
}

// Outcome has an invalid zero value.
type Outcome uint8

const (
	Pass Outcome = iota + 1
	Retry
	Fail
)

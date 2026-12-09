package turnstile

import (
	"context"
	"crypto/hmac"
	"crypto/sha1"
	"crypto/sha256"
	"embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/VictoriaMetrics/metrics"

	"github.com/INKCR0W/yabot/internal/platform/i18n"
	"github.com/INKCR0W/yabot/internal/platform/obs"
	"github.com/INKCR0W/yabot/internal/verifier"
)

const (
	kind           = "turnstile"
	action         = "guard"
	maxTokenBytes  = 2048
	challengeSlack = 60 * time.Second
	internalError  = "internal-error"
	minRetryBudget = time.Second
	policyURL      = "https://www.cloudflare.com/turnstile-privacy-policy/"
)

//go:embed en.toml zh-Hans.toml
var translations embed.FS

type Catalog interface {
	Register(namespace string, fsys fs.FS) error
	T(lang, key string, args i18n.Args) string
}

type Deps struct {
	SiteKey     string
	Secret      string
	Hostname    string
	HMACKey     []byte
	Timeout     time.Duration
	Concurrency int
	Catalog     Catalog
	// HTTPClient is optional. Its transport must honor request cancellation.
	HTTPClient *http.Client
	Log        *slog.Logger
	Metrics    *metrics.Set
}

type Verifier struct {
	siteKey   string
	secret    string
	hostname  string
	hmacKey   [32]byte
	namespace [16]byte
	timeout   time.Duration
	slots     chan struct{}
	client    http.Client
	catalog   Catalog
	log       *slog.Logger
	checks    [4]*metrics.Counter
}

func New(deps Deps) (*Verifier, error) {
	switch {
	case !validCredential(deps.SiteKey):
		return nil, errors.New("turnstile site key must be nonempty and contain no whitespace or control characters")
	case !validCredential(deps.Secret):
		return nil, errors.New("turnstile secret must be nonempty and contain no whitespace or control characters")
	case deps.Hostname == "":
		return nil, errors.New("turnstile hostname is required")
	case len(deps.HMACKey) != 32:
		return nil, errors.New("turnstile HMAC key must be 32 bytes")
	case deps.Timeout <= 0:
		return nil, errors.New("turnstile timeout must be positive")
	case deps.Concurrency <= 0:
		return nil, errors.New("turnstile concurrency must be positive")
	case deps.Catalog == nil:
		return nil, errors.New("turnstile translation catalog is required")
	}
	if err := deps.Catalog.Register(kind, translations); err != nil {
		return nil, fmt.Errorf("register turnstile translations: %w", err)
	}
	client := newHTTPClient(deps.HTTPClient)
	if deps.Log == nil {
		deps.Log = slog.New(slog.DiscardHandler)
	}
	v := &Verifier{
		siteKey: deps.SiteKey, secret: deps.Secret, hostname: deps.Hostname,
		hmacKey: [32]byte(deps.HMACKey), timeout: deps.Timeout, slots: make(chan struct{}, deps.Concurrency),
		client: client, catalog: deps.Catalog, log: deps.Log,
	}
	copy(v.namespace[:], sign(v.hmacKey[:], []byte("yabot/turnstile/idempotency")))
	if deps.Metrics != nil {
		labels := [...]string{0: "error", verifier.Pass: "pass", verifier.Retry: "retry", verifier.Fail: "fail"}
		for i, label := range labels {
			v.checks[i] = deps.Metrics.GetOrCreateCounter(fmt.Sprintf(`yabot_turnstile_verify_total{outcome=%q}`, label))
		}
	}
	return v, nil
}

func validCredential(value string) bool {
	return value != "" && !strings.ContainsFunc(value, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsControl(r)
	})
}

func (v *Verifier) Kind() string { return kind }

func (v *Verifier) Privacy(lang string) verifier.Privacy {
	return verifier.Privacy{
		Name:      v.catalog.T(lang, "turnstile.privacy.name", nil),
		Data:      v.catalog.T(lang, "turnstile.privacy.data", nil),
		PolicyURL: policyURL,
	}
}

func (v *Verifier) Begin(_ context.Context, in verifier.BeginInput) (verifier.Challenge, error) {
	public, err := json.Marshal(struct {
		SiteKey string `json:"site_key"`
		Action  string `json:"action"`
		CData   string `json:"cdata"`
	}{v.siteKey, action, v.cdata(in.ChatID, in.UserID, in.QueryID)})
	if err != nil {
		return verifier.Challenge{}, err
	}
	return verifier.Challenge{Kind: kind, Public: public}, nil
}

func (v *Verifier) Check(ctx context.Context, in verifier.CheckInput) (outcome verifier.Outcome, err error) {
	defer func() { v.observe(ctx, in, outcome, err) }()

	var payload map[string]json.RawMessage
	var token string
	if json.Unmarshal(in.Payload, &payload) != nil || json.Unmarshal(payload["token"], &token) != nil ||
		token == "" || len(token) > maxTokenBytes {
		return verifier.Retry, nil
	}
	select {
	case v.slots <- struct{}{}:
		defer func() { <-v.slots }()
	case <-ctx.Done():
		return verifier.Retry, fmt.Errorf("waiting for turnstile verification slot: %w", ctx.Err())
	}

	key := v.idempotencyKey(in.QueryID, in.Seq, token)
	reply, err := v.siteverify(ctx, token, key)
	if err == nil && !*reply.Success && slices.Contains(reply.ErrorCodes, internalError) && retryFits(ctx) {
		v.log.LogAttrs(ctx, slog.LevelInfo, "retrying turnstile siteverify after an internal error", sessionAttrs(in)...)
		reply, err = v.siteverify(ctx, token, key)
	}
	if err != nil {
		return verifier.Retry, err
	}
	if !*reply.Success {
		return verifier.Retry, rejectionError(reply.ErrorCodes)
	}
	return v.checkBinding(in, reply)
}

// retryFits reports whether enough of the caller's budget is left for another siteverify call.
func retryFits(ctx context.Context) bool {
	deadline, ok := ctx.Deadline()
	return !ok || time.Until(deadline) >= minRetryBudget
}

func (v *Verifier) checkBinding(in verifier.CheckInput, reply siteverifyResponse) (verifier.Outcome, error) {
	if !strings.EqualFold(reply.Hostname, v.hostname) || reply.Action != action ||
		!hmac.Equal([]byte(reply.CData), []byte(v.cdata(in.ChatID, in.UserID, in.QueryID))) {
		return verifier.Fail, nil
	}
	var timestamp string
	err := json.Unmarshal(reply.ChallengeTS, &timestamp)
	solvedAt, parseErr := time.Parse(time.RFC3339Nano, timestamp)
	if err != nil || parseErr != nil {
		return verifier.Retry, errors.New("turnstile siteverify returned no valid challenge timestamp")
	}
	if solvedAt.Before(in.ReceivedAt.Add(-challengeSlack)) {
		return verifier.Retry, nil
	}
	return verifier.Pass, nil
}

func (v *Verifier) cdata(chatID, userID int64, queryID string) string {
	// Decimal IDs cannot contain the separator. The final field can contain any bytes.
	message := fmt.Appendf(nil, "%d|%d|%s", chatID, userID, queryID)
	return base64.RawURLEncoding.EncodeToString(sign(v.hmacKey[:], message))[:22]
}

func sign(key, message []byte) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write(message)
	return mac.Sum(nil)
}

func (v *Verifier) idempotencyKey(queryID string, seq uint32, token string) string {
	tokenHash := sha256.Sum256([]byte(token))
	// The hash has a fixed length, and the final two separators delimit the decimal sequence.
	name := fmt.Appendf(v.namespace[:], "%s|%d|", queryID, seq)
	sum := sha1.Sum(append(name, tokenHash[:16]...))
	sum[6] = (sum[6] & 0x0f) | 0x50
	sum[8] = (sum[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", sum[:4], sum[4:6], sum[6:8], sum[8:10], sum[10:16])
}

func sessionAttrs(in verifier.CheckInput) []slog.Attr {
	return []slog.Attr{
		slog.Int64(obs.FieldChatID, in.ChatID), slog.Int64(obs.FieldUserID, in.UserID),
		slog.String(obs.FieldQuery, obs.QueryTag(in.QueryID)),
	}
}

func (v *Verifier) observe(ctx context.Context, in verifier.CheckInput, outcome verifier.Outcome, err error) {
	index := outcome
	if err != nil {
		index = 0
	}
	if counter := v.checks[index]; counter != nil {
		counter.Inc()
	}
	if outcome == verifier.Pass {
		return
	}
	attrs := sessionAttrs(in)
	level := slog.LevelInfo
	message := "turnstile validation must be retried"
	switch {
	case err != nil:
		message = "turnstile verification service failed"
		attrs = append(attrs, slog.String("error", err.Error()))
		if !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled) {
			level = slog.LevelError
		}
	case outcome == verifier.Fail:
		message = "turnstile challenge binding failed"
	}
	v.log.LogAttrs(ctx, level, message, attrs...)
}

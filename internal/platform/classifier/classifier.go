// Package classifier asks the message classifier service whether a message or its sender advertises, and whether the
// message is adult content.
package classifier

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

const (
	// The service runs one check at a time, so a few waiting ones are enough to keep it busy.
	maxChecks  = 8
	maxReviews = 4

	// Each timeout covers one request, not the wait for a free slot.
	checkTimeout  = 5 * time.Second
	reviewTimeout = 25 * time.Second
	healthTimeout = 3 * time.Second

	maxResponseBytes = 4 << 10
)

// ErrReviewDisabled means that the service has no AI service to ask. It is not an outage.
var ErrReviewDisabled = errors.New("classifier: no AI service is configured")

// ErrStale means that the message was no longer wanted once its turn came, and was not sent.
var ErrStale = errors.New("classifier: message is out of date")

type Verdict string

const (
	Yes    Verdict = "yes"
	No     Verdict = "no"
	Unsure Verdict = "unsure"
)

// Part is what an answer is about: the message, or the sender's name, bio or channel.
type Part string

const (
	Text    Part = "text"
	Name    Part = "name"
	Bio     Part = "bio"
	Channel Part = "channel" // Only in reviews.
)

// Message is what gets judged. All but the text belong to the sender and may be empty.
type Message struct {
	Text string `json:"text"`
	Name string `json:"name"`
	Bio  string `json:"bio"`
	// Channel describes the channel on the sender's profile. Only reviews look at it.
	Channel string `json:"channel,omitempty"`
}

// Result is an answer of the service. The scores are between 0 and 1; only the service knows its thresholds.
type Result struct {
	Ad         Verdict `json:"ad"`
	AdScore    float64 `json:"ad_score"`
	Part       Part    `json:"part"` // Unspecified if Ad is No.
	Adult      bool    `json:"adult"`
	AdultScore float64 `json:"adult_score"`
	// Profile reports, in a check, whether it takes the sender's profile to judge the text, and in a review, whether the text
	// sends its readers there.
	Profile bool   `json:"profile"`
	Model   string `json:"model"`
}

type Health struct {
	Model string `json:"model"`
	// Review reports whether the service can ask an AI service.
	Review bool `json:"review"`
}

// Client is safe for concurrent use. Its errors never contain the message or the sender.
type Client struct {
	base            string
	http            *http.Client
	checks, reviews chan struct{}
}

// New takes a validated service URL without a path.
func New(serviceURL string) *Client {
	return &Client{
		base: strings.TrimSuffix(serviceURL, "/"),
		http: &http.Client{
			// No proxy: messages must not leave the host here.
			Transport:     &http.Transport{MaxIdleConnsPerHost: maxChecks + maxReviews, IdleConnTimeout: time.Minute},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		checks: make(chan struct{}, maxChecks), reviews: make(chan struct{}, maxReviews),
	}
}

// Check asks the local model.
func (c *Client) Check(ctx context.Context, m Message) (Result, error) {
	m.Channel = "" // The service refuses it here.
	return c.classify(ctx, c.checks, checkTimeout, always, "/v1/check", m)
}

// Review also asks the AI service. It returns ErrReviewDisabled without one.
// valid runs after the wait for a free slot, right before the message is sent.
func (c *Client) Review(ctx context.Context, m Message, valid func() bool) (Result, error) {
	return c.classify(ctx, c.reviews, reviewTimeout, valid, "/v1/review", m)
}

func (c *Client) Health(ctx context.Context) (Health, error) {
	ctx, cancel := context.WithTimeout(ctx, healthTimeout)
	defer cancel()
	var health Health
	if err := c.do(ctx, http.MethodGet, "/healthz", nil, &health); err != nil {
		return Health{}, err
	}
	if health.Model == "" {
		return Health{}, errors.New("classifier /healthz: invalid answer")
	}
	return health, nil
}

func always() bool { return true }

func (c *Client) classify(ctx context.Context, slots chan struct{}, timeout time.Duration, valid func() bool, path string, m Message) (
	Result, error) {
	select {
	case slots <- struct{}{}:
		defer func() { <-slots }()
	case <-ctx.Done():
		return Result{}, fmt.Errorf("classifier %s: wait for a slot: %w", path, ctx.Err())
	}
	body, err := json.Marshal(m)
	if err != nil {
		return Result{}, fmt.Errorf("classifier %s: encode request: %w", path, err)
	}
	if !valid() {
		return Result{}, ErrStale
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var result Result
	if err := c.do(ctx, http.MethodPost, path, bytes.NewReader(body), &result); err != nil {
		return Result{}, err
	}
	if !result.valid(m) {
		return Result{}, fmt.Errorf("classifier %s: invalid answer", path)
	}
	return result, nil
}

func (r Result) valid(m Message) bool {
	hasPart := r.Part == Text || r.Part == Name || r.Part == Bio || r.Part == Channel && m.Channel != ""
	return r.Model != "" && (r.Ad == No || (r.Ad == Yes || r.Ad == Unsure) && hasPart) && isScore(r.AdScore) && isScore(r.AdultScore)
}

func isScore(value float64) bool { return value >= 0 && value <= 1 }

func (c *Client) do(ctx context.Context, method, path string, body io.Reader, output any) error {
	request, err := http.NewRequestWithContext(ctx, method, c.base+path, body)
	if err != nil {
		return fmt.Errorf("classifier %s: %w", path, err)
	}
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	response, err := c.http.Do(request)
	if err != nil {
		return fmt.Errorf("classifier %s: %w", path, err)
	}
	defer func() { _ = response.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(response.Body, maxResponseBytes+1))
	if err != nil {
		return fmt.Errorf("classifier %s: read answer: %w", path, err)
	}
	if response.StatusCode != http.StatusOK {
		var failure struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(raw, &failure) == nil && failure.Error == "review_disabled" {
			return ErrReviewDisabled
		}
		return fmt.Errorf("classifier %s: status %d", path, response.StatusCode)
	}
	if len(raw) > maxResponseBytes {
		return fmt.Errorf("classifier %s: answer is too long", path)
	}
	if json.Unmarshal(raw, output) != nil {
		// The decoder error may quote the answer.
		return errors.New("classifier " + path + ": answer is not the expected JSON")
	}
	return nil
}

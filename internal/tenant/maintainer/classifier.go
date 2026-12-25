package maintainer

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/a0love/yabot/internal/platform/classifier"
	"github.com/a0love/yabot/internal/platform/miniapp/api"
)

const (
	maxTestTextUnits   = 4096
	maxTestSenderUnits = 256

	// Enough for a check and a review, and longer than the server's write timeout.
	testTimeout = 35 * time.Second
	// answerTimeout is what is left for sending the answer after testTimeout.
	answerTimeout = 5 * time.Second
)

type Classifier interface {
	Check(ctx context.Context, m classifier.Message) (classifier.Result, error)
	Review(ctx context.Context, m classifier.Message, valid func() bool) (classifier.Result, error)
	Health(ctx context.Context) (classifier.Health, error)
}

func (m *Maintainer) readClassifier(w http.ResponseWriter, r *http.Request) {
	health, err := m.deps.Classifier.Health(r.Context())
	if err != nil {
		m.logClassifier(r, "health", err)
	}
	m.deps.API.WriteJSON(w, http.StatusOK, struct {
		IsAvailable bool   `json:"available"`
		Model       string `json:"model"`
		HasReview   bool   `json:"review"`
	}{IsAvailable: err == nil, Model: health.Model, HasReview: health.Review})
}

// testClassifier judges a message the way ad blocking does, or always with a review if asked to. The message must
// not be stored or logged. Only maintainers may use it: anyone else could search for wording that passes.
func (m *Maintainer) testClassifier(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Text         string `json:"text"`
		Name         string `json:"name"`
		Bio          string `json:"bio"`
		AlwaysReview bool   `json:"always_review"`
	}
	if err := api.DecodeJSON(r, &input); err != nil || input.Text == "" || utf16Len(input.Text) > maxTestTextUnits ||
		utf16Len(input.Name) > maxTestSenderUnits || utf16Len(input.Bio) > maxTestSenderUnits {
		m.badRequest(w, r)
		return
	}
	start := time.Now()
	ctx, cancel := context.WithDeadline(r.Context(), start.Add(testTimeout))
	defer cancel()
	if err := http.NewResponseController(w).SetWriteDeadline(start.Add(testTimeout + answerTimeout)); err != nil {
		m.logClassifier(r, "extend write deadline", err)
	}

	message := classifier.Message{Text: input.Text, Name: input.Name, Bio: input.Bio}
	check, err := m.deps.Classifier.Check(ctx, message)
	if err != nil {
		m.logClassifier(r, "check", err)
		m.countFailure(api.CodeBusy)
		m.deps.API.Error(w, r, http.StatusServiceUnavailable, api.CodeBusy)
		return
	}
	response := struct {
		Check          classifier.Result  `json:"check"`
		Review         *classifier.Result `json:"review"`
		IsReviewFailed bool               `json:"review_failed"`
		ElapsedMillis  int64              `json:"elapsed_ms"`
	}{Check: check}
	if input.AlwaysReview || check.Ad == classifier.Unsure || check.Ad != classifier.Yes && check.Profile {
		review, err := m.deps.Classifier.Review(ctx, message, func() bool { return true })
		if err != nil {
			m.logClassifier(r, "review", err)
			response.IsReviewFailed = true
		} else {
			response.Review = &review
		}
	}
	response.ElapsedMillis = time.Since(start).Milliseconds()
	m.deps.API.WriteJSON(w, http.StatusOK, response)
}

func (m *Maintainer) logClassifier(r *http.Request, operation string, err error) {
	level := slog.LevelWarn
	if errors.Is(err, classifier.ErrReviewDisabled) || r.Context().Err() != nil {
		level = slog.LevelInfo
	}
	m.deps.Log.Log(r.Context(), level, "classifier request failed", "operation", operation, "error", err)
}

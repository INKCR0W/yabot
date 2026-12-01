package console

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"modernc.org/sqlite"

	"github.com/INKCR0W/yabot/internal/platform/miniapp/api"
	"github.com/INKCR0W/yabot/internal/platform/store"
	"github.com/INKCR0W/yabot/internal/platform/telegram"
	"github.com/INKCR0W/yabot/internal/tenant/authz"
	"github.com/INKCR0W/yabot/internal/tenant/chats"
	"github.com/INKCR0W/yabot/internal/tenant/settings"
)

type requestError string

func (e requestError) Error() string { return string(e) }

type viewSnapshotError struct{ error }

func (e viewSnapshotError) Unwrap() error { return e.error }

// Mark HTTP input failures here so internal decoding errors remain unexpected.
const errBadRequest requestError = "console: bad request"

const errRateLimited requestError = "console: rate limited"

type errorResponse struct {
	status int
	code   string
	level  slog.Level
}

func classifyError(err error) errorResponse {
	switch {
	case errors.Is(err, authz.ErrForbidden), errors.Is(err, chats.ErrForbidden), errors.Is(err, settings.ErrChatUnavailable):
		return errorResponse{http.StatusForbidden, api.CodeForbidden, slog.LevelInfo}
	case errors.Is(err, authz.ErrBotNotAdmin):
		return errorResponse{http.StatusForbidden, api.CodeBotNotAdmin, slog.LevelInfo}
	case errors.Is(err, settings.ErrConflict), errors.Is(err, chats.ErrMembershipChanged):
		return errorResponse{http.StatusConflict, api.CodeConflict, slog.LevelInfo}
	case errors.Is(err, settings.ErrUnknownFeature):
		return errorResponse{http.StatusNotFound, api.CodeNotFound, slog.LevelInfo}
	case errors.Is(err, settings.ErrInvalid):
		return errorResponse{http.StatusUnprocessableEntity, api.CodeInvalid, slog.LevelInfo}
	case errors.Is(err, errBadRequest):
		return errorResponse{http.StatusBadRequest, api.CodeBadRequest, slog.LevelInfo}
	case errors.Is(err, errRateLimited):
		return errorResponse{http.StatusTooManyRequests, api.CodeRateLimited, slog.LevelInfo}
	case errors.Is(err, authz.ErrUnavailable), errors.Is(err, chats.ErrBusy),
		errors.Is(err, store.ErrBusy), errors.Is(err, store.ErrAborted), errors.Is(err, store.ErrClosed),
		errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		return errorResponse{http.StatusServiceUnavailable, api.CodeBusy, slog.LevelInfo}
	}
	if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
		return errorResponse{http.StatusBadRequest, api.CodeBadRequest, slog.LevelInfo}
	}
	if failure, ok := errors.AsType[*telegram.Error](err); ok {
		switch failure.Outcome.Class {
		case telegram.Retry, telegram.Permission, telegram.Done, telegram.Forbidden, telegram.Migrated:
			return errorResponse{http.StatusServiceUnavailable, api.CodeBusy, slog.LevelInfo}
		}
	}
	return errorResponse{http.StatusServiceUnavailable, api.CodeBusy, slog.LevelError}
}

func (c *Console) writeAuthzError(w http.ResponseWriter, r *http.Request, chatID int64, err error) {
	_, snapshotError := errors.AsType[viewSnapshotError](err)
	if !snapshotError && (errors.Is(err, authz.ErrForbidden) || errors.Is(err, authz.ErrBotNotAdmin) || errors.Is(err, authz.ErrUnavailable)) {
		c.respondError(w, r, classifyError(err), nil)
		return
	}
	c.writeError(w, r, chatID, err, nil)
}

func (c *Console) writeError(w http.ResponseWriter, r *http.Request, chatID int64, err error, fields map[string]settings.LocalizedFieldResult) {
	response := classifyError(err)
	c.logError(r, chatID, err, response)
	c.respondError(w, r, response, fields)
}

func (c *Console) writeEraseError(w http.ResponseWriter, r *http.Request, err error) {
	response := classifyError(err)
	if response.status != http.StatusServiceUnavailable {
		response = errorResponse{http.StatusServiceUnavailable, api.CodeBusy, slog.LevelError}
	}
	c.logError(r, 0, err, response)
	c.respondError(w, r, response, nil)
}

func (c *Console) logError(r *http.Request, chatID int64, err error, response errorResponse) {
	ctx := r.Context()
	identity, _ := api.IdentityFrom(ctx)
	// Dependency error text can contain request data or Telegram credentials.
	attrs := []any{"user_id", identity.UserID, "code", response.code, "error_type", fmt.Sprintf("%T", err)}
	if chatID != 0 {
		attrs = append(attrs, "chat_id", chatID)
	}
	if response.level == slog.LevelError {
		attrs = appendUnexpectedErrorDetails(attrs, err)
	}
	c.deps.Log.Log(ctx, response.level, "console request failed", attrs...)
}

func appendUnexpectedErrorDetails(attrs []any, err error) []any {
	var (
		operation *store.OpError
		driver    *sqlite.Error
		failure   *telegram.Error
		callback  summaryPanic
	)
	switch {
	case errors.As(err, &operation) && operation != nil:
		attrs = append(attrs, "store_category", "operation_rolled_back")
		if errors.As(operation.Err, &driver) && driver != nil {
			return append(attrs, "cause_type", fmt.Sprintf("%T", driver), "sqlite_code", driver.Code())
		}
		return append(attrs, "cause_type", fmt.Sprintf("%T", operation))
	case errors.Is(err, store.ErrFaulted):
		return append(attrs, "store_category", "writer_faulted")
	case errors.As(err, &driver) && driver != nil:
		return append(attrs, "store_category", "sqlite", "cause_type", fmt.Sprintf("%T", driver), "sqlite_code", driver.Code())
	case errors.As(err, &failure) && failure != nil:
		return append(attrs, "cause_type", fmt.Sprintf("%T", failure), "telegram_class", failure.Outcome.Class.String())
	case errors.As(err, &callback):
		return append(attrs, "cause_type", fmt.Sprintf("%T", callback), "summarizer_index", callback.index, "summarizer_type", callback.summarizerType)
	default:
		return attrs
	}
}

func (c *Console) respondError(w http.ResponseWriter, r *http.Request, response errorResponse, fields map[string]settings.LocalizedFieldResult) {
	c.deps.Metrics.GetOrCreateCounter(fmt.Sprintf(`yabot_console_errors_total{code=%q,level=%q}`,
		response.code, strings.ToLower(response.level.String()))).Inc()
	if response.status == http.StatusUnprocessableEntity {
		if fields == nil {
			fields = map[string]settings.LocalizedFieldResult{}
		}
		c.deps.API.WriteJSON(w, response.status, struct {
			Error  api.ErrorBody                            `json:"error"`
			Fields map[string]settings.LocalizedFieldResult `json:"fields"`
		}{c.deps.API.ErrorFor(r, response.code), fields})
		return
	}
	c.deps.API.Error(w, r, response.status, response.code)
}

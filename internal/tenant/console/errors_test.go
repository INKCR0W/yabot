package console

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/INKCR0W/yabot/internal/platform/miniapp/api"
	"github.com/INKCR0W/yabot/internal/platform/store"
	"github.com/INKCR0W/yabot/internal/platform/telegram"
	"github.com/INKCR0W/yabot/internal/tenant/authz"
	"github.com/INKCR0W/yabot/internal/tenant/chats"
	"github.com/INKCR0W/yabot/internal/tenant/peerlist"
	"github.com/INKCR0W/yabot/internal/tenant/settings"
)

func TestClassifyError(t *testing.T) {
	for _, test := range []struct {
		name   string
		err    error
		status int
		code   string
		level  slog.Level
	}{
		{"not owner", authz.ErrForbidden, 403, "forbidden", slog.LevelInfo},
		{"bot no longer present", chats.ErrForbidden, 403, "forbidden", slog.LevelInfo},
		{"bot not administrator", authz.ErrBotNotAdmin, 403, "bot_not_admin", slog.LevelInfo},
		{"ownership check unavailable", authz.ErrUnavailable, 503, "busy", slog.LevelInfo},
		{"chats busy", chats.ErrBusy, 503, "busy", slog.LevelInfo},
		{"telegram retry", &telegram.Error{Outcome: telegram.Outcome{Class: telegram.Retry}}, 503, "busy", slog.LevelInfo},
		{"telegram permission", &telegram.Error{Outcome: telegram.Outcome{Class: telegram.Permission}}, 503, "busy", slog.LevelInfo},
		{"telegram done", &telegram.Error{Outcome: telegram.Outcome{Class: telegram.Done}}, 503, "busy", slog.LevelInfo},
		{"telegram forbidden", &telegram.Error{Outcome: telegram.Outcome{Class: telegram.Forbidden}}, 503, "busy", slog.LevelInfo},
		{"telegram migrated", &telegram.Error{Outcome: telegram.Outcome{Class: telegram.Migrated}}, 503, "busy", slog.LevelInfo},
		{"telegram fatal", &telegram.Error{Outcome: telegram.Outcome{Class: telegram.Fatal}}, 503, "busy", slog.LevelError},
		{"telegram unauthorized", &telegram.Error{Outcome: telegram.Outcome{Class: telegram.Unauthorized}}, 503, "busy", slog.LevelError},
		{"telegram conflict", &telegram.Error{Outcome: telegram.Outcome{Class: telegram.Conflict}}, 503, "busy", slog.LevelError},
		{"telegram unknown", &telegram.Error{}, 503, "busy", slog.LevelError},
		{"store busy", store.ErrBusy, 503, "busy", slog.LevelInfo},
		{"store batch aborted", store.ErrAborted, 503, "busy", slog.LevelInfo},
		{"store closing", store.ErrClosed, 503, "busy", slog.LevelInfo},
		{"store faulted", store.ErrFaulted, 503, "busy", slog.LevelError},
		{"store operation failure", &store.OpError{Err: errors.New("SQL error")}, 503, "busy", slog.LevelError},
		{"deadline exceeded", context.DeadlineExceeded, 503, "busy", slog.LevelInfo},
		{"request canceled", context.Canceled, 503, "busy", slog.LevelInfo},
		{"canceled store operation", &store.OpError{Err: context.Canceled}, 503, "busy", slog.LevelInfo},
		{"etag conflict", settings.ErrConflict, 409, "conflict", slog.LevelInfo},
		{"membership changed", chats.ErrMembershipChanged, 409, "conflict", slog.LevelInfo},
		{"stale list edit", &store.OpError{Err: peerlist.ErrStale}, 403, "forbidden", slog.LevelInfo},
		{"list is full", &store.OpError{Err: peerlist.ErrFull}, 409, "limit_reached", slog.LevelInfo},
		{"unknown feature", settings.ErrUnknownFeature, 404, "not_found", slog.LevelInfo},
		{"invalid settings", settings.ErrInvalid, 422, "invalid", slog.LevelInfo},
		{"invalid chat id", errBadRequest, 400, "bad_request", slog.LevelInfo},
		{"malformed JSON body", fmt.Errorf("decode body: %w", errBadRequest), 400, "bad_request", slog.LevelInfo},
		{"null body", fmt.Errorf("null body: %w", errBadRequest), 400, "bad_request", slog.LevelInfo},
		{"body too large", &http.MaxBytesError{Limit: 64 << 10}, 400, "bad_request", slog.LevelInfo},
		{"missing If-Match", fmt.Errorf("missing If-Match: %w", errBadRequest), 400, "bad_request", slog.LevelInfo},
		{"unexpected", errors.New("unclassified error"), 503, "busy", slog.LevelError},
	} {
		t.Run(test.name, func(t *testing.T) {
			for _, err := range []error{test.err, fmt.Errorf("invoke console dependency: %w", test.err)} {
				got := classifyError(err)
				if want := (errorResponse{test.status, test.code, test.level}); got != want {
					t.Errorf("classifyError(%v) = %+v, want %+v", err, got, want)
				}
			}
		})
	}
}

func TestUnexpectedErrorsLogSafeDiagnostics(t *testing.T) {
	const privateText = "private_failure_detail"
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})
	_, driverErr := db.ExecContext(t.Context(), "SELECT "+privateText)
	if driverErr == nil {
		t.Fatal("expected SQLite query to fail")
	}
	opErr := &store.OpError{Err: fmt.Errorf("query failed: %w", driverErr)}
	for _, test := range []struct {
		name string
		err  error
		want map[string]string
	}{
		{"store operation with SQLite cause", opErr, map[string]string{
			"store_category": `"operation_rolled_back"`, "cause_type": `"*sqlite.Error"`, "sqlite_code": "1",
		}},
		{"store operation with unknown cause", &store.OpError{Err: errors.New(privateText)}, map[string]string{
			"store_category": `"operation_rolled_back"`, "cause_type": `"*store.OpError"`,
		}},
		{"store writer faulted", store.ErrFaulted, map[string]string{
			"store_category": `"writer_faulted"`,
		}},
		{"direct SQLite failure", driverErr, map[string]string{
			"store_category": `"sqlite"`, "cause_type": `"*sqlite.Error"`, "sqlite_code": "1",
		}},
		{"Telegram fatal", &telegram.Error{Outcome: telegram.Outcome{Class: telegram.Fatal}, Err: errors.New(privateText)}, map[string]string{
			"telegram_class": `"fatal"`, "cause_type": `"*telegram.Error"`,
		}},
		{"Telegram unauthorized", &telegram.Error{Outcome: telegram.Outcome{Class: telegram.Unauthorized}, Err: errors.New(privateText)}, map[string]string{
			"telegram_class": `"unauthorized"`, "cause_type": `"*telegram.Error"`,
		}},
		{"unknown failure", errors.New(privateText), nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			wrapped := fmt.Errorf("check chat %s: %w", privateText, test.err)
			f := newReadFixture(t, func(d *Deps) {
				d.Authz = rejectedViews{Authz: d.Authz.(*authz.Authz), err: wrapped}
			})
			response := f.get(t, detailPath, signedAuthorization(ownerID, "en", f.now), "en")
			assertResponse(t, response, http.StatusServiceUnavailable, errorJSON("busy", "The server is busy."))
			record := f.assertBusinessLogs(t, "console request failed")[0]
			if got, want := string(record["error_type"]), strconv.Quote(fmt.Sprintf("%T", wrapped)); got != want {
				t.Errorf("error_type = %s, want %s", got, want)
			}
			if got := string(record["level"]); got != `"ERROR"` {
				t.Errorf("level = %s, want ERROR", got)
			}
			for _, field := range []string{"cause_type", "store_category", "sqlite_code", "telegram_class"} {
				if got, want := string(record[field]), test.want[field]; got != want {
					t.Errorf("%s = %q, want %q", field, got, want)
				}
			}
			if strings.Contains(f.logs.String(), privateText) || strings.Contains(response.Body.String(), privateText) {
				t.Error("unexpected dependency error text in logs or response")
			}
		})
	}
}

func TestValidationErrorResponse(t *testing.T) {
	for _, test := range []struct {
		name, want string
		fields     map[string]settings.LocalizedFieldResult
	}{
		{"empty fields", `{"error":{"code":"invalid","message":"部分字段无效。"},"fields":{}}`, nil},
		{"invalid and unknown fields", `{"error":{"code":"invalid","message":"部分字段无效。"},"fields":{
			"enabled":{"code":"invalid_value","message":"取值无效。"},"typo":{"code":"unknown_key","message":"未知字段。"}
		}}`, map[string]settings.LocalizedFieldResult{
			"enabled": {Code: settings.CodeInvalidValue, Message: "取值无效。"},
			"typo":    {Code: settings.CodeUnknownKey, Message: "未知字段。"},
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newReadFixture(t, nil)
			f.miniApp.Mount(validationRoute{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				f.console.writeError(w, r, -1001234567890, settings.ErrInvalid, test.fields)
			})})
			response := f.get(t, "/api/v1/validation", signedAuthorization(ownerID, "zh-Hans", f.now), "en")
			assertResponse(t, response, 422, test.want)
		})
	}
}

type validationRoute struct{ handler http.Handler }

func (r validationRoute) Routes() []api.Route {
	return []api.Route{{Method: http.MethodGet, Path: "/validation", Handler: r.handler}}
}

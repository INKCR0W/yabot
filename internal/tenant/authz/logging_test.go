package authz_test

import (
	"bytes"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/INKCR0W/yabot/internal/platform/sender"
	"github.com/INKCR0W/yabot/internal/tenant/authz"
)

func TestAuthzLogsRespectHandlerLevel(t *testing.T) {
	var logs bytes.Buffer
	z := newAuthz(t, authz.Deps{
		Chats:    chatSnapshots{},
		Reporter: reporterFunc(func(id int64) { t.Errorf("unexpected stale report for %d", id) }),
		Sender:   senderFunc(func(sender.Request) error { return sender.ErrInvalidRequest }),
		Log:      slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn})),
	})
	if _, err := z.Authorize(t.Context(), userID, chatID, "", authz.View); !errors.Is(err, authz.ErrForbidden) {
		t.Fatalf("Authorize = %v, want forbidden", err)
	}
	if _, _, err := z.ConfirmOwner(t.Context(), userID, chatID); !errors.Is(err, authz.ErrUnavailable) {
		t.Fatalf("ConfirmOwner = %v, want unavailable", err)
	}
	got := logs.String()
	if strings.Count(got, "\n") != 1 || !strings.Contains(got, `"level":"ERROR","msg":"ownership check failed"`) ||
		!strings.Contains(got, `"outcome":"enqueue_error"`) {
		t.Errorf("logs = %q, want one ERROR log for the enqueue failure", got)
	}
}

func TestSenderShutdownLogsOwnershipCheckFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFixture(t)
		check := startConfirmation(f.check, t.Context())
		f.request(t, chatID).Done(sender.DroppedResult(sender.Shutdown, nil))
		checkConfirmation(t, check, confirmation{err: authz.ErrUnavailable})
		if got := f.logs.String(); strings.Count(got, "\n") != 1 ||
			!strings.Contains(got, `"level":"INFO","msg":"ownership check failed"`) ||
			!strings.Contains(got, `"outcome":"shutdown"`) {
			t.Errorf("logs = %q, want one INFO log with shutdown outcome", got)
		}
	})
}

package console

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/INKCR0W/yabot/internal/platform/store"
	"github.com/INKCR0W/yabot/internal/tenant/contract"
)

type fixtureApplications struct {
	read       func(ctx context.Context, chatID int64, filter contract.ApplicationFilter, before string, limit int) ([]contract.Application, string, error)
	applicants func(ctx context.Context, chatID int64, userIDs []int64) ([]int64, error)
	history    func(ctx context.Context, chatID, userID int64) ([]contract.Application, error)
	days       int
}

func (a fixtureApplications) ApplicantHistory(ctx context.Context, chatID, userID int64) ([]contract.Application, error) {
	if a.history == nil {
		return nil, nil
	}
	return a.history(ctx, chatID, userID)
}

func (a fixtureApplications) Applicants(ctx context.Context, chatID int64, userIDs []int64) ([]int64, error) {
	if a.applicants == nil {
		return nil, nil
	}
	return a.applicants(ctx, chatID, userIDs)
}

func (a fixtureApplications) Applications(ctx context.Context, chatID int64, filter contract.ApplicationFilter, before string, limit int) ([]contract.Application, string, error) {
	if a.read == nil {
		return nil, "", nil
	}
	return a.read(ctx, chatID, filter, before, limit)
}

func (a fixtureApplications) RetentionDays(chatID int64) int {
	if chatID != fixtureChatID {
		return 0
	}
	return a.days
}

func TestApplicationsRouteAuthorization(t *testing.T) {
	read := false
	f := newReadFixture(t, func(d *Deps) {
		d.Applications = fixtureApplications{read: func(context.Context, int64, contract.ApplicationFilter, string, int) ([]contract.Application, string, error) {
			read = true
			return nil, "", nil
		}}
	})
	for _, tc := range []struct {
		name, chatPath, code, message string
		userID                        int64
		status                        int
	}{
		{"anonymous", detailPath, "unauthorized", "Authentication failed.", 0, http.StatusUnauthorized},
		{"non-owner", detailPath, "forbidden", "Access denied.", otherUserID, http.StatusForbidden},
		{"bot not administrator", "/api/v1/chats/-7", "bot_not_admin", "The bot must be a chat administrator.", ownerID, http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var authorization string
			if tc.userID != 0 {
				authorization = signedAuthorization(tc.userID, "en", f.now)
			}
			assertResponse(t, f.get(t, tc.chatPath+"/applications", authorization, "en"), tc.status, errorJSON(tc.code, tc.message))
		})
	}
	if read || f.telegramCalls.Load() != 0 {
		t.Errorf("denied requests read applications (%t) or called Telegram %d times", read, f.telegramCalls.Load())
	}
}

func TestApplicationsReturnLocalRowsWithoutNames(t *testing.T) {
	requested := time.UnixMilli(1_700_000_000_123)
	var gotChat int64
	var gotFilter contract.ApplicationFilter
	var gotBefore string
	var gotLimit int
	f := newReadFixture(t, func(d *Deps) {
		d.Applications = fixtureApplications{days: 7, read: func(_ context.Context, chatID int64, filter contract.ApplicationFilter, before string, limit int) ([]contract.Application, string, error) {
			gotChat, gotFilter, gotBefore, gotLimit = chatID, filter, before, limit
			return []contract.Application{
				{UserID: 1, Status: "verifying", RequestedAt: requested, Mode: "private"},
				{UserID: 2, Status: "failed", Reason: "chat_closed", RequestedAt: requested.Add(-time.Second), Mode: "query"},
				{UserID: 3, Status: "declined", Reason: "verify_failed", RequestedAt: requested.Add(-time.Minute), Mode: "query"},
				{UserID: 4, Status: "queued", Reason: "client_failed", RequestedAt: requested.Add(-time.Hour), Mode: "query", ClientError: "600010"},
			}, "1699999940123.9", nil
		}}
	})
	response := f.get(t, detailPath+"/applications?status=other&before=1700000000999.12", signedAuthorization(ownerID, "en", f.now), "en")
	assertResponse(t, response, http.StatusOK, `{"entries":[
		{"id":1,"status":"verifying","reason":"","requested_at":1700000000123,"mode":"private"},
		{"id":2,"status":"failed","reason":"chat_closed","requested_at":1699999999123,"mode":"query"},
		{"id":3,"status":"declined","reason":"verify_failed","requested_at":1699999940123,"mode":"query"},
		{"id":4,"status":"queued","reason":"client_failed","requested_at":1699996400123,"mode":"query","client_error":"600010"}
	],"next":"1699999940123.9","retention_days":7}`)
	if gotChat != fixtureChatID || gotFilter != contract.OtherApplications || gotBefore != "1700000000999.12" || gotLimit != 50 {
		t.Errorf("Applications(%d, %q, %q, %d), want the fixture chat, the filter, the cursor and 50", gotChat, gotFilter, gotBefore, gotLimit)
	}
	if calls := f.enqueues.Load(); calls != 0 {
		t.Errorf("application page sent %d Telegram requests, want none", calls)
	}
}

func TestApplicationsAcceptEachFilter(t *testing.T) {
	for _, want := range []contract.ApplicationFilter{contract.ApprovedApplications, contract.DeclinedApplications,
		contract.MissedApplications, contract.OtherApplications} {
		var got contract.ApplicationFilter
		f := newReadFixture(t, func(d *Deps) {
			d.Applications = fixtureApplications{days: 7, read: func(_ context.Context, _ int64, filter contract.ApplicationFilter, _ string, _ int) ([]contract.Application, string, error) {
				got = filter
				return nil, "", nil
			}}
		})
		response := f.get(t, detailPath+"/applications?status="+string(want), signedAuthorization(ownerID, "en", f.now), "en")
		assertResponse(t, response, http.StatusOK, `{"entries":[],"next":"","retention_days":7}`)
		if got != want {
			t.Errorf("filter = %q, want %q", got, want)
		}
	}
}

func TestApplicationsEmptyPage(t *testing.T) {
	f := newReadFixture(t, func(d *Deps) { d.Applications = fixtureApplications{days: 30} })
	response := f.get(t, detailPath+"/applications", signedAuthorization(ownerID, "en", f.now), "en")
	assertResponse(t, response, http.StatusOK, `{"entries":[],"next":"","retention_days":30}`)
}

func TestApplicationsErrors(t *testing.T) {
	const privateText = "private database error"
	for _, tc := range []struct {
		name, query, level string
		err                error
		status             int
		body               string
	}{
		{"invalid cursor", "?before=x", "INFO", contract.ErrInvalidCursor, http.StatusBadRequest, errorJSON("bad_request", "Invalid request.")},
		{"unknown filter", "?status=queued", "INFO", nil, http.StatusBadRequest, errorJSON("bad_request", "Invalid request.")},
		{"invalid query", "?before=%zz", "INFO", nil, http.StatusBadRequest, errorJSON("bad_request", "Invalid request.")},
		{"busy", "", "INFO", store.ErrBusy, http.StatusServiceUnavailable, errorJSON("busy", "The server is busy. Try again later.")},
		{"unexpected", "", "ERROR", errors.New(privateText), http.StatusServiceUnavailable, errorJSON("busy", "The server is busy. Try again later.")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newReadFixture(t, func(d *Deps) {
				d.Applications = fixtureApplications{read: func(context.Context, int64, contract.ApplicationFilter, string, int) ([]contract.Application, string, error) {
					return nil, "", tc.err
				}}
			})
			response := f.get(t, detailPath+"/applications"+tc.query, signedAuthorization(ownerID, "en", f.now), "en")
			assertResponse(t, response, tc.status, tc.body)
			record := f.assertBusinessLogs(t, "console request failed")[0]
			if got := string(record["level"]); got != strconv.Quote(tc.level) {
				t.Errorf("log level = %s, want %s", got, tc.level)
			}
			if strings.Contains(f.logs.String(), privateText) {
				t.Error("log contains private error text")
			}
		})
	}
}

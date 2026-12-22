package console

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/INKCR0W/yabot/internal/platform/store"
	"github.com/INKCR0W/yabot/internal/tenant/prefs"
	"github.com/INKCR0W/yabot/internal/tenant/settings"
)

func TestSetLanguageErrors(t *testing.T) {
	const invalid = `{"error":{"code":"invalid","message":"Some fields are invalid."},"fields":{}}`
	for _, tc := range []struct {
		name, body, want string
		writeErr         error
		status           int
	}{
		{"unsupported language", `{"language":"fr"}`, invalid, prefs.ErrInvalidLanguage, 422},
		{"extra field", `{"language":"en","extra":"x"}`, invalid, nil, 422},
		{"missing field", `{}`, invalid, nil, 422},
		{"null language", `{"language":null}`, invalid, nil, 422},
		{"wrong type", `{"language":7}`, invalid, nil, 422},
		{"malformed JSON", `{"language":`, errorJSON("bad_request", "Invalid request."), nil, 400},
		{"write queue full", `{"language":"zh"}`, errorJSON("busy", "The server is busy. Try again later."), store.ErrBusy, 503},
		{"erasure in progress", `{"language":"zh"}`, errorJSON("busy", "The server is busy. Try again later."), prefs.ErrErasing, 503},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newReadFixture(t, func(d *Deps) { d.Prefs = testLanguagePreferences{writeErr: tc.writeErr} })
			response := serveUserDataWrite(t, f, http.MethodPut, "/api/v1/me/language", tc.body, otherUserID)
			assertResponse(t, response, tc.status, tc.want)
		})
	}
}

func TestPersonalLanguagePreferenceLifecycle(t *testing.T) {
	db := openConsoleTestStore(t, append(settings.Migrations(), prefs.Migrations()...))
	f := newConsoleFixture(t, fixtureOptions{settingsStore: db}, func(d *Deps) {
		preferences, err := prefs.New(prefs.Deps{Store: db, Erasure: d.Erasure})
		if err != nil {
			t.Fatal(err)
		}
		if err := preferences.Start(t.Context()); err != nil {
			t.Fatal(err)
		}
		d.Prefs = preferences
		d.UserErasers = append(d.UserErasers, preferences)
	})
	put := func(body, want string) {
		t.Helper()
		assertResponse(t, serveUserDataWrite(t, f, http.MethodPut, "/api/v1/me/language", body, otherUserID), 200, want)
	}
	chats := func(userID int64, want string) {
		t.Helper()
		authorization := signedAuthorization(userID, "zh-CN", f.now)
		assertResponse(t, f.get(t, listPath, authorization, "zh"), 200, want)
	}
	put(`{"language":"en"}`, `{"language":"en"}`)
	chats(otherUserID, `{"chats":[],"shared":[],"maintainer":false,"language":"en"}`)
	chats(otherUserID+1, `{"chats":[],"shared":[],"maintainer":false,"language":""}`)
	put(`{"language":""}`, `{"language":""}`)
	chats(otherUserID, `{"chats":[],"shared":[],"maintainer":false,"language":""}`)
	put(`{"language":"zh"}`, `{"language":"zh"}`)
	assertResponse(t, serveUserDataWrite(t, f, http.MethodPost, "/api/v1/me/delete", `{"confirm":true}`, otherUserID),
		200, `{"ok":true}`)
	chats(otherUserID, `{"chats":[],"shared":[],"maintainer":false,"language":""}`)
}

func serveUserDataWrite(t *testing.T, f *consoleFixture, method, path, body string, userID int64) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), method, path, strings.NewReader(body))
	req.Header.Set("Authorization", signedAuthorization(userID, "en", f.now))
	response := httptest.NewRecorder()
	f.server.Handler().ServeHTTP(response, req)
	return response
}

type testLanguagePreferences struct {
	writeErr error
}

func (testLanguagePreferences) Language(int64) string { return "" }

func (p testLanguagePreferences) SetLanguage(context.Context, int64, string) error {
	return p.writeErr
}

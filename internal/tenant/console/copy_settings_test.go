package console

import (
	"net/http"
	"slices"
	"testing"

	"github.com/INKCR0W/yabot/internal/platform/store"
	"github.com/INKCR0W/yabot/internal/tenant/chats"
	"github.com/INKCR0W/yabot/internal/tenant/settings"
)

const copyURL = settingsURL + "/copy"

func TestCopySettingsToAnotherOwnedChat(t *testing.T) {
	f := newConsoleFixture(t, fixtureOptions{settingsStore: openConsoleTestStore(t, settings.Migrations())}, nil)
	authorization := signedAuthorization(ownerID, "en", f.now)
	assertSettingsSaved(t, f.write(t, http.MethodPut, patchURL, `{"enabled":false}`, defaultETag, authorization), false)

	assertResponse(t, f.write(t, http.MethodPost, copyURL, `{"to":-8}`, "", authorization), http.StatusOK, `{"ok":true}`)
	registry := f.console.deps.Settings
	if got := string(registry.Render(-8, "en").Specs[0].Values["enabled"]); got != "false" {
		t.Errorf("copied value = %s, want false", got)
	}
}

func TestCopySettingsRejections(t *testing.T) {
	var view fixtureChats
	f := newReadFixture(t, func(d *Deps) {
		view = d.Chats.(fixtureChats)
		view[1].OwnerID = otherUserID
	})
	for _, tc := range []struct {
		name, body string
		userID     int64
		status     int
		code, text string
	}{
		{"same chat", `{"to":-1001234567890}`, ownerID, http.StatusBadRequest, "bad_request", "Invalid request."},
		{"no target", `{}`, ownerID, http.StatusBadRequest, "bad_request", "Invalid request."},
		{"malformed", `{"to":"x"}`, ownerID, http.StatusBadRequest, "bad_request", "Invalid request."},
		{"target of another owner", `{"to":-8}`, ownerID, http.StatusForbidden, "forbidden", "Access denied."},
		{"source of another owner", `{"to":-8}`, otherUserID, http.StatusForbidden, "forbidden", "Access denied."},
		{"unknown target", `{"to":-99}`, ownerID, http.StatusForbidden, "forbidden", "Access denied."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			response := f.write(t, http.MethodPost, copyURL, tc.body, "", signedAuthorization(tc.userID, "en", f.now))
			assertResponse(t, response, tc.status, errorJSON(tc.code, tc.text))
		})
	}
	if view[0].State != chats.Active || f.telegramCalls.Load() != 0 {
		t.Errorf("rejected copies made %d Telegram calls", f.telegramCalls.Load())
	}
}

// hookedStore runs before each write once the hook is set.
type hookedStore struct {
	settings.Store
	before func()
}

func (s *hookedStore) Write(op store.Op, done func(error)) error {
	if s.before != nil {
		s.before()
	}
	return s.Store.Write(op, done)
}

func TestCopySettingsStopsWhenEitherChatChangesHands(t *testing.T) {
	for i, changed := range []string{"source", "target"} {
		t.Run(changed, func(t *testing.T) {
			var view fixtureChats
			db := &hookedStore{Store: openConsoleTestStore(t, settings.Migrations())}
			f := newConsoleFixture(t, fixtureOptions{settingsStore: db, transport: func(r *http.Request) (*http.Response, error) {
				return claimMemberResponse(r, "creator")
			}}, func(d *Deps) { view = d.Chats.(fixtureChats) })
			index := slices.IndexFunc(view, func(chat chats.ChatSnapshot) bool { return chat.ChatID == []int64{fixtureChatID, -8}[i] })
			authorization := signedAuthorization(ownerID, "en", f.now)
			assertSettingsSaved(t, f.write(t, http.MethodPut, patchURL, `{"enabled":false}`, defaultETag, authorization), false)
			db.before = func() { view[index].OwnerID = otherUserID }

			assertResponse(t, f.write(t, http.MethodPost, copyURL, `{"to":-8}`, "", authorization), http.StatusForbidden, errorJSON("forbidden", "Access denied."))
			if got := string(f.console.deps.Settings.Render(-8, "en").Specs[0].Values["enabled"]); got != "true" {
				t.Errorf("target value = %s, want it unchanged", got)
			}
		})
	}
}

package console

import (
	"errors"
	"fmt"
	"net/http"
	"path"
	"testing"
	"time"

	"github.com/INKCR0W/yabot/internal/platform/sender"
	"github.com/INKCR0W/yabot/internal/tenant/peerlist"
)

func TestBanFromTheApplicantSheet(t *testing.T) {
	const (
		member        = `{"ok":true,"result":{"status":"member","user":{"id":5}}}`
		administrator = `{"ok":true,"result":{"status":"administrator","user":{"id":5}}}`
		left          = `{"ok":true,"result":{"status":"left","user":{"id":5}}}`
		done          = `{"ok":true,"result":true}`
		noRights      = `{"ok":false,"error_code":400,"description":"Bad Request: not enough rights to restrict members"}`
	)
	for _, tc := range []struct {
		name, target, removal, outcome string
		listed                         bool
	}{
		{"member", member, done, "removed", true},
		{"already outside", left, "", "absent", true},
		{"bot may not remove", member, noRights, "no_permission", true},
		{"administrator", administrator, "", "target_admin", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lists := startConsoleLists(t, openConsoleTestStore(t, peerlist.Migrations()), nil)
			f := newConsoleFixture(t, fixtureOptions{transport: func(r *http.Request) (*http.Response, error) {
				if err := r.ParseMultipartForm(1024); err != nil {
					return nil, err
				}
				if r.FormValue("user_id") == fmt.Sprint(ownerID) {
					return claimMemberResponse(r, "creator")
				}
				switch method := path.Base(r.URL.Path); {
				case method == "getChatMember":
					return telegramTestResponse(tc.target), nil
				case method == "unbanChatMember" && tc.removal != "":
					return telegramTestResponse(tc.removal), nil
				default:
					return nil, fmt.Errorf("unexpected request %s", method)
				}
			}}, func(d *Deps) {
				d.Lists = lists
				outbound := d.Sender
				d.Sender = enqueueFunc(func(req sender.Request) error {
					if wait := time.Until(req.Deadline); req.Method == "unbanChatMember" && wait > 12*time.Second {
						t.Errorf("removal may wait %v, want it to end before the HTTP response does", wait)
					}
					return outbound.Enqueue(req)
				})
			})
			response := f.write(t, http.MethodPost, applicantPath+"5/ban", "", "", signedAuthorization(ownerID, "en", f.now))
			assertResponse(t, response, http.StatusOK, fmt.Sprintf(`{"outcome":%q}`, tc.outcome))
			if listed := lists.Blacklisted(fixtureChatID, 5); listed != tc.listed || (len(f.declined) == 1) != tc.listed {
				t.Errorf("listed = %t, declined applications = %v, want both only if listed is %t", listed, f.declined, tc.listed)
			}
		})
	}
}

func TestBanRequiresTheLiveOwner(t *testing.T) {
	f := newConsoleFixture(t, fixtureOptions{transport: func(r *http.Request) (*http.Response, error) {
		return nil, errors.New("Telegram transport unavailable")
	}}, nil)
	for _, tc := range []struct {
		name, path string
		userID     int64
		status     int
		code, text string
	}{
		{"other user", applicantPath + "5/ban", otherUserID, http.StatusForbidden, "forbidden", "Access denied."},
		{"ownership not confirmed", applicantPath + "5/ban", ownerID, http.StatusServiceUnavailable, "busy", "The server is busy. Try again later."},
		{"invalid target", applicantPath + "0/ban", ownerID, http.StatusBadRequest, "bad_request", "Invalid request."},
		{"target out of range", applicantPath + "4503599627370496/ban", ownerID, http.StatusBadRequest, "bad_request", "Invalid request."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			response := f.write(t, http.MethodPost, tc.path, "", "", signedAuthorization(tc.userID, "en", f.now))
			assertResponse(t, response, tc.status, errorJSON(tc.code, tc.text))
		})
	}
	if len(f.declined) != 0 {
		t.Errorf("rejected bans declined applications %v", f.declined)
	}
}

func TestBanStopsWhenTheChatChangesHands(t *testing.T) {
	var view fixtureChats
	lists := startConsoleLists(t, openConsoleTestStore(t, peerlist.Migrations()), nil)
	f := newConsoleFixture(t, fixtureOptions{transport: func(r *http.Request) (*http.Response, error) {
		if err := r.ParseMultipartForm(1024); err != nil {
			return nil, err
		}
		if r.FormValue("user_id") == fmt.Sprint(ownerID) {
			return claimMemberResponse(r, "creator")
		}
		if method := path.Base(r.URL.Path); method != "getChatMember" {
			t.Errorf("unexpected request %s", method)
		}
		for i := range view {
			view[i].OwnerID = otherUserID
		}
		return telegramTestResponse(`{"ok":true,"result":{"status":"member","user":{"id":5}}}`), nil
	}}, func(d *Deps) {
		d.Lists = lists
		view = d.Chats.(fixtureChats)
	})
	response := f.write(t, http.MethodPost, applicantPath+"5/ban", "", "", signedAuthorization(ownerID, "en", f.now))
	assertResponse(t, response, http.StatusForbidden, errorJSON("forbidden", "Access denied."))
	if lists.Blacklisted(fixtureChatID, 5) || len(f.declined) != 0 {
		t.Errorf("a former owner's ban took effect, declined %v", f.declined)
	}
}

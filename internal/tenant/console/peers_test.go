package console

import (
	"fmt"
	"net/http"
	"path"
	"strings"
	"testing"
)

// memberNameTransport answers getChatMember for the fixture chat by user_id.
func memberNameTransport(t *testing.T, replies map[string]memberReply) transportFunc {
	return func(r *http.Request) (*http.Response, error) {
		if err := r.ParseMultipartForm(1024); err != nil {
			return nil, err
		}
		if method := path.Base(r.URL.Path); method != "getChatMember" || r.FormValue("chat_id") != fmt.Sprint(fixtureChatID) {
			t.Errorf("Telegram request = %s %v, want getChatMember in the listed chat", method, r.Form)
		}
		reply, ok := replies[r.FormValue("user_id")]
		if !ok {
			return nil, fmt.Errorf("unexpected user %s", r.FormValue("user_id"))
		}
		response := telegramTestResponse(reply.body)
		response.StatusCode = reply.status
		return response, nil
	}
}

type memberReply struct {
	status int
	body   string
}

var (
	annMember     = memberReply{http.StatusOK, `{"ok":true,"result":{"status":"member","user":{"id":1,"first_name":"Ann","last_name":"Lee","username":"ann"}}}`}
	leftMember    = memberReply{http.StatusOK, `{"ok":true,"result":{"status":"left","user":{"id":3,"first_name":"Bo","last_name":""}}}`}
	missingMember = memberReply{http.StatusBadRequest, `{"ok":false,"error_code":400,"description":"Bad Request: user not found"}`}
	deactivated   = memberReply{http.StatusForbidden, `{"ok":false,"error_code":403,"description":"Forbidden: user is deactivated"}`}
	telegramDown  = memberReply{http.StatusBadGateway, `{"ok":false,"error_code":502,"description":"Bad Gateway"}`}
)

func TestChatPeerPreview(t *testing.T) {
	for _, tc := range []struct {
		name, userID string
		reply        memberReply
		want         string
		status       int
	}{
		{"found", "1", annMember, `{"id":1,"name":"Ann Lee","username":"ann"}`, http.StatusOK},
		{"left the chat", "3", leftMember, `{"id":3,"name":"Bo","username":""}`, http.StatusOK},
		{"unknown user", "4", missingMember, errorJSON("not_found", "Not found."), http.StatusNotFound},
		{"deactivated account", "5", deactivated, errorJSON("not_found", "Not found."), http.StatusNotFound},
		{"Telegram unavailable", "2", telegramDown, errorJSON("busy", "The server is busy. Try again later."), http.StatusServiceUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newConsoleFixture(t, fixtureOptions{transport: memberNameTransport(t, map[string]memberReply{tc.userID: tc.reply})}, nil)
			response := f.get(t, detailPath+"/peers/"+tc.userID, signedAuthorization(ownerID, "en", f.now), "en")
			assertResponse(t, response, tc.status, tc.want)
			if strings.Contains(f.logs.String(), "Ann") {
				t.Errorf("logs contain the previewed name: %s", f.logs.String())
			}
		})
	}
}

func TestChatPeerPreviewRejectsInvalidRequests(t *testing.T) {
	f := newReadFixture(t, nil)
	owner := signedAuthorization(ownerID, "en", f.now)
	for _, id := range []string{"text", "0", "-1", "1.5", "4503599627370496", "9223372036854775808"} {
		t.Run(id, func(t *testing.T) {
			assertResponse(t, f.get(t, detailPath+"/peers/"+id, owner, "en"), http.StatusBadRequest,
				errorJSON("bad_request", "Invalid request."))
		})
	}
	assertResponse(t, f.get(t, detailPath+"/peers/1", signedAuthorization(otherUserID, "en", f.now), "en"),
		http.StatusForbidden, errorJSON("forbidden", "Access denied."))
	if calls := f.telegramCalls.Load(); calls != 0 {
		t.Errorf("rejected previews triggered %d Telegram calls", calls)
	}
}

func TestChatPeerPreviewRechecksOwnershipAfterLookup(t *testing.T) {
	for _, tc := range []struct {
		name  string
		reply memberReply
	}{
		{"found", annMember},
		{"unknown user", missingMember},
		{"Telegram unavailable", telegramDown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var view fixtureChats
			answer := memberNameTransport(t, map[string]memberReply{"1": tc.reply})
			f := newConsoleFixture(t, fixtureOptions{transport: func(r *http.Request) (*http.Response, error) {
				view[0].OwnerID = otherUserID
				return answer(r)
			}}, func(d *Deps) { view = d.Chats.(fixtureChats) })
			response := f.get(t, detailPath+"/peers/1", signedAuthorization(ownerID, "en", f.now), "en")
			assertResponse(t, response, http.StatusForbidden, errorJSON("forbidden", "Access denied."))
			if calls := f.telegramCalls.Load(); calls != 1 {
				t.Errorf("Telegram calls = %d, want the lookup to run before the recheck", calls)
			}
		})
	}
}

package console

import (
	"context"
	"fmt"
	"net/http"
	"path"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/INKCR0W/yabot/internal/platform/sender"
	"github.com/INKCR0W/yabot/internal/tenant/peerlist"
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

func listedPeers(ids ...int64) listPageOverride {
	return listPageOverride{page: func(context.Context, peerlist.Kind, int64, int64) ([]peerlist.Entry, int64, bool, error) {
		entries := make([]peerlist.Entry, len(ids))
		for i, id := range ids {
			entries[i] = peerlist.Entry{PeerID: id, AddedAt: time.Unix(123, 0)}
		}
		return entries, 0, false, nil
	}}
}

func TestChatListShowsLiveNamesAndLeavesFailuresEmpty(t *testing.T) {
	for _, list := range []string{"blacklist", "operators"} {
		t.Run(list, func(t *testing.T) {
			f := newConsoleFixture(t, fixtureOptions{transport: memberNameTransport(t, map[string]memberReply{
				"1": annMember, "2": telegramDown, "3": leftMember, "4": missingMember,
			})}, func(d *Deps) { d.Lists = listedPeers(1, 2, 3, 4) })
			response := f.get(t, detailPath+"/"+list, signedAuthorization(ownerID, "en", f.now), "en")
			assertResponse(t, response, http.StatusOK, `{"entries":[
				{"id":1,"name":"Ann Lee","username":"ann","added_at":123},
				{"id":2,"name":"","username":"","added_at":123},
				{"id":3,"name":"Bo","username":"","added_at":123},
				{"id":4,"name":"","username":"","added_at":123}
			],"next":null}`)
			if logs := f.logs.String(); strings.Contains(logs, "Ann") || strings.Contains(logs, "ann") {
				t.Errorf("logs contain a listed name: %s", logs)
			}
		})
	}
}

func TestChatListNameLookupsShareOneDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hung := make(chan sender.Request, 1)
		started := time.Now()
		f := newConsoleFixture(t, fixtureOptions{transport: memberNameTransport(t, map[string]memberReply{"1": annMember, "2": annMember})},
			func(d *Deps) {
				d.Lists = listedPeers(1, 2)
				outbound := d.Sender
				d.Sender = enqueueFunc(func(req sender.Request) error {
					if req.Class != sender.Interactive || !req.NoRetry || !req.Deadline.Equal(started.Add(5*time.Second)) {
						t.Errorf("lookup request = %s NoRetry=%t deadline %s", req.Class, req.NoRetry, req.Deadline)
					}
					select {
					case hung <- req:
						return nil
					default:
						return outbound.Enqueue(req)
					}
				})
			})
		response := f.get(t, detailPath+"/blacklist", signedAuthorization(ownerID, "en", f.now), "en")
		if elapsed := time.Since(started); elapsed != 5*time.Second {
			t.Errorf("page returned after %s, want the 5s lookup deadline", elapsed)
		}
		if response.Code != http.StatusOK || strings.Count(response.Body.String(), `"name":""`) != 1 {
			t.Errorf("response = %d %s, want one name and one empty entry", response.Code, response.Body)
		}
		(<-hung).Done(sender.Result{})
	})
}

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

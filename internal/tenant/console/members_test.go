package console

import (
	"fmt"
	"net/http"
	"path"
	"testing"
	"testing/synctest"
	"time"

	"github.com/INKCR0W/yabot/internal/platform/sender"
)

const membersPath = detailPath + "/members"

func TestMemberCountRequiresViewBeforeAndAfterLookup(t *testing.T) {
	var view fixtureChats
	f := newConsoleFixture(t, fixtureOptions{transport: func(r *http.Request) (*http.Response, error) {
		view[0].OwnerID = otherUserID
		return telegramTestResponse(`{"ok":true,"result":328}`), nil
	}}, func(d *Deps) { view = d.Chats.(fixtureChats) })
	for i, user := range []int64{otherUserID, ownerID} {
		response := f.get(t, membersPath, signedAuthorization(user, "en", f.now), "en")
		assertResponse(t, response, http.StatusForbidden, errorJSON("forbidden", "Access denied."))
		if got := f.enqueues.Load(); int(got) != i {
			t.Fatalf("enqueues = %d, want %d", got, i)
		}
	}
}

func TestMemberCountUsesLiveTelegramResults(t *testing.T) {
	for _, tc := range []struct {
		name   string
		reply  memberReply
		status int
		want   string
	}{
		{"success", memberReply{200, `{"ok":true,"result":123}`}, 200, `{"count":123}`},
		{"missing chat", memberReply{400, `{"ok":false,"error_code":400,"description":"Bad Request: chat not found"}`}, 404, errorJSON("not_found", "Not found.")},
		{"unavailable", telegramDown, 503, errorJSON("busy", "The server is busy. Try again later.")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newConsoleFixture(t, fixtureOptions{transport: func(r *http.Request) (*http.Response, error) {
				if err := r.ParseMultipartForm(1024); err != nil {
					return nil, err
				}
				if path.Base(r.URL.Path) != "getChatMemberCount" || r.FormValue("chat_id") != fmt.Sprint(fixtureChatID) {
					t.Errorf("unexpected Telegram request: %s %v", path.Base(r.URL.Path), r.Form)
				}
				resp := telegramTestResponse(tc.reply.body)
				resp.StatusCode = tc.reply.status
				return resp, nil
			}}, nil)
			for range 2 {
				assertResponse(t, f.get(t, membersPath, signedAuthorization(ownerID, "en", f.now), "en"), tc.status, tc.want)
			}
			if calls := f.telegramCalls.Load(); calls != 2 {
				t.Errorf("Telegram calls = %d, want 2", calls)
			}
		})
	}
}

func TestMemberCountStopsWaitingForQueuedRequest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started := time.Now()
		var pending sender.Request
		f := newReadFixture(t, func(d *Deps) {
			d.Sender = enqueueFunc(func(req sender.Request) error { pending = req; return nil })
		})
		response := f.get(t, membersPath, signedAuthorization(ownerID, "en", f.now), "en")
		assertResponse(t, response, 503, errorJSON("busy", "The server is busy. Try again later."))
		if elapsed := time.Since(started); elapsed != 5*time.Second || !pending.Deadline.Equal(time.Now()) {
			t.Errorf("waited %v, request deadline %v", elapsed, pending.Deadline)
		}
		if pending.Method != "getChatMemberCount" || pending.ChatID != fixtureChatID || pending.Class != sender.Interactive {
			t.Errorf("queued %s for %d as %v", pending.Method, pending.ChatID, pending.Class)
		}
		pending.Done(sender.Result{})
	})
}

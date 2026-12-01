package console

import (
	"fmt"
	"net/http"
	"path"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/INKCR0W/yabot/internal/platform/sender"
	"github.com/INKCR0W/yabot/internal/tenant/chats"
)

func TestProbeAcrossCreatorErasureRejectsOldOwnerWrites(t *testing.T) {
	for _, tc := range []struct {
		name, method, url, body, etag string
	}{
		{"purge", http.MethodPost, detailPath + "/purge", `{"confirm":"Main room"}`, ""},
		{"settings", http.MethodPut, settingsURL + "/general", `{"language":"en"}`, persistedGeneralETag},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checking, releaseCheck := make(chan struct{}), make(chan struct{})
			readingAdmins, releaseAdmins := make(chan struct{}), make(chan struct{})
			probeQueued := make(chan struct{})
			finishCheck := sync.OnceFunc(func() { close(releaseCheck) })
			finishAdmins := sync.OnceFunc(func() { close(releaseAdmins) })
			defer finishCheck()
			defer finishAdmins()
			var leaveRequests atomic.Int64

			f := newLivePatchFixture(t, persistedGeneralETag, nil, func(r *http.Request) (*http.Response, error) {
				switch method := path.Base(r.URL.Path); method {
				case "getChat":
					return telegramTestResponse(`{"ok":true,"result":{"type":"supergroup","title":"Main room"}}`), nil
				case "getChatMember":
					if err := r.ParseMultipartForm(1024); err != nil {
						return nil, err
					}
					switch user := r.Form.Get("user_id"); user {
					case strconv.Itoa(ownerID):
						return holdTelegramTestResponse(r.Context(), checking, releaseCheck, publicOwnerResponse)
					case strconv.Itoa(otherUserID):
						return claimCreatorResponse(), nil
					case "123":
						return telegramTestResponse(`{"ok":true,"result":{"status":"administrator","user":{"id":123},"can_invite_users":true}}`), nil
					default:
						return nil, fmt.Errorf("unexpected Telegram user %q", user)
					}
				case "getChatAdministrators":
					body := fmt.Sprintf(`{"ok":true,"result":[{"status":"creator","user":{"id":%d}}]}`, otherUserID)
					return holdTelegramTestResponse(r.Context(), readingAdmins, releaseAdmins, body)
				default:
					return nil, fmt.Errorf("unexpected Telegram method %q", method)
				}
			}, func(d *chats.Deps) {
				outbound := d.Sender
				d.Sender = enqueueFunc(func(req sender.Request) error {
					switch req.Method {
					case "getChatAdministrators":
						done := req.Done
						req.Done = func(result sender.Result) {
							done(result)
							close(probeQueued)
						}
					case "leaveChat":
						leaveRequests.Add(1)
					}
					return outbound.Enqueue(req)
				})
			})

			edited, editDone := f.startRequest(t, ownerID, tc.method, tc.url, tc.body, tc.etag)
			f.await(t, checking, "old owner's live confirmation")
			if n, err := f.tasks["chats_probe"](f.ctx); err != nil || n != 1 {
				t.Fatalf("periodic Probe = (%d, %v), want (1, nil)", n, err)
			}
			f.await(t, readingAdmins, "Probe administrator lookup")
			erased, eraseDone := f.startRequest(t, otherUserID, http.MethodPost, deleteURL, `{"confirm":true}`, "")
			f.await(t, eraseDone, "creator's erasure")
			assertResponse(t, erased, http.StatusOK, `{"ok":true}`)
			finishAdmins()
			f.await(t, probeQueued, "Probe completion to queue on the shard")
			f.settleChatWrites(t)

			finishCheck()
			f.await(t, editDone, "old owner's response")
			assertResponse(t, edited, http.StatusForbidden, errorJSON("forbidden", "Access denied."))
			assertClaimOwner(t, f.chats, f.db, 0)
			assertPurgePreservesStoredChat(t, f, chats.Active, 0, "Main room", 0)
			if got := leaveRequests.Load(); got != 0 {
				t.Errorf("leaveChat submissions = %d, want 0", got)
			}

			claimed, claimDone := f.startRequest(t, otherUserID, http.MethodPost, detailPath+"/claim", `{}`, "")
			f.await(t, claimDone, "creator's new claim")
			if claimed.Code != http.StatusOK {
				t.Fatalf("claim = %d %s, want 200", claimed.Code, claimed.Body)
			}
			assertClaimOwner(t, f.chats, f.db, otherUserID)
		})
	}
}

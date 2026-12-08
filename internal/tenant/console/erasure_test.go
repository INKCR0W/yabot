package console

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path"
	"sync/atomic"
	"testing"

	"github.com/VictoriaMetrics/metrics"

	"github.com/INKCR0W/yabot/internal/platform/sender"
	"github.com/INKCR0W/yabot/internal/platform/store"
	"github.com/INKCR0W/yabot/internal/tenant/chats"
	"github.com/INKCR0W/yabot/internal/tenant/contract"
	"github.com/INKCR0W/yabot/internal/tenant/settings"
)

func TestNewRequiresDependencies(t *testing.T) {
	for _, tc := range []struct {
		name   string
		remove func(*Deps)
	}{
		{"erasure gate", func(d *Deps) { d.Erasure = nil }},
		{"maintainer predicate", func(d *Deps) { d.Maintainer = nil }},
		{"language preferences", func(d *Deps) { d.Prefs = nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			newReadFixture(t, func(deps *Deps) {
				missing := *deps
				tc.remove(&missing)
				c, err := New(missing)
				if c != nil || err == nil {
					t.Fatalf("New without %s = (%p, %v), want nil console and an error", tc.name, c, err)
				}
			})
		})
	}
}

func TestDeleteUserMasksSettingsDuringFirstEraser(t *testing.T) {
	settingsErased, release := make(chan struct{}), make(chan struct{})
	f := newLivePatchFixture(t, persistedGeneralETag, func(chatsEraser, settingsEraser contract.UserEraser) []contract.UserEraser {
		pausedSettings := eraseFunc(func(ctx context.Context, userID int64) error {
			if err := settingsEraser.DeleteUser(ctx, userID); err != nil {
				return err
			}
			close(settingsErased)
			select {
			case <-release:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		})
		return []contract.UserEraser{pausedSettings, chatsEraser}
	}, confirmPublicOwner)

	deleted, deleteDone := f.startRequest(t, ownerID, http.MethodPost, deleteURL, `{"confirm":true}`, "")
	f.await(t, settingsErased, "settings erasure to commit")
	f.assertGeneralPatchActor(t, "zh-Hans", sql.NullInt64{})
	assertClaimOwner(t, f.chats, f.db, ownerID)

	saved, saveDone := f.startRequest(t, ownerID, http.MethodPut, settingsURL+"/general", `{"language":"en"}`, persistedGeneralETag)
	f.await(t, saveDone, "save response during settings erasure")
	etag := requireGeneralPatchETag(t, saved, persistedGeneralETag)

	close(release)
	f.await(t, deleteDone, "user erasure response")
	assertResponse(t, deleted, http.StatusOK, `{"ok":true}`)
	f.assertSettingsIdentityErased(t, etag, "en", 2)
}

func TestDeleteUserBlocksClaimsAndMasksSettingsBetweenErasers(t *testing.T) {
	for _, tc := range []struct {
		name          string
		settingsFirst bool
	}{
		{name: "settings then chats", settingsFirst: true},
		{name: "chats then settings"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			between, release := make(chan struct{}), make(chan struct{})
			var telegramCalls atomic.Int64
			f := newLivePatchFixture(t, persistedGeneralETag, func(chatsEraser, settingsEraser contract.UserEraser) []contract.UserEraser {
				first, second := chatsEraser, settingsEraser
				if tc.settingsFirst {
					first, second = settingsEraser, chatsEraser
				}
				return []contract.UserEraser{first, eraseFunc(func(ctx context.Context, userID int64) error {
					close(between)
					select {
					case <-release:
						return second.DeleteUser(ctx, userID)
					case <-ctx.Done():
						return ctx.Err()
					}
				})}
			}, func(r *http.Request) (*http.Response, error) {
				telegramCalls.Add(1)
				return confirmPublicOwner(r)
			})
			deleted, deleteDone := f.startRequest(t, ownerID, http.MethodPost, deleteURL, `{"confirm":true}`, "")
			f.await(t, between, "first eraser to finish")

			claimed, claimDone := f.startRequest(t, ownerID, http.MethodPost, detailPath+"/claim", `{}`, "")
			f.await(t, claimDone, "claim response between erasers")
			assertResponse(t, claimed, http.StatusServiceUnavailable, errorJSON("busy", "The server is busy. Try again later."))
			if got := telegramCalls.Load(); got != 0 {
				t.Fatalf("claim called Telegram %d times during erasure", got)
			}
			wantOwner := int64(0)
			if tc.settingsFirst {
				wantOwner = ownerID
			}
			assertClaimOwner(t, f.chats, f.db, wantOwner)

			saved, saveDone := f.startRequest(t, ownerID, http.MethodPut, settingsURL+"/general", `{"language":"en"}`, persistedGeneralETag)
			f.await(t, saveDone, "save response between erasers")
			wantETag, wantLanguage, wantAuditRows := persistedGeneralETag, "zh-Hans", 1
			if tc.settingsFirst {
				wantETag = requireGeneralPatchETag(t, saved, persistedGeneralETag)
				wantLanguage, wantAuditRows = "en", 2
				f.assertGeneralPatchActor(t, wantLanguage, sql.NullInt64{})
			} else {
				assertResponse(t, saved, http.StatusForbidden, errorJSON("forbidden", "Access denied."))
			}

			close(release)
			f.await(t, deleteDone, "user erasure response")
			assertResponse(t, deleted, http.StatusOK, `{"ok":true}`)
			f.assertSettingsIdentityErased(t, wantETag, wantLanguage, wantAuditRows)
		})
	}
}

func TestDeleteUserBlocksProbeStartedBetweenErasersFromRestoringOwner(t *testing.T) {
	for _, tc := range []struct {
		name           string
		settingsFirst  bool
		applyBeforeEnd bool
	}{
		{name: "chats then settings with result during deletion", applyBeforeEnd: true},
		{name: "chats then settings with result after deletion"},
		{name: "settings then chats with result during deletion", settingsFirst: true, applyBeforeEnd: true},
		{name: "settings then chats with result after deletion", settingsFirst: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			between, releaseSecond := make(chan struct{}), make(chan struct{})
			adminsStarted, releaseAdmins := make(chan struct{}), make(chan struct{})
			probeQueued := make(chan struct{})
			chatMetrics := metrics.NewSet()
			f := newLivePatchFixture(t, persistedGeneralETag, func(chatsEraser, settingsEraser contract.UserEraser) []contract.UserEraser {
				first, second := chatsEraser, settingsEraser
				if tc.settingsFirst {
					first, second = settingsEraser, chatsEraser
				}
				return []contract.UserEraser{first, eraseFunc(func(ctx context.Context, userID int64) error {
					close(between)
					select {
					case <-releaseSecond:
						return second.DeleteUser(ctx, userID)
					case <-ctx.Done():
						return ctx.Err()
					}
				})}
			}, func(r *http.Request) (*http.Response, error) {
				switch method := path.Base(r.URL.Path); method {
				case "getChat":
					return telegramTestResponse(fmt.Sprintf(`{"ok":true,"result":{"id":%d,"type":"supergroup","title":"Refreshed room"}}`, fixtureChatID)), nil
				case "getChatMember":
					return telegramTestResponse(`{"ok":true,"result":{"status":"administrator","user":{"id":123},"can_invite_users":true}}`), nil
				case "getChatAdministrators":
					creator := fmt.Sprintf(`{"ok":true,"result":[{"status":"creator","user":{"id":%d}}]}`, ownerID)
					return holdTelegramTestResponse(r.Context(), adminsStarted, releaseAdmins, creator)
				default:
					return nil, fmt.Errorf("unexpected Telegram method %q", method)
				}
			}, func(deps *chats.Deps) {
				deps.Metrics = chatMetrics
				actual := deps.Sender
				deps.Sender = enqueueFunc(func(req sender.Request) error {
					if req.Method == "getChatAdministrators" {
						done := req.Done
						req.Done = func(result sender.Result) {
							done(result)
							close(probeQueued)
						}
					}
					return actual.Enqueue(req)
				})
			})

			deleted, deleteDone := f.startRequest(t, ownerID, http.MethodPost, deleteURL, `{"confirm":true}`, "")
			f.await(t, between, "first eraser to finish")
			if n, err := f.tasks["chats_probe"](f.ctx); err != nil || n != 1 {
				t.Fatalf("periodic Probe submitted %d chats, err=%v, want one submission", n, err)
			}
			f.await(t, adminsStarted, "Probe to request administrators between erasers")
			applyProbe := func() {
				close(releaseAdmins)
				f.await(t, probeQueued, "Probe completion to queue on the shard")
				f.settleChatWrites(t)
				if got := chatMetrics.GetOrCreateCounter(`yabot_chats_probe_total{trigger="periodic",outcome="ok"}`).Get(); got != 1 {
					t.Fatalf("successful periodic probes = %d, want 1", got)
				}
			}
			if tc.applyBeforeEnd {
				applyProbe()
				wantOwner := int64(0)
				if tc.settingsFirst {
					wantOwner = ownerID
				}
				assertClaimOwner(t, f.chats, f.db, wantOwner)
			}
			close(releaseSecond)
			f.await(t, deleteDone, "user erasure response")
			assertResponse(t, deleted, http.StatusOK, `{"ok":true}`)
			if !tc.applyBeforeEnd {
				applyProbe()
			}
			assertClaimOwner(t, f.chats, f.db, 0)
		})
	}
}

func TestDeleteUserFailureAllowsLaterPublicSettingsSave(t *testing.T) {
	f := newLivePatchFixture(t, persistedGeneralETag, func(chatsEraser, settingsEraser contract.UserEraser) []contract.UserEraser {
		return []contract.UserEraser{settingsEraser, eraseFunc(func(context.Context, int64) error {
			return store.ErrBusy
		}), chatsEraser}
	}, confirmPublicOwner)
	deleted, deleteDone := f.startRequest(t, ownerID, http.MethodPost, deleteURL, `{"confirm":true}`, "")
	f.await(t, deleteDone, "failed user erasure response")
	assertResponse(t, deleted, http.StatusServiceUnavailable, errorJSON("busy", "The server is busy. Try again later."))

	saved, saveDone := f.startRequest(t, ownerID, http.MethodPut, settingsURL+"/general", `{"language":"en"}`, persistedGeneralETag)
	f.await(t, saveDone, "save response after failed user erasure")
	requireGeneralPatchETag(t, saved, persistedGeneralETag)
	f.assertGeneralPatchActor(t, "en", sql.NullInt64{Int64: ownerID, Valid: true})
}

func TestOverlappingDeleteUserFailureKeepsSettingsAnonymous(t *testing.T) {
	for _, tc := range []struct {
		name          string
		settingsFirst bool
	}{
		{name: "settings then chats", settingsFirst: true},
		{name: "chats then settings"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			entered, release := make(chan struct{}), make(chan struct{})
			var calls atomic.Int32
			f := newLivePatchFixture(t, persistedGeneralETag, func(chatsEraser, settingsEraser contract.UserEraser) []contract.UserEraser {
				first, second := chatsEraser, settingsEraser
				if tc.settingsFirst {
					first, second = settingsEraser, chatsEraser
				}
				return []contract.UserEraser{eraseFunc(func(ctx context.Context, userID int64) error {
					if calls.Add(1) != 1 {
						return store.ErrBusy
					}
					close(entered)
					select {
					case <-release:
						return first.DeleteUser(ctx, userID)
					case <-ctx.Done():
						return ctx.Err()
					}
				}), second}
			}, confirmPublicOwner)

			first, firstDone := f.startRequest(t, ownerID, http.MethodPost, deleteURL, `{"confirm":true}`, "")
			f.await(t, entered, "first deletion to enter the first eraser")
			failed, failedDone := f.startRequest(t, ownerID, http.MethodPost, deleteURL, `{"confirm":true}`, "")
			f.await(t, failedDone, "overlapping deletion to fail")
			assertResponse(t, failed, http.StatusServiceUnavailable, errorJSON("busy", "The server is busy. Try again later."))
			if got := calls.Load(); got != 2 {
				t.Fatalf("first eraser calls = %d, want 2", got)
			}
			assertClaimOwner(t, f.chats, f.db, ownerID)

			saved, saveDone := f.startRequest(t, ownerID, http.MethodPut, settingsURL+"/general", `{"language":"en"}`, persistedGeneralETag)
			f.await(t, saveDone, "save response while the first deletion is blocked")
			etag := requireGeneralPatchETag(t, saved, persistedGeneralETag)
			f.assertGeneralPatchActor(t, "en", sql.NullInt64{})

			close(release)
			f.await(t, firstDone, "first deletion response")
			assertResponse(t, first, http.StatusOK, `{"ok":true}`)
			f.assertSettingsIdentityErased(t, etag, "en", 2)
		})
	}
}

func confirmPublicOwner(r *http.Request) (*http.Response, error) {
	if method := path.Base(r.URL.Path); method != "getChatMember" {
		return nil, fmt.Errorf("unexpected Telegram method %q", method)
	}
	return telegramTestResponse(publicOwnerResponse), nil
}

func requireGeneralPatchETag(t *testing.T, response *httptest.ResponseRecorder, previous string) string {
	t.Helper()
	if response.Code != http.StatusOK {
		t.Fatalf("save response = %d %s, want 200", response.Code, response.Body)
	}
	var result settings.PatchResult
	if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if result.ETag == "" || result.ETag == previous {
		t.Fatalf("save response etag = %q, want a new etag", result.ETag)
	}
	return result.ETag
}

func (f *livePatchFixture) assertGeneralPatchActor(t *testing.T, language string, want sql.NullInt64) {
	t.Helper()
	var updatedBy, actor sql.NullInt64
	if err := f.db.Read().QueryRowContext(f.ctx, `SELECT s.updated_by, a.actor
		FROM chat_settings s JOIN settings_audit a USING (chat_id, feature)
		WHERE s.chat_id = ? AND s.feature = 'general'
		AND json_extract(s.data, '$.language') = ? AND json_extract(a.diff, '$.language.new') = ?`, fixtureChatID, language, language).
		Scan(&updatedBy, &actor); err != nil {
		t.Fatalf("read saved setting and its audit row: %v", err)
	}
	if updatedBy != want || actor != want {
		t.Errorf("saved setting updated_by=%v, audit actor=%v; want %v for both", updatedBy, actor, want)
	}
}

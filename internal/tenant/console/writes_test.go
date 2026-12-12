package console

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/INKCR0W/yabot/internal/platform/store"
	"github.com/INKCR0W/yabot/internal/tenant/authz"
	"github.com/INKCR0W/yabot/internal/tenant/chats"
	"github.com/INKCR0W/yabot/internal/tenant/contract"
	"github.com/INKCR0W/yabot/internal/tenant/settings"
)

const (
	fixtureChatID = -1001234567890
	patchURL      = settingsURL + "/guard"
	deleteURL     = "/api/v1/me/delete"
	defaultETag   = "\"0\""
)

func TestPatchSettingsFailures(t *testing.T) {
	for _, tc := range []struct {
		name, path, ifMatch, body, want string
		userID                          int64
		status, patchCalls              int
		transport                       transportFunc
	}{
		{
			name: "etag conflict", path: patchURL, ifMatch: `"stale"`, body: `{"enabled":false}`,
			userID: ownerID, status: 409, patchCalls: 1, want: errorJSON("conflict", "内容已有变化，请刷新后重试。"),
		},
		{
			name: "localized field failures", path: patchURL, ifMatch: defaultETag,
			body:   `{"enabled":"yes","mode":"strict","unexpected":1}`,
			userID: ownerID, status: 422, patchCalls: 1,
			want: `{"error":{"code":"invalid","message":"部分字段无效。"},"fields":{
				"enabled":{"code":"invalid_value","message":"请输入有效值。"},
				"unexpected":{"code":"unknown_key","message":"无法识别此设置项。"}
			}}`,
		},
		{
			name: "missing If-Match", path: patchURL, body: `{"enabled":false}`,
			userID: ownerID, status: 400, want: errorJSON("bad_request", "请求格式无效。"),
		},
		{
			name: "blank If-Match", path: patchURL, ifMatch: "  ", body: `{"enabled":false}`,
			userID: ownerID, status: 400, want: errorJSON("bad_request", "请求格式无效。"),
		},
		{
			name: "malformed JSON", path: patchURL, ifMatch: defaultETag, body: `{"enabled":`,
			userID: ownerID, status: 400, want: errorJSON("bad_request", "请求格式无效。"),
		},
		{
			name: "null body", path: patchURL, ifMatch: defaultETag, body: "null",
			userID: ownerID, status: 400, want: errorJSON("bad_request", "请求格式无效。"),
		},
		{
			name: "array body", path: patchURL, ifMatch: defaultETag, body: "[]",
			userID: ownerID, status: 400, want: errorJSON("bad_request", "请求格式无效。"),
		},
		{
			name: "multiple JSON values", path: patchURL, ifMatch: defaultETag, body: "{} {}",
			userID: ownerID, status: 400, want: errorJSON("bad_request", "请求格式无效。"),
		},
		{
			name: "body overflow after valid object", path: patchURL, ifMatch: defaultETag,
			body: "{}" + strings.Repeat(" ", 64<<10), userID: ownerID, status: 400,
			want: errorJSON("bad_request", "请求格式无效。"),
		},
		{
			name: "unknown feature", path: settingsURL + "/unknown", ifMatch: defaultETag, body: "{}",
			userID: ownerID, status: 404, want: errorJSON("not_found", "未找到所请求的资源。"),
		},
		{
			name: "chat ID overflows int64", path: "/api/v1/chats/9223372036854775808/settings/guard",
			ifMatch: defaultETag, body: "{}", userID: ownerID, status: 400,
			want: errorJSON("bad_request", "请求格式无效。"),
		},
		{
			name: "different user", path: patchURL, ifMatch: defaultETag, body: `{"enabled":false}`,
			userID: otherUserID, status: 403, want: errorJSON("forbidden", "没有访问权限。"),
		},
		{
			name: "live check unavailable", path: patchURL, ifMatch: defaultETag, body: `{"enabled":false}`,
			userID: ownerID, status: 503, want: errorJSON("busy", "服务器繁忙，请稍后重试。"),
			transport: func(*http.Request) (*http.Response, error) {
				return nil, errors.New("Telegram unreachable")
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var patcher *patchRecorder
			f := newConsoleFixture(t, fixtureOptions{transport: tc.transport}, func(d *Deps) {
				patcher = &patchRecorder{Registry: d.Settings.(*settings.Registry)}
				d.Settings = patcher
			})
			w := f.write(t, http.MethodPut, tc.path, tc.body, tc.ifMatch, signedAuthorization(tc.userID, "zh-Hans", f.now))
			assertResponse(t, w, tc.status, tc.want)
			if got := patcher.calls; got != tc.patchCalls {
				t.Errorf("Patch calls = %d, want %d", got, tc.patchCalls)
			}
			if tc.transport != nil && f.telegramCalls.Load() != 1 {
				t.Errorf("Telegram calls = %d, want 1", f.telegramCalls.Load())
			}
		})
	}
}

func TestPatchSettingsAcceptsEmptyObject(t *testing.T) {
	f := newReadFixture(t, nil)
	w := f.write(t, http.MethodPut, patchURL, "{}", " "+defaultETag+" ", signedAuthorization(ownerID, "en", f.now))
	assertResponse(t, w, 200, `{"etag":"\"0\"","values":{"enabled":true,"mode":"strict"}}`)
}

func TestPatchSettingsRechecksMembershipAfterLiveAuthorization(t *testing.T) {
	const epoch = 12
	for _, tc := range []struct {
		name    string
		state   chats.ChatState
		epoch   uint64
		canSave bool
	}{
		{name: "degraded with same membership", state: chats.Degraded, epoch: epoch, canSave: true},
		{name: "onboarding with same membership", state: chats.Onboarding, epoch: epoch},
		{name: "removed with same membership", state: chats.Removed, epoch: epoch},
		{name: "active with new membership", state: chats.Active, epoch: epoch + 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var view fixtureChats
			f := newConsoleFixture(t, fixtureOptions{
				settingsStore: openConsoleTestStore(t, settings.Migrations()),
				transport: func(r *http.Request) (*http.Response, error) {
					view[0].State = tc.state
					view[0].MemberEpoch = tc.epoch
					return claimMemberResponse(r, "creator")
				},
			}, func(d *Deps) {
				view = d.Chats.(fixtureChats)
				view[0].MemberEpoch = epoch
			})
			response := f.write(t, http.MethodPut, patchURL, `{"enabled":false}`, defaultETag, signedAuthorization(ownerID, "en", f.now))
			if tc.canSave {
				assertSettingsSaved(t, response, false)
				return
			}
			assertResponse(t, response, http.StatusForbidden, errorJSON("forbidden", "Access denied."))
		})
	}
}

func TestPatchSettingsRejectsRemovalWhileWriteIsQueued(t *testing.T) {
	db := openConsoleTestStore(t, settings.Migrations())
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	writerPaused, releaseWriter := make(chan struct{}), make(chan struct{})
	resumeWriter := sync.OnceFunc(func() { close(releaseWriter) })
	defer resumeWriter()
	blockerDone := make(chan error, 1)
	if err := db.Write(func(*sql.Tx) error {
		close(writerPaused)
		<-releaseWriter
		return nil
	}, func(err error) { blockerDone <- err }); err != nil {
		t.Fatalf("enqueue blocking write: %v", err)
	}
	select {
	case <-writerPaused:
	case err := <-blockerDone:
		t.Fatalf("blocking write finished before pausing the writer: %v", err)
	case <-ctx.Done():
		t.Fatalf("wait for writer to pause: %v", ctx.Err())
	}

	var view fixtureChats
	queued := false
	f := newConsoleFixture(t, fixtureOptions{settingsStore: queueObservedStore{
		Store: db,
		onQueued: func() {
			queued = true
			view[0].State = chats.Removed
			resumeWriter()
		},
	}}, func(d *Deps) {
		view = d.Chats.(fixtureChats)
	})
	req := httptest.NewRequestWithContext(ctx, http.MethodPut, patchURL, strings.NewReader(`{"enabled":false}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("If-Match", defaultETag)
	req.Header.Set("Authorization", signedAuthorization(ownerID, "en", f.now))
	response := httptest.NewRecorder()
	f.server.Handler().ServeHTTP(response, req)
	if !queued {
		t.Fatalf("settings write did not reach the queue: %d %s", response.Code, response.Body)
	}
	select {
	case err := <-blockerDone:
		if err != nil {
			t.Fatalf("blocking write: %v", err)
		}
	case <-ctx.Done():
		t.Fatalf("wait for blocking write: %v", ctx.Err())
	}

	var settingsRows, auditRows int
	if err := db.Read().QueryRowContext(ctx, `SELECT
		(SELECT count(*) FROM chat_settings), (SELECT count(*) FROM settings_audit)`).
		Scan(&settingsRows, &auditRows); err != nil {
		t.Fatal(err)
	}
	if settingsRows != 0 || auditRows != 0 {
		t.Errorf("chat_settings rows = %d, settings_audit rows = %d; want both zero", settingsRows, auditRows)
	}
	assertResponse(t, response, http.StatusForbidden, errorJSON("forbidden", "Access denied."))
}

func TestSettingsAuditFollowsLiveOwnerAnonymity(t *testing.T) {
	db := openConsoleTestStore(t, settings.Migrations())
	var anonymous atomic.Bool
	anonymous.Store(true)
	var operations []authz.Op
	f := newConsoleFixture(t, fixtureOptions{
		settingsStore: db,
		transport: func(r *http.Request) (*http.Response, error) {
			if !strings.HasSuffix(r.URL.Path, "/getChatMember") {
				return nil, errors.New("unexpected Telegram method")
			}
			if err := r.ParseMultipartForm(4 << 10); err != nil {
				return nil, err
			}
			if r.Form.Get("chat_id") != "-1001234567890" || r.Form.Get("user_id") != "42" {
				return nil, errors.New("unexpected Telegram member lookup")
			}
			body := fmt.Sprintf(`{"ok":true,"result":{"status":"creator","user":{"id":42},"is_anonymous":%t}}`, anonymous.Load())
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
		},
	}, func(d *Deps) {
		d.Authz = authorizeRecorder{Authz: d.Authz.(*authz.Authz), record: func(userID, chatID int64, group string, op authz.Op) {
			operations = append(operations, op)
			if userID != ownerID || chatID != fixtureChatID || group != "moderation" {
				t.Errorf("Authorize(%d, %d, %q), want owner, target chat and Spec permission group", userID, chatID, group)
			}
		}}
	})
	authorization := signedAuthorization(ownerID, "en", f.now)
	first := f.write(t, http.MethodPut, patchURL, `{"enabled":false}`, defaultETag, authorization)
	firstETag := assertSettingsSaved(t, first, false)
	assertUpdatedBy(t, db, sql.NullInt64{})

	anonymous.Store(false)
	second := f.write(t, http.MethodPut, patchURL, `{"enabled":true}`, firstETag, authorization)
	secondETag := assertSettingsSaved(t, second, true)
	if secondETag == firstETag {
		t.Errorf("second write reused etag %q", secondETag)
	}
	assertUpdatedBy(t, db, sql.NullInt64{Int64: ownerID, Valid: true})
	if f.telegramCalls.Load() != 2 || !slices.Equal(operations, []authz.Op{authz.Edit, authz.Edit}) {
		t.Errorf("Telegram calls = %d, authorization operations = %v, want two live Edits", f.telegramCalls.Load(), operations)
	}

	rows, err := db.Read().QueryContext(t.Context(), `SELECT actor FROM settings_audit WHERE chat_id=? AND feature=? ORDER BY id`, fixtureChatID, "guard")
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := rows.Close(); err != nil {
			t.Error(err)
		}
	}()
	var actors []sql.NullInt64
	for rows.Next() {
		var actor sql.NullInt64
		if err := rows.Scan(&actor); err != nil {
			t.Fatal(err)
		}
		actors = append(actors, actor)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if want := []sql.NullInt64{{}, {Int64: ownerID, Valid: true}}; !slices.Equal(actors, want) {
		t.Errorf("audit actors = %+v, want %+v", actors, want)
	}
}

func TestPurgeConfirmationAndResults(t *testing.T) {
	const missingChatID = -9
	const epoch = 19
	for _, tc := range []struct {
		name, body, want string
		status           int
		userID, chatID   int64
		purgeErr         error
		wantPurge        bool
	}{
		{"different title", `{"confirm":"Main Room"}`, errorJSON("bad_request", "Invalid request."), 400, ownerID, fixtureChatID, nil, false},
		{"leading whitespace", `{"confirm":" Main room"}`, errorJSON("bad_request", "Invalid request."), 400, ownerID, fixtureChatID, nil, false},
		{"missing title", `{}`, errorJSON("bad_request", "Invalid request."), 400, ownerID, fixtureChatID, nil, false},
		{"extra field", `{"confirm":"Main room","extra":""}`, errorJSON("bad_request", "Invalid request."), 400, ownerID, fixtureChatID, nil, false},
		{"wrong type", `{"confirm":true}`, errorJSON("bad_request", "Invalid request."), 400, ownerID, fixtureChatID, nil, false},
		{"authorization denied", `{"confirm":"Main room"}`, errorJSON("forbidden", "Access denied."), 403, otherUserID, fixtureChatID, nil, false},
		{"non-owner with different title", `{"confirm":"Main Room"}`, errorJSON("forbidden", "Access denied."), 403, otherUserID, fixtureChatID, nil, false},
		{"unknown chat", `{"confirm":"Any room"}`, errorJSON("forbidden", "Access denied."), 403, ownerID, missingChatID, nil, false},
		{"purge accepted", `{"confirm":"Main room"}`, `{"ok":true}`, 202, ownerID, fixtureChatID, nil, true},
		{"membership changed", `{"confirm":"Main room"}`, errorJSON("conflict", "The content has changed. Refresh and try again."), 409, ownerID, fixtureChatID, chats.ErrMembershipChanged, true},
		{"owner changed", `{"confirm":"Main room"}`, errorJSON("forbidden", "Access denied."), 403, ownerID, fixtureChatID, chats.ErrForbidden, true},
		{"queue busy", `{"confirm":"Main room"}`, errorJSON("busy", "The server is busy. Try again later."), 503, ownerID, fixtureChatID, chats.ErrBusy, true},
		{"request timed out", `{"confirm":"Main room"}`, errorJSON("busy", "The server is busy. Try again later."), 503, ownerID, fixtureChatID, context.DeadlineExceeded, true},
		{"request canceled", `{"confirm":"Main room"}`, errorJSON("busy", "The server is busy. Try again later."), 503, ownerID, fixtureChatID, context.Canceled, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			authorized, purged := 0, 0
			f := newReadFixture(t, func(d *Deps) {
				d.Authz = authorizeRecorder{Authz: d.Authz.(*authz.Authz), record: func(userID, chatID int64, group string, op authz.Op) {
					authorized++
					if userID != tc.userID || chatID != tc.chatID || group != "" || op != authz.Edit {
						t.Errorf("Authorize(%d, %d, %q, %v), want user %d, chat %d, empty group and Edit", userID, chatID, group, op, tc.userID, tc.chatID)
					}
				}}
				view := d.Chats.(fixtureChats)
				view[0].MemberEpoch = epoch
				d.Chats = purgeRecorder{view, func(_ context.Context, chatID, userID int64, memberEpoch uint64) error {
					purged++
					if authorized != 1 || chatID != tc.chatID || userID != tc.userID || memberEpoch != epoch {
						t.Errorf("Purge(chat=%d, user=%d, epoch=%d) with %d authorizations, want chat=%d, user=%d, epoch=%d after one authorization",
							chatID, userID, memberEpoch, authorized, tc.chatID, tc.userID, epoch)
					}
					return tc.purgeErr
				}}
			})
			url := fmt.Sprintf("/api/v1/chats/%d/purge", tc.chatID)
			w := f.write(t, http.MethodPost, url, tc.body, "", signedAuthorization(tc.userID, "en", f.now))
			assertResponse(t, w, tc.status, tc.want)
			if purged > 1 || (purged == 1) != tc.wantPurge {
				t.Errorf("Purge calls = %d, want one call: %t", purged, tc.wantPurge)
			}
		})
	}
}

func TestPurgeReturnsConflictWhenChatDisappearsDuringAuthorization(t *testing.T) {
	var view fixtureChats
	f := newConsoleFixture(t, fixtureOptions{
		transport: func(r *http.Request) (*http.Response, error) {
			view[0] = chats.ChatSnapshot{}
			return claimMemberResponse(r, "creator")
		},
	}, func(d *Deps) {
		view = d.Chats.(fixtureChats)
		d.Chats = purgeRecorder{view, func(context.Context, int64, int64, uint64) error {
			t.Error("purge called after the chat snapshot disappeared")
			return nil
		}}
	})
	w := f.write(t, http.MethodPost, detailPath+"/purge", `{"confirm":"Main room"}`, "", signedAuthorization(ownerID, "en", f.now))
	assertResponse(t, w, http.StatusConflict, errorJSON("conflict", "The content has changed. Refresh and try again."))
	if got := f.telegramCalls.Load(); got != 1 {
		t.Errorf("Telegram calls = %d, want one live confirmation", got)
	}
	f.assertBusinessLogs(t, "console request failed")
}

func TestDeleteUserRequiresConfirmation(t *testing.T) {
	for _, tc := range []struct {
		name, body string
	}{
		{"missing", `{}`}, {"null body", "null"}, {"null confirmation", `{"confirm":null}`},
		{"false", `{"confirm":false}`}, {"string", `{"confirm":"true"}`}, {"number", `{"confirm":1}`},
		{"extra field", `{"confirm":true,"user_id":84}`},
		{"uppercase field", `{"Confirm":true}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newReadFixture(t, func(d *Deps) {
				d.UserErasers = []contract.UserEraser{eraseFunc(func(context.Context, int64) error {
					t.Error("eraser called without confirmation")
					return nil
				})}
			})
			w := f.write(t, http.MethodPost, deleteURL, tc.body, "", signedAuthorization(otherUserID, "en", f.now))
			assertResponse(t, w, 400, errorJSON("bad_request", "Invalid request."))
		})
	}
}

func TestDeleteUserStopsAndRetriesErasersInOrder(t *testing.T) {
	const privateText = "private room " + testToken
	for _, tc := range []struct {
		name, level string
		failure     error
	}{
		{"success", "", nil},
		{"temporary store failure", "info", store.ErrBusy},
		{"unexpected failure", "error", errors.New(privateText)},
		{"dependency rejects operation", "error", authz.ErrForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls []int
			failure := tc.failure
			f := newReadFixture(t, func(d *Deps) {
				d.Authz = authorizeRecorder{Authz: d.Authz.(*authz.Authz), record: func(int64, int64, string, authz.Op) {
					t.Error("user erasure requested chat authorization")
				}}
				d.UserErasers = nil
				for i := range 3 {
					erase := func(_ context.Context, uid int64) error {
						if uid != otherUserID {
							t.Errorf("DeleteUser(%d), want %d from initData", uid, otherUserID)
						}
						calls = append(calls, i)
						if i == 1 {
							err := failure
							failure = nil
							return err
						}
						return nil
					}
					if i == 1 {
						d.UserErasers = append(d.UserErasers, failingEraseFunc(erase))
					} else {
						d.UserErasers = append(d.UserErasers, eraseFunc(erase))
					}
				}
			})
			authorization := signedAuthorization(otherUserID, "en", f.now)
			w := f.write(t, http.MethodPost, deleteURL, `{"confirm":true}`, "", "")
			assertResponse(t, w, 401, errorJSON("unauthorized", "Authentication failed."))
			if len(calls) != 0 {
				t.Fatalf("eraser calls before authentication = %v", calls)
			}

			w = f.write(t, http.MethodPost, deleteURL, `{"confirm":true}`, "", authorization)
			wantCalls := []int{0, 1, 2}
			if tc.failure != nil {
				assertResponse(t, w, 503, errorJSON("busy", "The server is busy. Try again later."))
				if !slices.Equal(calls, []int{0, 1}) {
					t.Fatalf("eraser calls after failure = %v, want [0 1]", calls)
				}
				metric := fmt.Sprintf(`yabot_console_errors_total{code="busy",level=%q}`, tc.level)
				if got := f.metrics.GetOrCreateCounter(metric).Get(); got != 1 {
					t.Errorf("%s = %d, want 1", metric, got)
				}
				logs := f.logs.String()
				if !strings.Contains(logs, `"user_id":84`) ||
					!strings.Contains(logs, `"level":"`+strings.ToUpper(tc.level)+`"`) ||
					!strings.Contains(logs, `"module":"console.failingEraseFunc"`) || strings.Contains(logs, "console.eraseFunc") ||
					strings.Contains(logs, privateText) || strings.Contains(logs, testToken) || strings.Contains(logs, "auth_date") {
					t.Errorf("erasure failure logs did not contain safe diagnostics: %s", logs)
				}
				if strings.Contains(logs, `"chat_id":`) {
					t.Errorf("erasure failure logs contain chat_id: %s", logs)
				}
				w = f.write(t, http.MethodPost, deleteURL, `{"confirm":true}`, "", authorization)
				wantCalls = []int{0, 1, 0, 1, 2}
			}
			assertResponse(t, w, 200, `{"ok":true}`)
			if !slices.Equal(calls, wantCalls) {
				t.Errorf("eraser calls = %v, want %v", calls, wantCalls)
			}
		})
	}
}

func (f *consoleFixture) write(t *testing.T, method, path, body, ifMatch, authorization string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequestWithContext(t.Context(), method, path, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	if ifMatch != "" {
		r.Header.Set("If-Match", ifMatch)
	}
	if authorization != "" {
		r.Header.Set("Authorization", authorization)
	}
	w := httptest.NewRecorder()
	f.server.Handler().ServeHTTP(w, r)
	return w
}

func assertSettingsSaved(t *testing.T, w *httptest.ResponseRecorder, enabled bool) string {
	t.Helper()
	var result settings.PatchResult
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if result.ETag == "" || result.ETag == defaultETag {
		t.Fatalf("response = %d %s, expected a new etag", w.Code, w.Body)
	}
	assertResponse(t, w, 200, fmt.Sprintf(`{"etag":%q,"values":{"enabled":%t,"mode":"strict"}}`, result.ETag, enabled))
	return result.ETag
}

func assertUpdatedBy(t *testing.T, db *store.Store, want sql.NullInt64) {
	t.Helper()
	var got sql.NullInt64
	if err := db.Read().QueryRowContext(t.Context(), `SELECT updated_by FROM chat_settings WHERE chat_id=? AND feature=?`, fixtureChatID, "guard").Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Errorf("chat_settings.updated_by = %+v, want %+v", got, want)
	}
}

type queueObservedStore struct {
	*store.Store
	onQueued func()
}

func (s queueObservedStore) Write(op store.Op, done func(error)) error {
	if err := s.Store.Write(op, done); err != nil {
		return err
	}
	s.onQueued()
	return nil
}

type patchRecorder struct {
	*settings.Registry
	calls int
}

func (s *patchRecorder) Patch(ctx context.Context, feature string, chatID int64, actor settings.Actor, patch map[string]json.RawMessage, ifMatch string, valid func() bool) (settings.PatchResult, error) {
	s.calls++
	return s.Registry.Patch(ctx, feature, chatID, actor, patch, ifMatch, valid)
}

type authorizeRecorder struct {
	*authz.Authz
	record func(int64, int64, string, authz.Op)
}

func (a authorizeRecorder) Authorize(ctx context.Context, userID, chatID int64, group string, op authz.Op) (authz.Grant, error) {
	a.record(userID, chatID, group, op)
	return a.Authz.Authorize(ctx, userID, chatID, group, op)
}

type purgeRecorder struct {
	fixtureChats
	purge func(context.Context, int64, int64, uint64) error
}

func (c purgeRecorder) Purge(ctx context.Context, chatID, userID int64, epoch uint64) error {
	return c.purge(ctx, chatID, userID, epoch)
}

type eraseFunc func(context.Context, int64) error

func (f eraseFunc) DeleteUser(ctx context.Context, userID int64) error { return f(ctx, userID) }

type failingEraseFunc func(context.Context, int64) error

func (f failingEraseFunc) DeleteUser(ctx context.Context, userID int64) error { return f(ctx, userID) }

func TestDeleteUserContinuesAfterDisconnect(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var calls []int
	f := newReadFixture(t, func(d *Deps) {
		d.UserErasers = nil
		for i := range 3 {
			d.UserErasers = append(d.UserErasers, eraseFunc(func(eraseCtx context.Context, uid int64) error {
				if i == 0 {
					cancel()
				}
				if d.Erasure.Clean(uid, d.Erasure.Mark()) {
					t.Errorf("gate inactive during eraser %d", i)
				}
				calls = append(calls, i)
				return eraseCtx.Err()
			}))
		}
	})
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, deleteURL, strings.NewReader(`{"confirm":true}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", signedAuthorization(otherUserID, "en", f.now))
	w := httptest.NewRecorder()
	f.server.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK || !slices.Equal(calls, []int{0, 1, 2}) {
		t.Errorf("status = %d, erasers = %v, want 200 and [0 1 2]", w.Code, calls)
	}
	gate := f.console.deps.Erasure
	if !gate.Clean(otherUserID, gate.Mark()) {
		t.Error("gate still active after erasure")
	}
}

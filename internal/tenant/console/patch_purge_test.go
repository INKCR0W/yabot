package console

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-telegram/bot"

	"github.com/INKCR0W/yabot/internal/platform/dispatch"
	"github.com/INKCR0W/yabot/internal/platform/i18n"
	"github.com/INKCR0W/yabot/internal/platform/scheduler"
	"github.com/INKCR0W/yabot/internal/platform/sender"
	"github.com/INKCR0W/yabot/internal/platform/store"
	"github.com/INKCR0W/yabot/internal/tenant/authz"
	"github.com/INKCR0W/yabot/internal/tenant/chats"
	"github.com/INKCR0W/yabot/internal/tenant/contract"
	"github.com/INKCR0W/yabot/internal/tenant/erasure"
	"github.com/INKCR0W/yabot/internal/tenant/settings"
)

const (
	livePatchWait        = 15 * time.Second
	persistedGeneralETag = `"1234567890abcdef1234567890abcdef"`
	publicOwnerResponse  = `{"ok":true,"result":{"status":"creator","user":{"id":42},"is_anonymous":false}}`
)

func TestPatchSettingsCannotRecreatePurgedChatData(t *testing.T) {
	for _, tc := range []struct {
		name string
		etag string
	}{
		{"new setting", defaultETag},
		{"existing setting with stale etag", persistedGeneralETag},
	} {
		t.Run(tc.name, func(t *testing.T) { testPatchAfterPurge(t, tc.etag) })
	}
}

func testPatchAfterPurge(t *testing.T, etag string) {
	t.Helper()
	leaving, leaveRelease := make(chan struct{}), make(chan struct{})
	leaveSettled := make(chan struct{})
	checking, checkRelease := make(chan struct{}), make(chan struct{})
	finishLeave := sync.OnceFunc(func() { close(leaveRelease) })
	finishCheck := sync.OnceFunc(func() { close(checkRelease) })
	defer finishLeave()
	defer finishCheck()
	var checks, leaves atomic.Int64
	f := newLivePatchFixture(t, etag, nil, func(r *http.Request) (*http.Response, error) {
		switch method := path.Base(r.URL.Path); method {
		case "getChatMember":
			switch checks.Add(1) {
			case 1:
				return telegramTestResponse(publicOwnerResponse), nil
			case 2:
				return holdTelegramTestResponse(r.Context(), checking, checkRelease, publicOwnerResponse)
			default:
				return nil, fmt.Errorf("unexpected extra getChatMember")
			}
		case "leaveChat":
			if leaves.Add(1) != 1 {
				return nil, fmt.Errorf("unexpected extra leaveChat")
			}
			return holdTelegramTestResponse(r.Context(), leaving, leaveRelease, `{"ok":true,"result":true}`)
		default:
			return nil, fmt.Errorf("unexpected Telegram method %q", method)
		}
	}, observeLeaveCompletion(leaveSettled))
	sweep := f.tasks["chats_purge"]
	if sweep == nil {
		t.Fatal("chats purge task was not registered")
	}

	purged, purgeDone := f.startRequest(t, ownerID, http.MethodPost, detailPath+"/purge", `{"confirm":"Main room"}`, "")
	f.await(t, leaving, "leaveChat to start")
	f.await(t, purgeDone, "purge response")
	assertResponse(t, purged, http.StatusAccepted, `{"ok":true}`)
	saved, saveDone := f.startRequest(t, ownerID, http.MethodPut, settingsURL+"/general", `{"language":"en"}`, etag)
	f.await(t, checking, "save authorization to reach getChatMember")
	finishLeave()
	f.await(t, leaveSettled, "leaveChat completion to queue on the shard")
	f.settleChatWrites(t)
	if n, err := sweep(f.ctx); err != nil || n != 1 {
		t.Fatalf("first purge sweep = (%d, %v), want (1, nil)", n, err)
	}
	f.assertChatRemoved(t)
	finishCheck()
	f.await(t, saveDone, "save response")
	assertResponse(t, saved, http.StatusForbidden, errorJSON("forbidden", "Access denied."))
	f.assertChatRemoved(t)
	if n, err := sweep(f.ctx); err != nil || n != 0 {
		t.Fatalf("second purge sweep = (%d, %v), want (0, nil)", n, err)
	}
	f.assertChatRemoved(t)
	if got := f.metrics.GetOrCreateCounter(`yabot_console_errors_total{code="forbidden",level="info"}`).Get(); got != 1 {
		t.Errorf("forbidden rejections at Info = %d, want 1", got)
	}
}

func TestPatchSettingsRejectsOldOwnerAfterClaim(t *testing.T) {
	checking, checkRelease := make(chan struct{}), make(chan struct{})
	finishCheck := sync.OnceFunc(func() { close(checkRelease) })
	defer finishCheck()
	var oldOwnerChecks atomic.Int64
	f := newLivePatchFixture(t, persistedGeneralETag, nil, func(r *http.Request) (*http.Response, error) {
		if method := path.Base(r.URL.Path); method != "getChatMember" {
			return nil, fmt.Errorf("unexpected Telegram method %q", method)
		}
		if err := r.ParseMultipartForm(1024); err != nil {
			return nil, err
		}
		switch user := r.Form.Get("user_id"); user {
		case strconv.Itoa(ownerID):
			if oldOwnerChecks.Add(1) != 1 {
				return nil, fmt.Errorf("unexpected extra old owner lookup")
			}
			return holdTelegramTestResponse(r.Context(), checking, checkRelease, publicOwnerResponse)
		case strconv.Itoa(otherUserID):
			return claimCreatorResponse(), nil
		default:
			return nil, fmt.Errorf("unexpected Telegram user %q", user)
		}
	})
	assertClaimOwner(t, f.chats, f.db, ownerID)
	saved, saveDone := f.startRequest(t, ownerID, http.MethodPut, settingsURL+"/general", `{"language":"en"}`, persistedGeneralETag)
	f.await(t, checking, "old owner's save authorization to reach getChatMember")
	claimed, claimDone := f.startRequest(t, otherUserID, http.MethodPost, detailPath+"/claim", `{}`, "")
	f.await(t, claimDone, "new owner's claim response")
	if claimed.Code != http.StatusOK {
		t.Fatalf("new owner's claim = %d %s, want 200", claimed.Code, claimed.Body)
	}
	assertClaimOwner(t, f.chats, f.db, otherUserID)

	finishCheck()
	f.await(t, saveDone, "old owner's save response")
	var etag, language string
	var auditRows int
	if err := f.db.Read().QueryRowContext(f.ctx, `SELECT etag, json_extract(data, '$.language'),
		(SELECT count(*) FROM settings_audit WHERE chat_id = ?)
		FROM chat_settings WHERE chat_id = ? AND feature = 'general'`, fixtureChatID, fixtureChatID).
		Scan(&etag, &language, &auditRows); err != nil {
		t.Fatal(err)
	}
	if etag != persistedGeneralETag || language != "zh-Hans" || auditRows != 1 {
		t.Errorf("settings etag=%q language=%q with %d audit rows, want etag=%q language=zh-Hans and 1 audit row",
			etag, language, auditRows, persistedGeneralETag)
	}
	assertResponse(t, saved, http.StatusForbidden, errorJSON("forbidden", "Access denied."))
}

func TestPatchSettingsRejectsSaveAfterOwnerErasure(t *testing.T) {
	checking, checkRelease := make(chan struct{}), make(chan struct{})
	finishCheck := sync.OnceFunc(func() { close(checkRelease) })
	defer finishCheck()
	var checks atomic.Int64
	f := newLivePatchFixture(t, persistedGeneralETag, nil, func(r *http.Request) (*http.Response, error) {
		if method := path.Base(r.URL.Path); method != "getChatMember" {
			return nil, fmt.Errorf("unexpected Telegram method %q", method)
		}
		if checks.Add(1) != 1 {
			return nil, fmt.Errorf("unexpected extra getChatMember")
		}
		return holdTelegramTestResponse(r.Context(), checking, checkRelease, publicOwnerResponse)
	})
	saved, saveDone := f.startRequest(t, ownerID, http.MethodPut, settingsURL+"/general", `{"language":"en"}`, persistedGeneralETag)
	f.await(t, checking, "save authorization to reach getChatMember")
	deleted, deleteDone := f.startRequest(t, ownerID, http.MethodPost, deleteURL, `{"confirm":true}`, "")
	f.await(t, deleteDone, "user erasure response")
	assertResponse(t, deleted, http.StatusOK, `{"ok":true}`)
	f.assertSettingsIdentityErased(t, persistedGeneralETag, "zh-Hans", 1)

	finishCheck()
	f.await(t, saveDone, "save response")
	assertResponse(t, saved, http.StatusForbidden, errorJSON("forbidden", "Access denied."))
	f.assertSettingsIdentityErased(t, persistedGeneralETag, "zh-Hans", 1)
}

func TestPatchSettingsMasksInFlightSaveAfterOwnerErasureAndReclaim(t *testing.T) {
	checking, checkRelease := make(chan struct{}), make(chan struct{})
	finishCheck := sync.OnceFunc(func() { close(checkRelease) })
	defer finishCheck()
	var checks atomic.Int64
	f := newLivePatchFixture(t, persistedGeneralETag, nil, func(r *http.Request) (*http.Response, error) {
		if method := path.Base(r.URL.Path); method != "getChatMember" {
			return nil, fmt.Errorf("unexpected Telegram method %q", method)
		}
		if err := r.ParseMultipartForm(1024); err != nil {
			return nil, err
		}
		if chat, user := r.Form.Get("chat_id"), r.Form.Get("user_id"); chat != strconv.FormatInt(fixtureChatID, 10) || user != strconv.Itoa(ownerID) {
			return nil, fmt.Errorf("unexpected Telegram chat %q or user %q", chat, user)
		}
		switch checks.Add(1) {
		case 1:
			return holdTelegramTestResponse(r.Context(), checking, checkRelease, publicOwnerResponse)
		case 2, 3:
			return telegramTestResponse(publicOwnerResponse), nil
		default:
			return nil, fmt.Errorf("unexpected extra getChatMember")
		}
	})
	before, exists := f.chats.State(fixtureChatID)
	if !exists || before.OwnerID != ownerID {
		t.Fatalf("chat before save = %+v, present=%t, want owner %d", before, exists, ownerID)
	}
	saved, saveDone := f.startRequest(t, ownerID, http.MethodPut, settingsURL+"/general", `{"language":"en"}`, persistedGeneralETag)
	f.await(t, checking, "save authorization to reach getChatMember")

	deleted, deleteDone := f.startRequest(t, ownerID, http.MethodPost, deleteURL, `{"confirm":true}`, "")
	f.await(t, deleteDone, "user erasure response")
	assertResponse(t, deleted, http.StatusOK, `{"ok":true}`)
	f.assertSettingsIdentityErased(t, persistedGeneralETag, "zh-Hans", 1)

	claimed, claimDone := f.startRequest(t, ownerID, http.MethodPost, detailPath+"/claim", `{}`, "")
	f.await(t, claimDone, "owner reclaim response")
	if claimed.Code != http.StatusOK {
		t.Fatalf("owner reclaim = %d %s, want 200", claimed.Code, claimed.Body)
	}
	assertClaimOwner(t, f.chats, f.db, ownerID)
	if after, exists := f.chats.State(fixtureChatID); !exists || after.MemberEpoch != before.MemberEpoch {
		t.Fatalf("member epoch after reclaim = %d, chat present=%t, want epoch %d", after.MemberEpoch, exists, before.MemberEpoch)
	}

	finishCheck()
	f.await(t, saveDone, "save response")
	etag := requireGeneralPatchETag(t, saved, persistedGeneralETag)
	f.assertGeneralPatchActor(t, "en", sql.NullInt64{})

	fresh, freshDone := f.startRequest(t, ownerID, http.MethodPut, settingsURL+"/general", `{"language":"auto"}`, etag)
	f.await(t, freshDone, "fresh save response")
	requireGeneralPatchETag(t, fresh, etag)
	f.assertGeneralPatchActor(t, "auto", sql.NullInt64{Int64: ownerID, Valid: true})
}

type livePatchFixture struct {
	*consoleFixture
	db         *store.Store
	chats      *chats.Chats
	shards     *dispatch.Dispatcher
	router     *dispatch.Router
	tasks      consoleJanitorTasks
	ctx        context.Context
	shardClock *scheduler.FakeClock
	shardTicks chan time.Time
}

func newLivePatchFixture(t *testing.T, etag string, erasers func(chatsEraser, settingsEraser contract.UserEraser) []contract.UserEraser, transport transportFunc, configureChats ...func(*chats.Deps)) *livePatchFixture {
	t.Helper()
	db := openConsoleTestStore(t, append(settings.Migrations(), chats.Migrations()...))
	if err := db.WriteWait(t.Context(), func(tx *sql.Tx) error {
		now := time.Now().Unix()
		if _, err := tx.Exec(`INSERT INTO chats (chat_id, type, title, state, bot_rights, owner_id, updated_at, ever_active)
			VALUES (?, 'supergroup', 'Main room', 'active', ?, ?, ?, 1)`, fixtureChatID, chats.InviteUsers, ownerID, now); err != nil {
			return err
		}
		feature, data, diff := "general", `{"language":"zh-Hans"}`, `{"language":{"old":"auto","new":"zh-Hans"}}`
		if etag == defaultETag {
			feature, data, diff = "guard", `{"enabled":false}`, `{"enabled":{"old":true,"new":false}}`
			etag = `"fedcba0987654321fedcba0987654321"`
		}
		if _, err := tx.Exec(`INSERT INTO chat_settings (chat_id, feature, version, rev, data, etag, updated_by, updated_at)
			VALUES (?, ?, 1, 1, ?, ?, ?, ?)`, fixtureChatID, feature, data, etag, ownerID, now); err != nil {
			return err
		}
		_, err := tx.Exec(`INSERT INTO settings_audit (chat_id, feature, actor, diff, created_at)
			VALUES (?, ?, ?, ?, ?)`, fixtureChatID, feature, ownerID, diff, now)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	sdk, err := bot.New(testToken, bot.WithSkipGetMe(), bot.WithHTTPClient(livePatchWait, &http.Client{Transport: transport}))
	if err != nil {
		t.Fatal(err)
	}
	outbound, err := sender.New(sender.Deps{
		Bot: sdk, Workers: 2, CapInteractive: 2, CapBackground: 1, MessageRPS: 100, MessageBurst: 4, MessageWorkers: 2,
		ClassWeights: [4]int{1, 1, 1, 1}, ChatQueue: 4,
	})
	if err != nil {
		t.Fatal(err)
	}
	shardClock, shardTicks := scheduler.NewFakeClock(time.Now()), make(chan time.Time)
	shards, err := dispatch.New(dispatch.Deps{
		Shards: 1, Inbox: 16, TicketsPerShard: 8, MailboxPerEntity: 8,
		Now: shardClock.Now, NewTicker: func(int, time.Duration) (<-chan time.Time, func()) { return shardTicks, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	tasks := make(consoleJanitorTasks)
	catalog := i18n.New(i18n.Deps{})
	gate := erasure.New()
	registry, err := settings.New(settings.Deps{Store: db, Janitor: tasks, Catalog: catalog, AuditRetention: time.Hour, Erasure: gate})
	if err != nil {
		t.Fatal(err)
	}
	registerGeneralSpec(registry)
	router := dispatch.NewRouter(shards, dispatch.RouterDeps{})
	chatDeps := chats.Deps{
		Store: db, Dispatcher: shards, Router: router, Sender: outbound, Notifier: discardChatNotices{},
		Banned:  func(int64) bool { return false },
		Janitor: tasks, UserLanguage: func(int64) string { return "" }, Catalog: catalog, Erasure: gate, Purgers: []contract.ChatPurger{registry},
		BotID: 123, BotUsername: "ConsoleFixtureBot", AcceptNewChats: true,
	}
	for _, configure := range configureChats {
		configure(&chatDeps)
	}
	chatService, err := chats.New(chatDeps)
	if err != nil {
		t.Fatal(err)
	}
	for _, component := range []interface {
		Start(context.Context) error
		Stop(context.Context) error
	}{shards, outbound, registry, chatService} {
		if err := component.Start(t.Context()); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { stopConsoleTestComponent(t, component.Stop) })
	}
	authorizer, err := authz.New(authz.Deps{Chats: chatService, Reporter: chatService, Sender: outbound})
	if err != nil {
		t.Fatal(err)
	}
	f := newReadFixture(t, func(d *Deps) {
		d.Authz, d.Chats, d.Settings = authorizer, chatService, registry
		d.Erasure = gate
		d.UserErasers = []contract.UserEraser{chatService, registry}
		if erasers != nil {
			d.UserErasers = erasers(chatService, registry)
		}
	})
	ctx, cancel := context.WithTimeout(t.Context(), livePatchWait)
	t.Cleanup(cancel)
	return &livePatchFixture{
		consoleFixture: f, db: db, chats: chatService, shards: shards, router: router, tasks: tasks, ctx: ctx,
		shardClock: shardClock, shardTicks: shardTicks,
	}
}

func (f *livePatchFixture) startRequest(t *testing.T, userID int64, method, url, body, ifMatch string) (*httptest.ResponseRecorder, <-chan struct{}) {
	t.Helper()
	ctx, cancel := context.WithCancel(f.ctx)
	req := httptest.NewRequestWithContext(ctx, method, url, strings.NewReader(body))
	req.Header.Set("Authorization", signedAuthorization(userID, "en", f.now))
	if ifMatch != "" {
		req.Header.Set("If-Match", ifMatch)
	}
	res, done := httptest.NewRecorder(), make(chan struct{})
	go func() {
		defer close(done)
		f.server.Handler().ServeHTTP(res, req)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(livePatchWait):
			t.Errorf("%s handler did not finish after cancellation", method)
		}
	})
	return res, done
}

func (f *livePatchFixture) await(t *testing.T, event <-chan struct{}, name string) {
	t.Helper()
	select {
	case <-event:
	case <-f.ctx.Done():
		t.Fatalf("waiting for %s: %v", name, f.ctx.Err())
	}
}

func (f *livePatchFixture) drainChatShard(t *testing.T) {
	t.Helper()
	barrier := func(_ context.Context, _ *dispatch.Shard, done func(error)) { done(nil) }
	if err := f.shards.RunOnAll(f.ctx, barrier); err != nil {
		t.Fatalf("drain shard work: %v", err)
	}
}

func (f *livePatchFixture) settleChatWrites(t *testing.T) {
	t.Helper()
	f.drainChatShard(t)
	if err := f.db.WriteWait(f.ctx, func(*sql.Tx) error { return nil }); err != nil {
		t.Fatalf("drain queued writes: %v", err)
	}
	f.drainChatShard(t)
}

func (f *livePatchFixture) assertChatRemoved(t *testing.T) {
	t.Helper()
	var chatRows, settingsRows, auditRows int
	if err := f.db.Read().QueryRowContext(f.ctx, `SELECT
		(SELECT count(*) FROM chats), (SELECT count(*) FROM chat_settings), (SELECT count(*) FROM settings_audit)`).
		Scan(&chatRows, &settingsRows, &auditRows); err != nil {
		t.Fatal(err)
	}
	if chatRows != 0 || settingsRows != 0 || auditRows != 0 {
		t.Errorf("rows after removal: chats=%d, chat_settings=%d, settings_audit=%d; want all zero", chatRows, settingsRows, auditRows)
	}
}

func (f *livePatchFixture) assertSettingsIdentityErased(t *testing.T, wantETag, wantLanguage string, wantAuditRows int) {
	t.Helper()
	var etag, language string
	var owner, updatedBy sql.NullInt64
	err := f.db.Read().QueryRowContext(f.ctx, `SELECT c.owner_id, s.updated_by, s.etag, json_extract(s.data, '$.language')
		FROM chats c JOIN chat_settings s USING (chat_id) WHERE c.chat_id = ? AND s.feature = 'general'`, fixtureChatID).
		Scan(&owner, &updatedBy, &etag, &language)
	if err != nil {
		t.Fatal(err)
	}
	if owner.Valid || updatedBy.Valid || etag != wantETag || language != wantLanguage {
		t.Errorf("stored owner_id=%v updated_by=%v etag=%q language=%q, want NULL identities, etag=%q and language=%q",
			owner, updatedBy, etag, language, wantETag, wantLanguage)
	}
	var auditRows, publicActors int
	if err := f.db.Read().QueryRowContext(f.ctx, `SELECT count(*), count(actor) FROM settings_audit
		WHERE chat_id = ? AND feature = 'general'`, fixtureChatID).Scan(&auditRows, &publicActors); err != nil {
		t.Fatal(err)
	}
	if auditRows != wantAuditRows || publicActors != 0 {
		t.Errorf("audit rows=%d with %d public actors, want %d rows with NULL actors", auditRows, publicActors, wantAuditRows)
	}
}

func telegramTestResponse(body string) *http.Response {
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}
}

func holdTelegramTestResponse(ctx context.Context, entered, release chan struct{}, body string) (*http.Response, error) {
	close(entered)
	select {
	case <-release:
		return telegramTestResponse(body), nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

type consoleJanitorTasks map[string]func(context.Context) (int, error)

func (tasks consoleJanitorTasks) Register(name string, _ time.Duration, run func(context.Context) (int, error)) {
	tasks[name] = run
}

// registerGeneralSpec registers a one-field chat setting that the live fixtures edit.
func registerGeneralSpec(registry *settings.Registry) {
	settings.Register[struct {
		Language string `json:"language"`
	}](registry, settings.Spec{
		Feature: "general", Version: 1, PermGroup: "general", Title: "general.title",
		Groups: []settings.GroupMeta{{ID: "general", Title: "general.group"}},
		Fields: []settings.Field{{
			Key: "language", Type: settings.FieldEnum, Group: "general", Label: "general.language",
			Default: json.RawMessage(`"auto"`),
			Options: []settings.Option{
				{Value: "auto", Label: "general.auto"}, {Value: "zh-Hans", Label: "general.zh_hans"}, {Value: "en", Label: "general.en"},
			},
		}},
	})
}

package console

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-telegram/bot"

	"github.com/INKCR0W/yabot/internal/platform/dispatch"
	"github.com/INKCR0W/yabot/internal/platform/i18n"
	"github.com/INKCR0W/yabot/internal/platform/sender"
	"github.com/INKCR0W/yabot/internal/tenant/authz"
	"github.com/INKCR0W/yabot/internal/tenant/chats"
	"github.com/INKCR0W/yabot/internal/tenant/contract"
	"github.com/INKCR0W/yabot/internal/tenant/settings"
)

func TestPatchSettingsCannotRecreatePurgedChatData(t *testing.T) {
	const wait = 10 * time.Second
	db := openConsoleTestStore(t, append(settings.Migrations(), chats.Migrations()...))
	if err := db.WriteWait(t.Context(), func(tx *sql.Tx) error {
		now := time.Now().Unix()
		if _, err := tx.Exec(`INSERT INTO chats (chat_id, type, title, state, bot_rights, owner_id, updated_at, ever_active)
			VALUES (?, 'supergroup', 'Main room', 'active', ?, ?, ?, 1)`, fixtureChatID, chats.InviteUsers, ownerID, now); err != nil {
			return err
		}
		// Leave general unset so a stale save could insert after the purge.
		if _, err := tx.Exec(`INSERT INTO chat_settings (chat_id, feature, version, rev, data, etag, updated_by, updated_at)
			VALUES (?, 'guard', 1, 1, '{"enabled":false}', 'saved', ?, ?)`, fixtureChatID, ownerID, now); err != nil {
			return err
		}
		_, err := tx.Exec(`INSERT INTO settings_audit (chat_id, feature, actor, diff, created_at)
			VALUES (?, 'guard', ?, '{"enabled":{"old":true,"new":false}}', ?)`, fixtureChatID, ownerID, now)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	leaving, finishLeave := make(chan struct{}), make(chan struct{})
	checking, finishCheck := make(chan struct{}), make(chan struct{})
	var checks, leaves atomic.Int64
	sdk, err := bot.New(testToken, bot.WithSkipGetMe(), bot.WithHTTPClient(wait, &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
		var entered, release chan struct{}
		var body string
		switch method := path.Base(r.URL.Path); method {
		case "getChatMember":
			body = `{"ok":true,"result":{"status":"creator","user":{"id":42},"is_anonymous":false}}`
			switch checks.Add(1) {
			case 1:
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
			case 2:
				entered, release = checking, finishCheck
			default:
				return nil, fmt.Errorf("unexpected extra getChatMember")
			}
		case "leaveChat":
			if leaves.Add(1) != 1 {
				return nil, fmt.Errorf("unexpected extra leaveChat")
			}
			entered, release = leaving, finishLeave
			body = `{"ok":true,"result":true}`
		default:
			return nil, fmt.Errorf("unexpected Telegram method %q", method)
		}
		close(entered)
		select {
		case <-release:
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
		case <-r.Context().Done():
			return nil, r.Context().Err()
		}
	})}))
	if err != nil {
		t.Fatal(err)
	}
	outbound, err := sender.New(sender.Deps{
		Bot: sdk, Workers: 2, CapInteractive: 2, CapBackground: 1, GlobalRPS: 100, GlobalBurst: 4,
		ClassWeights: [4]int{1, 1, 1, 1}, ChatQueue: 4,
	})
	if err != nil {
		t.Fatal(err)
	}
	shards, err := dispatch.New(dispatch.Deps{
		Shards: 1, Inbox: 16, TicketsPerShard: 8, MailboxPerEntity: 8,
		NewTicker: func(int, time.Duration) (<-chan time.Time, func()) { return nil, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	tasks := make(consoleJanitorTasks)
	catalog := i18n.New(i18n.Deps{})
	registry, err := settings.New(settings.Deps{Store: db, Janitor: tasks, Catalog: catalog, AuditRetention: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	chatService, err := chats.New(chats.Deps{
		Store: db, Dispatcher: shards, Router: dispatch.NewRouter(shards, dispatch.RouterDeps{}), Sender: outbound,
		Janitor: tasks, Settings: registry, Catalog: catalog, Purgers: []contract.ChatPurger{registry},
		BotID: 123, BotUsername: "ConsoleFixtureBot", AcceptNewChats: true,
	})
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
		d.UserErasers = []contract.UserEraser{registry}
	})
	sweep := tasks["chats_purge"]
	if sweep == nil {
		t.Fatal("chats purge task was not registered")
	}
	ctx, cancel := context.WithTimeout(t.Context(), wait)
	defer cancel()
	request := func(method, url, body, ifMatch string) (*httptest.ResponseRecorder, <-chan struct{}) {
		req := httptest.NewRequestWithContext(ctx, method, url, strings.NewReader(body))
		req.Header.Set("Authorization", signedAuthorization(ownerID, "en", f.now))
		if ifMatch != "" {
			req.Header.Set("If-Match", ifMatch)
		}
		res, done := httptest.NewRecorder(), make(chan struct{})
		go func() {
			defer close(done)
			f.server.Handler().ServeHTTP(res, req)
		}()
		t.Cleanup(func() {
			select {
			case <-done:
			case <-time.After(wait):
				t.Errorf("%s handler did not finish after cancellation", method)
			}
		})
		return res, done
	}
	await := func(event <-chan struct{}, name string) {
		t.Helper()
		select {
		case <-event:
		case <-ctx.Done():
			t.Fatalf("waiting for %s: %v", name, ctx.Err())
		}
	}
	assertEmpty := func() {
		t.Helper()
		var chatRows, settingsRows, auditRows int
		if err := db.Read().QueryRowContext(ctx, `SELECT
			(SELECT count(*) FROM chats), (SELECT count(*) FROM chat_settings), (SELECT count(*) FROM settings_audit)`).
			Scan(&chatRows, &settingsRows, &auditRows); err != nil {
			t.Fatal(err)
		}
		if chatRows != 0 || settingsRows != 0 || auditRows != 0 {
			t.Errorf("rows after removal: chats=%d, chat_settings=%d, settings_audit=%d; want all zero", chatRows, settingsRows, auditRows)
		}
	}
	purged, purgeDone := request(http.MethodPost, detailPath+"/purge", `{"confirm":"Main room"}`, "")
	await(leaving, "leaveChat to start")
	saved, saveDone := request(http.MethodPut, settingsURL+"/general", `{"language":"en"}`, defaultETag)
	await(checking, "save authorization to reach getChatMember")
	close(finishLeave)
	await(purgeDone, "purge response")
	assertResponse(t, purged, http.StatusOK, `{"ok":true}`)
	if n, err := sweep(ctx); err != nil || n != 1 {
		t.Fatalf("first purge sweep = (%d, %v), want (1, nil)", n, err)
	}
	assertEmpty()
	close(finishCheck)
	await(saveDone, "save response")
	assertEmpty()
	if n, err := sweep(ctx); err != nil || n != 0 {
		t.Fatalf("second purge sweep = (%d, %v), want (0, nil)", n, err)
	}
	assertEmpty()
	assertResponse(t, saved, http.StatusForbidden, errorJSON("forbidden", "Access denied."))
	if got := f.metrics.GetOrCreateCounter(`yabot_console_errors_total{code="forbidden",level="info"}`).Get(); got != 1 {
		t.Errorf("forbidden rejections at Info = %d, want 1", got)
	}
}

type consoleJanitorTasks map[string]func(context.Context) (int, error)

func (tasks consoleJanitorTasks) Register(name string, _ time.Duration, run func(context.Context) (int, error)) {
	tasks[name] = run
}

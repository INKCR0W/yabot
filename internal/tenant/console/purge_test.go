package console

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"runtime"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/VictoriaMetrics/metrics"
	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"

	"github.com/INKCR0W/yabot/internal/platform/dispatch"
	"github.com/INKCR0W/yabot/internal/platform/i18n"
	"github.com/INKCR0W/yabot/internal/platform/janitor"
	"github.com/INKCR0W/yabot/internal/platform/obs"
	"github.com/INKCR0W/yabot/internal/platform/sender"
	"github.com/INKCR0W/yabot/internal/platform/store"
	"github.com/INKCR0W/yabot/internal/platform/telegram"
	"github.com/INKCR0W/yabot/internal/tenant/authz"
	"github.com/INKCR0W/yabot/internal/tenant/chats"
	"github.com/INKCR0W/yabot/internal/tenant/contract"
	"github.com/INKCR0W/yabot/internal/tenant/erasure"
	"github.com/INKCR0W/yabot/internal/tenant/settings"
)

func TestPurgeConflictsAfterBotRejoins(t *testing.T) {
	const (
		chatID = -1001234567890
		title  = "Main room"
		wait   = 5 * time.Second
	)
	now := time.Unix(1800000000, 0)
	clock := func() time.Time { return now }
	db := openConsoleTestStore(t, append(settings.Migrations(), chats.Migrations()...))
	if err := db.WriteWait(t.Context(), func(tx *sql.Tx) error {
		if _, err := tx.Exec(`INSERT INTO chats (chat_id, type, title, state, bot_rights, owner_id, updated_at, ever_active)
			VALUES (?, 'supergroup', ?, 'active', ?, ?, ?, 1)`, chatID, title, chats.InviteUsers, ownerID, now.Unix()); err != nil {
			return err
		}
		_, err := tx.Exec(`INSERT INTO chat_settings (chat_id, feature, version, rev, data, etag, updated_at)
			VALUES (?, 'general', 1, 1, '{"language":"en"}', 'saved', ?)`, chatID, now.Unix())
		return err
	}); err != nil {
		t.Fatal(err)
	}
	shards, err := dispatch.New(dispatch.Deps{
		Shards: 1, Inbox: 16, TicketsPerShard: 8, MailboxPerEntity: 8, Now: clock,
		NewTicker: func(int, time.Duration) (<-chan time.Time, func()) { return nil, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	router := dispatch.NewRouter(shards, dispatch.RouterDeps{})
	var leaveCalls atomic.Int64
	sdk, err := bot.New(testToken, bot.WithSkipGetMe(), bot.WithHTTPClient(3*wait, &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
		var body string
		switch method := path.Base(r.URL.Path); method {
		case "getChatMember":
			body = `{"ok":true,"result":{"status":"creator","user":{"id":42},"is_anonymous":false}}`
		case "leaveChat":
			leaveCalls.Add(1)
			admin := models.ChatMember{Type: models.ChatMemberTypeAdministrator, Administrator: &models.ChatMemberAdministrator{CanInviteUsers: true}}
			left := models.ChatMember{Type: models.ChatMemberTypeLeft}
			chat := models.Chat{ID: chatID, Title: title, Type: models.ChatTypeSupergroup}
			// Commit both membership updates before the leave response reaches the purge verdict.
			for i, pair := range [][2]models.ChatMember{{admin, left}, {left, admin}} {
				update := &models.Update{ID: int64(i + 1), MyChatMember: &models.ChatMemberUpdated{
					Chat: chat, Date: int(now.Unix()), OldChatMember: pair[0], NewChatMember: pair[1],
				}}
				if err := router.Accept(update, now).Wait(wait); err != nil {
					t.Errorf("settle membership update %d: %v", update.ID, err)
					return nil, err
				}
			}
			body = `{"ok":true,"result":true}`
		default:
			return nil, fmt.Errorf("unexpected Telegram method %q", method)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}))
	if err != nil {
		t.Fatal(err)
	}
	outbound := enqueueFunc(func(request sender.Request) error {
		if request.Class == sender.Background {
			return sender.ErrBusy
		}
		go func() {
			err := request.Do(t.Context(), sdk)
			request.Done(sender.Result{Outcome: telegram.Classify(err), Err: err, Attempts: 1})
		}()
		return nil
	})
	sweeper := janitor.New(janitor.Deps{})
	catalog := i18n.New(i18n.Deps{})
	gate := erasure.New()
	registry, err := settings.New(settings.Deps{Store: db, Janitor: sweeper, Catalog: catalog, AuditRetention: time.Hour, Now: clock, Erasure: gate})
	if err != nil {
		t.Fatal(err)
	}
	chatService, err := chats.New(chats.Deps{
		Store: db, Dispatcher: shards, Router: router, Sender: outbound, Janitor: sweeper,
		Settings: registry, Catalog: catalog, Erasure: gate, Now: clock, BotID: 123, BotUsername: "ConsoleFixtureBot", AcceptNewChats: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, component := range []interface {
		Start(context.Context) error
		Stop(context.Context) error
	}{shards, registry, chatService} {
		if err := component.Start(t.Context()); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { stopConsoleTestComponent(t, component.Stop) })
	}
	before, ok := chatService.State(chatID)
	if !ok || before.State != chats.Active || before.OwnerID != ownerID {
		t.Fatalf("preloaded chat = %+v, present=%t", before, ok)
	}
	authorizer, err := authz.New(authz.Deps{Chats: chatService, Reporter: chatService, Sender: outbound, Now: clock})
	if err != nil {
		t.Fatal(err)
	}
	f := newReadFixture(t, func(d *Deps) {
		d.Authz, d.Chats, d.Settings = authorizer, chatService, registry
		d.Erasure = gate
		d.UserErasers = []contract.UserEraser{chatService, registry}
	})
	ctx, cancel := context.WithTimeout(t.Context(), 3*wait)
	defer cancel()
	request := httptest.NewRequestWithContext(ctx, http.MethodPost, detailPath+"/purge", strings.NewReader(`{"confirm":"Main room"}`))
	request.Header.Set("Authorization", signedAuthorization(ownerID, "en", f.now))
	response := httptest.NewRecorder()
	f.server.Handler().ServeHTTP(response, request)
	assertResponse(t, response, http.StatusConflict, errorJSON("conflict", "The request conflicts with the current state."))
	if got := leaveCalls.Load(); got != 1 {
		t.Fatalf("leaveChat calls = %d, want 1", got)
	}
	after, ok := chatService.State(chatID)
	if !ok || after.State != chats.Active || after.MemberEpoch == before.MemberEpoch || after.PurgeAfter != 0 {
		t.Fatalf("chat after purge = %+v, present=%t, previous epoch=%d", after, ok, before.MemberEpoch)
	}
	var state chats.ChatState
	var purgeAfter sql.NullInt64
	var saved string
	err = db.Read().QueryRowContext(ctx, `SELECT chats.state, chats.purge_after, chat_settings.data FROM chats
		JOIN chat_settings USING (chat_id) WHERE chats.chat_id = ? AND chat_settings.feature = 'general'`, chatID).Scan(&state, &purgeAfter, &saved)
	if err != nil || state != chats.Active || purgeAfter.Valid || saved != `{"language":"en"}` {
		t.Fatalf("saved chat and settings = %q, %+v, %q, err=%v", state, purgeAfter, saved, err)
	}
}

func openConsoleTestStore(t *testing.T, migrations []store.Migration) *store.Store {
	t.Helper()
	db, err := store.Open(t.Context(), store.Deps{
		Dir: consoleStoreTempDir(t), CacheKiB: 1000, WriteQueue: 32, CheckpointInterval: time.Hour, BackupKeep: 1,
		Metrics: metrics.NewSet(), Health: obs.NewHealth(),
		Fatal: func(component string, err error) { t.Errorf("%s fatal: %v", component, err) },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { stopConsoleTestComponent(t, db.Stop) })
	if err := db.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := db.WriteWait(t.Context(), func(tx *sql.Tx) error {
		for _, migration := range migrations {
			if _, err := tx.Exec(migration.SQL); err != nil {
				return fmt.Errorf("create %s test schema: %w", migration.Component, err)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return db
}

func consoleStoreTempDir(t *testing.T) string {
	t.Helper()
	if runtime.GOOS != "windows" {
		return t.TempDir()
	}
	dir, err := os.MkdirTemp(os.Getenv("GOTMPDIR"), "yabot-console-store-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		const (
			accessDenied     = syscall.Errno(5)
			sharingViolation = syscall.Errno(32)
			dirNotEmpty      = syscall.Errno(145)
		)
		// A transient file can appear during removal after SQLite closes its WAL files.
		deadline := time.Now().Add(2 * time.Second)
		for {
			err := os.RemoveAll(dir)
			if err == nil {
				return
			}
			retryable := errors.Is(err, dirNotEmpty) || errors.Is(err, accessDenied) || errors.Is(err, sharingViolation)
			if !retryable || !time.Now().Before(deadline) {
				t.Errorf("remove console store test directory: %v", err)
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	})
	return dir
}

func stopConsoleTestComponent(t *testing.T, stop func(context.Context) error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := stop(ctx); err != nil {
		t.Error(err)
	}
}

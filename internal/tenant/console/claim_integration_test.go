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
	"github.com/INKCR0W/yabot/internal/platform/janitor"
	"github.com/INKCR0W/yabot/internal/platform/sender"
	"github.com/INKCR0W/yabot/internal/platform/store"
	"github.com/INKCR0W/yabot/internal/platform/telegram"
	"github.com/INKCR0W/yabot/internal/tenant/authz"
	"github.com/INKCR0W/yabot/internal/tenant/chats"
	"github.com/INKCR0W/yabot/internal/tenant/contract"
	"github.com/INKCR0W/yabot/internal/tenant/erasure"
	"github.com/INKCR0W/yabot/internal/tenant/settings"
)

func TestClaimRejectsConfirmationStartedBeforeErasure(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	checking := make(chan struct{}, 1)
	confirmed := make(chan struct{})
	f, chatService, db, _ := newStoredConsoleFixture(t, func(r *http.Request) (*http.Response, error) {
		select {
		case checking <- struct{}{}:
		case <-r.Context().Done():
			return nil, r.Context().Err()
		}
		select {
		case <-confirmed:
			return claimCreatorResponse(), nil
		case <-r.Context().Done():
			return nil, r.Context().Err()
		}
	}, nil)

	request := httptest.NewRequestWithContext(ctx, http.MethodPost, detailPath+"/claim", strings.NewReader(`{}`))
	request.Header.Set("Authorization", signedAuthorization(otherUserID, "en", f.now))
	response := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		f.server.Handler().ServeHTTP(response, request)
		close(done)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("claim handler did not return after cancellation")
		}
	})
	select {
	case <-checking:
	case <-ctx.Done():
		t.Fatal("claim did not reach Telegram", ctx.Err())
	}
	assertClaimOwner(t, chatService, db, ownerID)
	deleted := f.write(t, http.MethodPost, deleteURL, `{"confirm":true}`, "", signedAuthorization(otherUserID, "en", f.now))
	assertResponse(t, deleted, http.StatusOK, `{"ok":true}`)
	close(confirmed)
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("claim did not return", ctx.Err())
	}
	assertResponse(t, response, http.StatusServiceUnavailable, errorJSON("busy", "The server is busy."))
	assertClaimOwner(t, chatService, db, ownerID)
	if got := f.metrics.GetOrCreateCounter(`yabot_console_claim_total{outcome="set_owner_failed"}`).Get(); got != 1 {
		t.Errorf("failed submission metric = %d, want 1", got)
	}
}

func TestClaimRechecksViewAfterSummary(t *testing.T) {
	summaryCalled := false
	f, chatService, db, _ := newStoredConsoleFixture(t, func(*http.Request) (*http.Response, error) {
		return claimCreatorResponse(), nil
	}, func(chatService *chats.Chats, db *store.Store, gate *erasure.Gate) []contract.Summarizer {
		return []contract.Summarizer{summarizeFunc(func(ctx context.Context, _ int64, _ string) (contract.Summary, bool) {
			summaryCalled = true
			assertClaimOwner(t, chatService, db, otherUserID)
			end := gate.Begin(otherUserID)
			defer end()
			if err := chatService.DeleteUser(ctx, otherUserID); err != nil {
				t.Fatal(err)
			}
			return contract.Summary{Feature: "guard", Title: "Private summary"}, true
		})}
	})
	response := f.write(t, http.MethodPost, detailPath+"/claim", `{}`, "", signedAuthorization(otherUserID, "en", f.now))
	assertResponse(t, response, http.StatusForbidden, errorJSON("forbidden", "Access denied."))
	assertClaimOwner(t, chatService, db, 0)
	if !summaryCalled {
		t.Error("claim did not build the detail summary")
	}
	if got := f.metrics.GetOrCreateCounter(`yabot_console_claim_total{outcome="view_failed"}`).Get(); got != 1 {
		t.Errorf("failed View metric = %d, want 1", got)
	}
}

func TestEditRejectsOldChatAfterMigration(t *testing.T) {
	const migratedChatID int64 = -1001234567891
	var checks atomic.Int64
	f, chatService, db, settleReports := newStoredConsoleFixture(t, func(*http.Request) (*http.Response, error) {
		checks.Add(1)
		body := fmt.Sprintf(`{"ok":false,"error_code":400,"description":"Bad Request: group chat was upgraded to a supergroup chat","parameters":{"migrate_to_chat_id":%d}}`, migratedChatID)
		return &http.Response{StatusCode: http.StatusBadRequest, Body: io.NopCloser(strings.NewReader(body))}, nil
	}, nil)
	edit := func() *httptest.ResponseRecorder {
		return f.write(t, http.MethodPut, settingsURL+"/general", `{"language":"en"}`, `"0"`, signedAuthorization(ownerID, "en", f.now))
	}
	assertResponse(t, edit(), http.StatusServiceUnavailable, errorJSON("busy", "The server is busy."))
	settleReports()
	chat, exists := chatService.State(fixtureChatID)
	if !exists || chat.State != chats.Removed || chat.RemovedReason != chats.RemovedMigrated || chat.MigratedTo != migratedChatID {
		t.Fatalf("chat after migration = %+v, present=%t", chat, exists)
	}
	var state chats.ChatState
	var reason chats.RemovedReason
	var target int64
	err := db.Read().QueryRowContext(t.Context(), `SELECT state, removed_reason, migrated_to FROM chats WHERE chat_id = ?`, fixtureChatID).Scan(&state, &reason, &target)
	if err != nil || state != chats.Removed || reason != chats.RemovedMigrated || target != migratedChatID {
		t.Fatalf("stored chat state = %q, reason = %q, migration target = %d, err = %v", state, reason, target, err)
	}
	assertResponse(t, edit(), http.StatusForbidden, errorJSON("forbidden", "Access denied."))
	if got := checks.Load(); got != 1 {
		t.Errorf("getChatMember calls = %d, want 1", got)
	}
}

func newStoredConsoleFixture(t *testing.T, transport transportFunc, summaries func(*chats.Chats, *store.Store, *erasure.Gate) []contract.Summarizer) (*consoleFixture, *chats.Chats, *store.Store, func()) {
	t.Helper()
	now := time.Unix(1800000000, 0)
	clock := func() time.Time { return now }
	db := openConsoleTestStore(t, append(settings.Migrations(), chats.Migrations()...))
	if err := db.WriteWait(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.Exec(`INSERT INTO chats (chat_id, type, title, state, bot_rights, owner_id, updated_at, ever_active)
			VALUES (?, 'supergroup', 'Main room', 'active', ?, ?, ?, 1)`, fixtureChatID, chats.InviteUsers, ownerID, now.Unix())
		return err
	}); err != nil {
		t.Fatal(err)
	}
	ticks, ticked := make(chan time.Time), make(chan struct{}, 1)
	shards, err := dispatch.New(dispatch.Deps{
		Shards: 1, Inbox: 16, TicketsPerShard: 8, MailboxPerEntity: 8, Now: clock,
		NewTicker: func(int, time.Duration) (<-chan time.Time, func()) { return ticks, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	sdk, err := bot.New(testToken, bot.WithSkipGetMe(), bot.WithHTTPClient(5*time.Second, &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
		if method := path.Base(r.URL.Path); method != "getChatMember" {
			return nil, fmt.Errorf("unexpected Telegram method %q", method)
		}
		return transport(r)
	})}))
	if err != nil {
		t.Fatal(err)
	}
	outbound := enqueueFunc(func(request sender.Request) error {
		if request.Class != sender.Interactive {
			t.Errorf("sender class = %v, want Interactive", request.Class)
			return sender.ErrBusy
		}
		go func() {
			ctx, cancel := context.WithTimeout(t.Context(), request.Deadline.Sub(clock()))
			defer cancel()
			err := request.Do(ctx, sdk)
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
		Store: db, Dispatcher: shards, Router: dispatch.NewRouter(shards, dispatch.RouterDeps{}), Sender: outbound,
		Janitor: sweeper, Settings: registry, Catalog: catalog, Erasure: gate, Now: clock, BotID: 123, BotUsername: "ConsoleFixtureBot", AcceptNewChats: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	shards.OnTick(func(context.Context, *dispatch.Shard) { ticked <- struct{}{} })
	for _, component := range []interface {
		Start(context.Context) error
		Stop(context.Context) error
	}{shards, registry, chatService} {
		if err := component.Start(t.Context()); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { stopConsoleTestComponent(t, component.Stop) })
	}
	authorizer, err := authz.New(authz.Deps{Chats: chatService, Reporter: chatService, Sender: outbound, Now: clock})
	if err != nil {
		t.Fatal(err)
	}
	f := newReadFixture(t, func(d *Deps) {
		d.Authz, d.Chats, d.Settings = authorizer, chatService, registry
		d.Erasure = gate
		d.UserErasers = []contract.UserEraser{chatService, registry}
		if summaries != nil {
			d.Summarizers = summaries(chatService, db, gate)
		}
	})
	settleReports := func() {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		select {
		case ticks <- clock():
		case <-ctx.Done():
			t.Fatal("dispatch tick did not start", ctx.Err())
		}
		select {
		case <-ticked:
		case <-ctx.Done():
			t.Fatal("dispatch tick did not finish", ctx.Err())
		}
		// The tick queues reports, then shard work queues writes, and the writer queues completions.
		barrier := func(_ context.Context, _ *dispatch.Shard, done func(error)) { done(nil) }
		if err := shards.RunOnAll(ctx, barrier); err != nil {
			t.Fatal(err)
		}
		if err := db.WriteWait(ctx, func(*sql.Tx) error { return nil }); err != nil {
			t.Fatal(err)
		}
		if err := shards.RunOnAll(ctx, barrier); err != nil {
			t.Fatal(err)
		}
	}
	return f, chatService, db, settleReports
}

func claimCreatorResponse() *http.Response {
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(
		`{"ok":true,"result":{"status":"creator","user":{"id":84},"is_anonymous":false}}`))}
}

func assertClaimOwner(t *testing.T, chatService *chats.Chats, db *store.Store, want int64) {
	t.Helper()
	chat, exists := chatService.State(fixtureChatID)
	if !exists || chat.OwnerID != want {
		t.Fatalf("snapshot owner = %d, exists=%t, want %d", chat.OwnerID, exists, want)
	}
	var owner sql.NullInt64
	err := db.Read().QueryRowContext(t.Context(), `SELECT owner_id FROM chats WHERE chat_id = ?`, fixtureChatID).Scan(&owner)
	if err != nil || owner != (sql.NullInt64{Int64: want, Valid: want != 0}) {
		t.Fatalf("stored owner = %+v, err=%v, want %d", owner, err, want)
	}
}

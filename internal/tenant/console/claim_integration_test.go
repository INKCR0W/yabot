package console

import (
	"context"
	"database/sql"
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
	"github.com/INKCR0W/yabot/internal/platform/janitor"
	"github.com/INKCR0W/yabot/internal/platform/sender"
	"github.com/INKCR0W/yabot/internal/platform/store"
	"github.com/INKCR0W/yabot/internal/platform/telegram"
	"github.com/INKCR0W/yabot/internal/tenant/authz"
	"github.com/INKCR0W/yabot/internal/tenant/chats"
	"github.com/INKCR0W/yabot/internal/tenant/contract"
	"github.com/INKCR0W/yabot/internal/tenant/erasure"
	"github.com/INKCR0W/yabot/internal/tenant/notify"
	"github.com/INKCR0W/yabot/internal/tenant/settings"
)

type discardChatNotices struct{}

func (discardChatNotices) Send(notify.Notice) {}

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
	assertResponse(t, response, http.StatusServiceUnavailable, errorJSON("busy", "The server is busy. Try again later."))
	assertClaimOwner(t, chatService, db, ownerID)
	if got := f.metrics.GetOrCreateCounter(`yabot_console_claim_total{outcome="set_owner_failed"}`).Get(); got != 1 {
		t.Errorf("failed submission metric = %d, want 1", got)
	}
}

func TestClaimRechecksOwnerAfterLiveConfirmation(t *testing.T) {
	const newOwnerID = 43
	for _, test := range []struct {
		name            string
		claimant        int64
		eraseOwnerFirst bool
		publishViaClaim bool
		wantStatus      int
	}{
		{name: "Probe publishes another owner", claimant: ownerID, wantStatus: http.StatusServiceUnavailable},
		{name: "Probe replaces an erased owner", claimant: ownerID, eraseOwnerFirst: true, wantStatus: http.StatusServiceUnavailable},
		{name: "another claim publishes another owner", claimant: ownerID, publishViaClaim: true, wantStatus: http.StatusServiceUnavailable},
		{name: "Probe publishes the claimant", claimant: newOwnerID, wantStatus: http.StatusOK},
	} {
		t.Run(test.name, func(t *testing.T) {
			checking, release := make(chan struct{}), make(chan struct{})
			finishCheck := sync.OnceFunc(func() { close(release) })
			defer finishCheck()
			probeQueued := make(chan struct{})
			f := newLivePatchFixture(t, persistedGeneralETag, nil, func(r *http.Request) (*http.Response, error) {
				switch method := path.Base(r.URL.Path); method {
				case "getChat":
					return telegramTestResponse(fmt.Sprintf(`{"ok":true,"result":{"id":%d,"type":"supergroup","title":"Main room"}}`, fixtureChatID)), nil
				case "getChatMember":
					if err := r.ParseMultipartForm(1024); err != nil {
						return nil, err
					}
					switch user := r.Form.Get("user_id"); user {
					case strconv.FormatInt(test.claimant, 10):
						body := fmt.Sprintf(`{"ok":true,"result":{"status":"creator","user":{"id":%d},"is_anonymous":false}}`, test.claimant)
						return holdTelegramTestResponse(r.Context(), checking, release, body)
					case strconv.Itoa(newOwnerID):
						return telegramTestResponse(`{"ok":true,"result":{"status":"creator","user":{"id":43},"is_anonymous":false}}`), nil
					case "123":
						return telegramTestResponse(`{"ok":true,"result":{"status":"administrator","user":{"id":123},"can_invite_users":true}}`), nil
					default:
						return nil, fmt.Errorf("unexpected Telegram user %q", user)
					}
				case "getChatAdministrators":
					return telegramTestResponse(`{"ok":true,"result":[{"status":"creator","user":{"id":43}}]}`), nil
				default:
					return nil, fmt.Errorf("unexpected Telegram method %q", method)
				}
			}, func(d *chats.Deps) {
				outbound := d.Sender
				d.Sender = enqueueFunc(func(request sender.Request) error {
					if request.Method == "getChatAdministrators" {
						done := request.Done
						request.Done = func(result sender.Result) {
							done(result)
							close(probeQueued)
						}
					}
					return outbound.Enqueue(request)
				})
			})
			before, ok := f.chats.State(fixtureChatID)
			if !ok || before.OwnerID != ownerID || before.State != chats.Active {
				t.Fatalf("initial chat = %+v, present=%t", before, ok)
			}
			if test.eraseOwnerFirst {
				deleted, deleteDone := f.startRequest(t, ownerID, http.MethodPost, deleteURL, `{"confirm":true}`, "")
				f.await(t, deleteDone, "owner erasure response")
				assertResponse(t, deleted, http.StatusOK, `{"ok":true}`)
				assertClaimOwner(t, f.chats, f.db, 0)
				current, _ := f.chats.State(fixtureChatID)
				if current.State != chats.Active {
					t.Fatalf("chat state after erasure = %q, want active", current.State)
				}
			}
			claimed, claimDone := f.startRequest(t, test.claimant, http.MethodPost, detailPath+"/claim", `{}`, "")
			f.await(t, checking, "claim authorization to reach getChatMember")
			if test.publishViaClaim {
				newClaim, newClaimDone := f.startRequest(t, newOwnerID, http.MethodPost, detailPath+"/claim", `{}`, "")
				f.await(t, newClaimDone, "new owner's claim response")
				if newClaim.Code != http.StatusOK {
					t.Fatalf("new owner's claim = %d %s, want 200", newClaim.Code, newClaim.Body)
				}
				// Refill the console's submission budget while the older response is held at Telegram.
				f.now = f.now.Add(time.Minute)
			} else {
				if n, err := f.tasks["chats_probe"](f.ctx); err != nil || n != 1 {
					t.Fatalf("periodic Probe submitted %d chats, err=%v, want one submission", n, err)
				}
				f.await(t, probeQueued, "Probe completion to queue on the shard")
				f.settleChatWrites(t)
			}
			assertClaimOwner(t, f.chats, f.db, newOwnerID)
			current, _ := f.chats.State(fixtureChatID)
			if current.MemberEpoch != before.MemberEpoch {
				t.Fatalf("member epoch changed from %d to %d during claim verification", before.MemberEpoch, current.MemberEpoch)
			}

			finishCheck()
			f.await(t, claimDone, "in-flight claim response")
			if test.wantStatus == http.StatusServiceUnavailable {
				assertResponse(t, claimed, test.wantStatus, errorJSON("busy", "The server is busy. Try again later."))
			} else if claimed.Code != test.wantStatus {
				t.Errorf("in-flight claim = %d %s, want %d", claimed.Code, claimed.Body, test.wantStatus)
			}
			assertClaimOwner(t, f.chats, f.db, newOwnerID)
		})
	}
}

func TestClaimSucceedsWhenPreviousOwnerIsErasedDuringConfirmation(t *testing.T) {
	const previousOwner, claimant int64 = 81, 82
	checking, release := make(chan struct{}), make(chan struct{})
	finishCheck := sync.OnceFunc(func() { close(release) })
	defer finishCheck()
	f := newLivePatchFixture(t, persistedGeneralETag, nil, func(r *http.Request) (*http.Response, error) {
		if method := path.Base(r.URL.Path); method != "getChatMember" {
			return nil, fmt.Errorf("unexpected Telegram method %q", method)
		}
		if err := r.ParseMultipartForm(1024); err != nil {
			return nil, err
		}
		if user := r.Form.Get("user_id"); user != strconv.FormatInt(claimant, 10) {
			return nil, fmt.Errorf("unexpected Telegram user %q", user)
		}
		body := fmt.Sprintf(`{"ok":true,"result":{"status":"creator","user":{"id":%d},"is_anonymous":false}}`, claimant)
		return holdTelegramTestResponse(r.Context(), checking, release, body)
	})
	token, err := f.chats.ClaimToken(previousOwner, fixtureChatID)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.chats.SetOwner(f.ctx, fixtureChatID, previousOwner, token); err != nil {
		t.Fatal(err)
	}
	assertClaimOwner(t, f.chats, f.db, previousOwner)
	before, _ := f.chats.State(fixtureChatID)
	gate := f.console.deps.Erasure
	mark := gate.Mark()

	claimed, claimDone := f.startRequest(t, claimant, http.MethodPost, detailPath+"/claim", `{}`, "")
	f.await(t, checking, "claim authorization to reach getChatMember")
	deleted, deleteDone := f.startRequest(t, previousOwner, http.MethodPost, deleteURL, `{"confirm":true}`, "")
	f.await(t, deleteDone, "previous owner's erasure response")
	assertResponse(t, deleted, http.StatusOK, `{"ok":true}`)
	assertClaimOwner(t, f.chats, f.db, 0)
	cleared, _ := f.chats.State(fixtureChatID)
	if cleared.MemberEpoch != before.MemberEpoch || !gate.Clean(claimant, mark) {
		t.Fatalf("erasure changed the claim epoch or bucket: epoch %d, want %d", cleared.MemberEpoch, before.MemberEpoch)
	}

	finishCheck()
	f.await(t, claimDone, "in-flight claim response")
	if claimed.Code != http.StatusOK {
		t.Errorf("in-flight claim = %d %s, want 200", claimed.Code, claimed.Body)
	}
	assertClaimOwner(t, f.chats, f.db, claimant)
	if got := f.metrics.GetOrCreateCounter(`yabot_console_claim_total{outcome="ok"}`).Get(); got != 1 {
		t.Errorf("successful claim metric = %d, want 1", got)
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

func TestWritesConflictOnOldChatAfterMigration(t *testing.T) {
	const migratedChatID int64 = -1001234567891
	conflict := errorJSON("conflict", "The content has changed. Refresh and try again.")
	for _, tc := range []struct{ name, method, url, body, ifMatch string }{
		{"settings edit", http.MethodPut, settingsURL + "/general", `{"language":"en"}`, `"0"`},
		{"purge", http.MethodPost, detailPath + "/purge", `{"confirm":"Main room"}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var checks atomic.Int64
			f, chatService, db, settleReports := newStoredConsoleFixture(t, func(*http.Request) (*http.Response, error) {
				checks.Add(1)
				body := fmt.Sprintf(`{"ok":false,"error_code":400,"description":"Bad Request: group chat was upgraded to a supergroup chat","parameters":{"migrate_to_chat_id":%d}}`, migratedChatID)
				return &http.Response{StatusCode: http.StatusBadRequest, Body: io.NopCloser(strings.NewReader(body))}, nil
			}, nil)
			write := func() *httptest.ResponseRecorder {
				return f.write(t, tc.method, tc.url, tc.body, tc.ifMatch, signedAuthorization(ownerID, "en", f.now))
			}
			assertResponse(t, write(), http.StatusConflict, conflict)
			settleReports()
			chat, exists := chatService.State(fixtureChatID)
			if !exists || chat.State != chats.Removed || chat.RemovedReason != chats.RemovedMigrated || chat.MigratedTo != migratedChatID || chat.PurgeRequested {
				t.Fatalf("chat after migration = %+v, present=%t", chat, exists)
			}
			var state chats.ChatState
			var reason chats.RemovedReason
			var target int64
			err := db.Read().QueryRowContext(t.Context(), `SELECT state, removed_reason, migrated_to FROM chats WHERE chat_id = ?`, fixtureChatID).Scan(&state, &reason, &target)
			if err != nil || state != chats.Removed || reason != chats.RemovedMigrated || target != migratedChatID {
				t.Fatalf("stored chat state = %q, reason = %q, migration target = %d, err = %v", state, reason, target, err)
			}
			assertResponse(t, write(), http.StatusForbidden, errorJSON("forbidden", "Access denied."))
			if got := checks.Load(); got != 1 {
				t.Errorf("getChatMember calls = %d, want 1", got)
			}
		})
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
	registerGeneralSpec(registry)
	chatService, err := chats.New(chats.Deps{
		Store: db, Dispatcher: shards, Router: dispatch.NewRouter(shards, dispatch.RouterDeps{}), Sender: outbound, Notifier: discardChatNotices{},
		Banned:  func(int64) bool { return false },
		Janitor: sweeper, UserLanguage: func(int64) string { return "" }, Catalog: catalog, Erasure: gate, Now: clock, BotID: 123, BotUsername: "ConsoleFixtureBot", AcceptNewChats: true,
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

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
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/VictoriaMetrics/metrics"
	"github.com/go-telegram/bot/models"

	"github.com/INKCR0W/yabot/internal/platform/dispatch"
	"github.com/INKCR0W/yabot/internal/platform/obs"
	"github.com/INKCR0W/yabot/internal/platform/scheduler"
	"github.com/INKCR0W/yabot/internal/platform/sender"
	"github.com/INKCR0W/yabot/internal/platform/store"
	"github.com/INKCR0W/yabot/internal/tenant/chats"
)

func TestPurgeHTTPAcceptsBeforeLeaveReceiptCommitReplay(t *testing.T) {
	leaving, leaveRelease := make(chan struct{}), make(chan struct{})
	finishLeave := sync.OnceFunc(func() { close(leaveRelease) })
	defer finishLeave()
	writes := make(chan error, 4)
	var leaveCalls atomic.Int64
	f := newLivePatchFixture(t, persistedGeneralETag, nil, func(r *http.Request) (*http.Response, error) {
		switch method := path.Base(r.URL.Path); method {
		case "getChatMember":
			return confirmPublicOwner(r)
		case "leaveChat":
			if leaveCalls.Add(1) != 1 {
				return nil, errors.New("unexpected extra leaveChat")
			}
			return holdTelegramTestResponse(r.Context(), leaving, leaveRelease, `{"ok":true,"result":true}`)
		default:
			return nil, fmt.Errorf("unexpected Telegram method %q", method)
		}
	}, func(d *chats.Deps) {
		d.Store = purgeWriteObserver{Store: d.Store, observeDone: func(err error) { writes <- err }}
	})

	result := startPurgeHTTP(t, f)
	assertPurgeHTTPResponse(t, f.ctx, result, http.StatusAccepted, `{"ok":true}`)
	awaitPurgeWrite(t, f.ctx, writes, nil)
	assertStoredPurgeIntent(t, f, true)
	f.await(t, leaving, "leaveChat to enter the transport")
	if current, ok := f.chats.State(fixtureChatID); !ok || current.State != chats.Active {
		t.Fatalf("chat while leaveChat is in flight = %+v, present=%t, want active", current, ok)
	}
	if err := f.db.WriteWait(f.ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec(`CREATE TABLE removal_targets (id INTEGER PRIMARY KEY);
			CREATE TABLE removal_checks (target_id INTEGER REFERENCES removal_targets(id) DEFERRABLE INITIALLY DEFERRED);
			CREATE TRIGGER check_removal AFTER UPDATE OF state ON chats WHEN NEW.state = 'removed'
			BEGIN INSERT INTO removal_checks VALUES (1); END;`)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	finishLeave()
	awaitPurgeWrite(t, f.ctx, writes, store.ErrAborted)
	f.drainChatShard(t)
	if current, ok := f.chats.State(fixtureChatID); !ok || current.State != chats.Active {
		t.Fatalf("chat after aborted receipt write = %+v, present=%t, want active", current, ok)
	}
	assertStoredPurgeIntent(t, f, true)
	if err := f.db.WriteWait(f.ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec(`INSERT INTO removal_targets VALUES (1)`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	f.tickChatReplay(t)
	awaitPurgeWrite(t, f.ctx, writes, nil)
	f.drainChatShard(t)
	after, ok := f.chats.State(fixtureChatID)
	if !ok || after.State != chats.Removed || after.PurgeAfter != after.RemovedAt {
		t.Fatalf("chat after receipt replay = %+v, present=%t, want removed with immediate purge", after, ok)
	}
	assertStoredPurgeIntent(t, f, false)
	if n, err := f.tasks["chats_purge"](f.ctx); err != nil || n != 1 {
		t.Fatalf("purge sweep = (%d, %v), want (1, nil)", n, err)
	}
	f.assertChatRemoved(t)
	if got := leaveCalls.Load(); got != 1 {
		t.Errorf("leaveChat calls = %d, want 1", got)
	}
}

func TestPurgeHTTPTimeoutIncludesLiveAuthorizationAndAllowsReplay(t *testing.T) {
	synctest.Test(t, testPurgeHTTPTimeoutIncludesLiveAuthorizationAndAllowsReplay)
}

func testPurgeHTTPTimeoutIncludesLiveAuthorizationAndAllowsReplay(t *testing.T) {
	leaving, leaveRelease := make(chan struct{}), make(chan struct{})
	beginLeave := sync.OnceFunc(func() { close(leaving) })
	finishLeave := sync.OnceFunc(func() { close(leaveRelease) })
	defer finishLeave()
	attempts := make(chan error, 4)
	var delayedAuth atomic.Bool
	var leaveEnqueues atomic.Int64
	chatMetrics := metrics.NewSet()
	f := newLivePatchFixture(t, persistedGeneralETag, nil, func(r *http.Request) (*http.Response, error) {
		switch method := path.Base(r.URL.Path); method {
		case "getChatMember":
			if delayedAuth.CompareAndSwap(false, true) {
				time.Sleep(4 * time.Second)
			}
			return confirmPublicOwner(r)
		case "leaveChat":
			beginLeave()
			select {
			case <-leaveRelease:
				response := telegramTestResponse(`{"ok":false,"error_code":500,"description":"Internal Server Error"}`)
				response.StatusCode = http.StatusInternalServerError
				return response, nil
			case <-r.Context().Done():
				return nil, r.Context().Err()
			}
		default:
			return nil, fmt.Errorf("unexpected Telegram method %q", method)
		}
	}, func(d *chats.Deps) {
		d.Metrics = chatMetrics
		outbound := d.Sender
		d.Sender = enqueueFunc(func(req sender.Request) error {
			if req.Method == "leaveChat" {
				leaveEnqueues.Add(1)
			}
			return outbound.Enqueue(req)
		})
		d.Store = purgeWriteObserver{Store: d.Store, observe: func(err error) {
			select {
			case attempts <- err:
			default:
				t.Error("unexpected extra chat write")
			}
		}}
	})
	writerBlocked, releaseWriter := make(chan struct{}), make(chan struct{})
	resumeWriter := sync.OnceFunc(func() { close(releaseWriter) })
	defer resumeWriter()
	blockerDone := make(chan error, 1)
	if err := f.db.Write(func(*sql.Tx) error {
		close(writerBlocked)
		<-releaseWriter
		return nil
	}, func(err error) { blockerDone <- err }); err != nil {
		t.Fatal(err)
	}
	f.await(t, writerBlocked, "store writer to block")
	var tail <-chan error
	for {
		done := make(chan error, 1)
		err := f.db.Write(func(*sql.Tx) error { return nil }, func(err error) { done <- err })
		if errors.Is(err, store.ErrBusy) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		tail = done
	}
	if tail == nil {
		t.Fatal("store write queue had no capacity")
	}

	started := time.Now()
	response, done := f.startRequest(t, ownerID, http.MethodPost, detailPath+"/purge", `{"confirm":"Main room"}`, "")
	awaitPurgeWrite(t, f.ctx, attempts, store.ErrBusy)
	if elapsed := time.Since(started); elapsed != 4*time.Second {
		t.Fatalf("first write attempted at %v, want 4s", elapsed)
	}
	f.tickChatReplay(t)
	awaitPurgeWrite(t, f.ctx, attempts, store.ErrBusy)
	time.Sleep(time.Until(started.Add(12*time.Second - time.Nanosecond)))
	synctest.Wait()
	select {
	case <-done:
		t.Fatal("purge response arrived before the 12s request budget elapsed")
	default:
	}
	time.Sleep(time.Nanosecond)
	synctest.Wait()
	select {
	case <-done:
		assertResponse(t, response, http.StatusServiceUnavailable, errorJSON("busy", "The server is busy. Try again later."))
	default:
		t.Fatal("purge did not return 503 after the 12s request budget elapsed")
	}
	assertStoredPurgeIntent(t, f, false)
	select {
	case <-leaving:
		t.Fatal("leaveChat called before purge intent was stored")
	default:
	}

	resumeWriter()
	awaitPurgeWrite(t, f.ctx, blockerDone, nil)
	awaitPurgeWrite(t, f.ctx, tail, nil)
	f.tickChatReplay(t)
	awaitPurgeWrite(t, f.ctx, attempts, nil)
	f.await(t, leaving, "leaveChat after replay commits")
	assertStoredPurgeIntent(t, f, true)
	before, ok := f.chats.State(fixtureChatID)
	if !ok || before.State != chats.Active || !before.PurgeRequested {
		t.Fatalf("chat after replay = %+v, present=%t, want active with purge intent", before, ok)
	}

	retry := func(phase string) {
		t.Helper()
		enqueuesBefore := leaveEnqueues.Load()
		response, done := f.startRequest(t, ownerID, http.MethodPost, detailPath+"/purge", `{"confirm":"Main room"}`, "")
		f.await(t, done, "purge retry "+phase)
		assertResponse(t, response, http.StatusAccepted, `{"ok":true}`)
		f.drainChatShard(t)
		if current, ok := f.chats.State(fixtureChatID); !ok || current != before {
			t.Fatalf("chat %s = %+v, present=%t, want unchanged %+v", phase, current, ok, before)
		}
		assertStoredPurgeIntent(t, f, true)
		select {
		case err := <-attempts:
			t.Errorf("purge retry %s attempted another chat write: %v", phase, err)
		default:
		}
		if got := leaveEnqueues.Load() - enqueuesBefore; got != 0 {
			t.Errorf("extra leaveChat enqueues %s = %d, want 0", phase, got)
		}
	}
	if got := leaveEnqueues.Load(); got != 1 {
		t.Fatalf("leaveChat enqueues after replay = %d, want 1", got)
	}
	retry("with a pending leave receipt")

	finishLeave()
	synctest.Wait()
	if got := chatMetrics.GetOrCreateCounter(`yabot_chats_effects_total{effect="leave_outcome",outcome="retry"}`).Get(); got == 0 {
		t.Fatal("leaveChat Retry receipt was not applied")
	}
	retry("after the Retry receipt is applied")
}

func (f *livePatchFixture) tickChatReplay(t *testing.T) {
	t.Helper()
	f.drainChatShard(t)
	f.shardClock.Advance(5 * time.Second)
	select {
	case f.shardTicks <- f.shardClock.Now():
	case <-f.ctx.Done():
		t.Fatalf("tick dispatcher: %v", f.ctx.Err())
	}
}

type purgeWriteObserver struct {
	chats.Store
	observe     func(error)
	observeDone func(error)
}

func (s purgeWriteObserver) Write(op store.Op, done func(error)) error {
	if s.observeDone != nil {
		settle := done
		done = func(err error) {
			settle(err)
			s.observeDone(err)
		}
	}
	err := s.Store.Write(op, done)
	if s.observe != nil {
		s.observe(err)
	}
	return err
}

func awaitPurgeWrite(t *testing.T, ctx context.Context, result <-chan error, want error) {
	t.Helper()
	select {
	case err := <-result:
		if !errors.Is(err, want) {
			t.Fatalf("write result = %v, want %v", err, want)
		}
	case <-ctx.Done():
		t.Fatalf("waiting for write result: %v", ctx.Err())
	}
}

type purgeHTTPResult struct {
	response *http.Response
	err      error
}

func startPurgeHTTP(t *testing.T, f *livePatchFixture) <-chan purgeHTTPResult {
	t.Helper()
	server := httptest.NewServer(f.server.Handler())
	t.Cleanup(server.Close)
	ctx, cancel := context.WithCancel(f.ctx)
	t.Cleanup(cancel)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL+detailPath+"/purge", strings.NewReader(`{"confirm":"Main room"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", signedAuthorization(ownerID, "en", f.now))
	result := make(chan purgeHTTPResult, 1)
	go func() {
		resp, err := server.Client().Do(req)
		result <- purgeHTTPResult{response: resp, err: err}
	}()
	return result
}

func assertPurgeHTTPResponse(t *testing.T, ctx context.Context, result <-chan purgeHTTPResult, wantStatus int, wantBody string) {
	t.Helper()
	select {
	case got := <-result:
		if got.err != nil {
			t.Fatal(got.err)
		}
		body, err := io.ReadAll(got.response.Body)
		if err := errors.Join(err, got.response.Body.Close()); err != nil {
			t.Fatal(err)
		}
		if got.response.StatusCode != wantStatus || got.response.Header.Get("Content-Type") != "application/json; charset=utf-8" ||
			strings.TrimSpace(string(body)) != wantBody {
			t.Fatalf("response = %d, %q, %s; want %d and %s", got.response.StatusCode, got.response.Header.Get("Content-Type"), body, wantStatus, wantBody)
		}
	case <-ctx.Done():
		t.Fatalf("waiting for purge HTTP response: %v", ctx.Err())
	}
}

func observeLeaveCompletion(settled chan<- struct{}) func(*chats.Deps) {
	return func(d *chats.Deps) {
		outbound := d.Sender
		d.Sender = enqueueFunc(func(req sender.Request) error {
			if req.Method == "leaveChat" {
				done := req.Done
				req.Done = func(result sender.Result) {
					done(result)
					close(settled)
				}
			}
			return outbound.Enqueue(req)
		})
	}
}

func assertStoredPurgeIntent(t *testing.T, f *livePatchFixture, want bool) {
	t.Helper()
	var got bool
	if err := f.db.Read().QueryRowContext(f.ctx, `SELECT purge_requested FROM chats WHERE chat_id = ?`, fixtureChatID).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("stored purge intent = %t, want %t", got, want)
	}
}

func TestPurgeExpeditesRemovalCommittedDuringLiveAuthorization(t *testing.T) {
	const migratedChatID = -1009876543210
	for _, tc := range []struct {
		name       string
		reason     chats.RemovedReason
		migratedTo int64
	}{
		{"bot kicked", chats.RemovedKicked, 0},
		{"migration found by Probe", chats.RemovedMigrated, migratedChatID},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checking, release := make(chan struct{}), make(chan struct{})
			finishCheck := sync.OnceFunc(func() { close(release) })
			defer finishCheck()
			probeQueued := make(chan struct{})
			clock := scheduler.NewFakeClock(time.Now())
			var leaveEnqueues atomic.Int64
			f := newLivePatchFixture(t, persistedGeneralETag, nil, func(r *http.Request) (*http.Response, error) {
				switch method := path.Base(r.URL.Path); method {
				case "getChatMember":
					return holdTelegramTestResponse(r.Context(), checking, release, publicOwnerResponse)
				case "getChat":
					response := telegramTestResponse(fmt.Sprintf(`{"ok":false,"error_code":400,"description":"Bad Request: group chat was upgraded to a supergroup chat","parameters":{"migrate_to_chat_id":%d}}`, migratedChatID))
					response.StatusCode = http.StatusBadRequest
					return response, nil
				case "leaveChat":
					t.Error("leaveChat called for a removed chat")
					return telegramTestResponse(`{"ok":true,"result":true}`), nil
				default:
					return nil, fmt.Errorf("unexpected Telegram method %q", method)
				}
			}, func(d *chats.Deps) {
				d.Now = clock.Now
				outbound := d.Sender
				d.Sender = enqueueFunc(func(request sender.Request) error {
					if request.Method == "leaveChat" {
						leaveEnqueues.Add(1)
					}
					if request.Method == "getChat" {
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
			if !ok || before.State != chats.Active || before.OwnerID != ownerID {
				t.Fatalf("initial chat = %+v, present=%t, want active with owner %d", before, ok, ownerID)
			}
			purged, purgeDone := f.startRequest(t, ownerID, http.MethodPost, detailPath+"/purge", `{"confirm":"Main room"}`, "")
			f.await(t, checking, "purge authorization to reach getChatMember")

			if tc.migratedTo != 0 {
				if n, err := f.tasks["chats_probe"](f.ctx); err != nil || n != 1 {
					t.Fatalf("periodic Probe = (%d, %v), want (1, nil)", n, err)
				}
				f.await(t, probeQueued, "Probe completion to queue on the shard")
				f.settleChatWrites(t)
			} else {
				chat := models.Chat{ID: before.ChatID, Type: before.Type, Title: before.Title}
				commitPurgeBotMembershipUpdate(t, f, chat, models.ChatMember{Type: models.ChatMemberTypeBanned})
			}
			const retention = 30 * 24 * time.Hour
			removed, ok := f.chats.State(fixtureChatID)
			if !ok || removed.State != chats.Removed || removed.MemberEpoch != before.MemberEpoch || removed.OwnerID != ownerID ||
				removed.RemovedReason != tc.reason || removed.MigratedTo != tc.migratedTo || removed.PurgeAfter != clock.Now().Add(retention).Unix() {
				t.Fatalf("chat after removal = %+v, present=%t, want %s in epoch %d with owner %d, migration target %d and normal retention",
					removed, ok, tc.reason, before.MemberEpoch, ownerID, tc.migratedTo)
			}

			clock.Advance(time.Minute)
			finishCheck()
			f.await(t, purgeDone, "purge response")
			assertResponse(t, purged, http.StatusAccepted, `{"ok":true}`)
			want := removed
			want.PurgeAfter = clock.Now().Unix()
			if after, ok := f.chats.State(fixtureChatID); !ok || after != want {
				t.Fatalf("chat after purge = %+v, present=%t, want %+v", after, ok, want)
			}
			var purgeAfter int64
			if err := f.db.Read().QueryRowContext(f.ctx, `SELECT purge_after FROM chats WHERE chat_id = ?`, fixtureChatID).Scan(&purgeAfter); err != nil || purgeAfter != want.PurgeAfter {
				t.Fatalf("stored purge_after = %d, err=%v, want %d", purgeAfter, err, want.PurgeAfter)
			}
			assertStoredPurgeIntent(t, f, false)
			if got := leaveEnqueues.Load(); got != 0 {
				t.Errorf("leaveChat enqueues = %d, want 0", got)
			}
			if n, err := f.tasks["chats_purge"](f.ctx); err != nil || n != 1 {
				t.Fatalf("purge sweep = (%d, %v), want (1, nil)", n, err)
			}
			if _, exists := f.chats.State(fixtureChatID); exists {
				t.Error("chat still in snapshot after janitor cleared it")
			}
			f.assertChatRemoved(t)
		})
	}
}

func TestPurgeRejectsChangesDuringLiveAuthorization(t *testing.T) {
	const renamedRoom = "Renamed room"
	for _, tc := range []struct {
		name       string
		rejoin     bool
		probe      bool
		wantOwner  int64
		wantTitle  string
		wantStatus int
		wantBody   string
	}{
		{"bot rejoins renamed chat", true, false, ownerID, renamedRoom, http.StatusConflict, errorJSON("conflict", "The content has changed. Refresh and try again.")},
		{"bot rejoins without an owner", true, false, 0, "Main room", http.StatusConflict, errorJSON("conflict", "The content has changed. Refresh and try again.")},
		{"probe commits new owner and title", false, true, otherUserID, renamedRoom, http.StatusForbidden, errorJSON("forbidden", "Access denied.")},
		{"new owner claims", false, false, otherUserID, "Main room", http.StatusForbidden, errorJSON("forbidden", "Access denied.")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checking, release := make(chan struct{}), make(chan struct{})
			probeQueued := make(chan struct{})
			finishCheck := sync.OnceFunc(func() { close(release) })
			defer finishCheck()
			var ownerChecks, leaveCalls atomic.Int64
			f := newLivePatchFixture(t, persistedGeneralETag, nil, func(r *http.Request) (*http.Response, error) {
				switch method := path.Base(r.URL.Path); method {
				case "getChat":
					return telegramTestResponse(fmt.Sprintf(`{"ok":true,"result":{"id":%d,"type":"supergroup","title":%q}}`, fixtureChatID, renamedRoom)), nil
				case "getChatMember":
					if err := r.ParseMultipartForm(1024); err != nil {
						return nil, err
					}
					switch user := r.Form.Get("user_id"); user {
					case strconv.Itoa(ownerID):
						if ownerChecks.Add(1) == 1 {
							return holdTelegramTestResponse(r.Context(), checking, release, publicOwnerResponse)
						}
						return telegramTestResponse(publicOwnerResponse), nil
					case strconv.Itoa(otherUserID):
						return claimCreatorResponse(), nil
					case "123":
						return telegramTestResponse(`{"ok":true,"result":{"status":"administrator","user":{"id":123},"can_invite_users":true}}`), nil
					default:
						return nil, fmt.Errorf("unexpected Telegram user %q", user)
					}
				case "getChatAdministrators":
					return telegramTestResponse(fmt.Sprintf(`{"ok":true,"result":[{"status":"creator","user":{"id":%d}}]}`, otherUserID)), nil
				case "leaveChat":
					leaveCalls.Add(1)
					return telegramTestResponse(`{"ok":true,"result":true}`), nil
				default:
					return nil, fmt.Errorf("unexpected Telegram method %q", method)
				}
			}, func(d *chats.Deps) {
				outbound := d.Sender
				d.Sender = enqueueFunc(func(request sender.Request) error {
					if request.Class == sender.Background && request.Method != "leaveChat" && !tc.probe {
						return sender.ErrBusy
					}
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
			if !ok || before.State != chats.Active || before.OwnerID != ownerID {
				t.Fatalf("initial chat = %+v, present=%t", before, ok)
			}
			purged, purgeDone := f.startRequest(t, ownerID, http.MethodPost, detailPath+"/purge", `{"confirm":"Main room"}`, "")
			f.await(t, checking, "purge authorization to reach getChatMember")
			if tc.rejoin {
				chat := models.Chat{ID: before.ChatID, Title: before.Title, Type: before.Type}
				if err := applyConsoleBotRejoin(f.router, chat, tc.wantTitle, time.Now(), livePatchWait); err != nil {
					t.Fatal(err)
				}
			}
			if tc.probe {
				if n, err := f.tasks["chats_probe"](f.ctx); err != nil || n != 1 {
					t.Fatalf("periodic Probe submitted %d chats, err=%v, want one submission", n, err)
				}
				f.await(t, probeQueued, "Probe completion to queue on the shard")
				f.settleChatWrites(t)
			} else if tc.wantOwner != 0 {
				claimed, claimDone := f.startRequest(t, tc.wantOwner, http.MethodPost, detailPath+"/claim", `{}`, "")
				f.await(t, claimDone, "claim response")
				if claimed.Code != http.StatusOK {
					t.Fatalf("claim = %d %s, want 200", claimed.Code, claimed.Body)
				}
			}
			assertClaimOwner(t, f.chats, f.db, tc.wantOwner)
			current, ok := f.chats.State(fixtureChatID)
			if !ok || current.State != chats.Active || current.Title != tc.wantTitle || current.PurgeAfter != 0 || (current.MemberEpoch != before.MemberEpoch) != tc.rejoin {
				t.Fatalf("chat before authorization finishes = %+v, present=%t, initial epoch=%d", current, ok, before.MemberEpoch)
			}

			finishCheck()
			f.await(t, purgeDone, "purge response")
			assertResponse(t, purged, tc.wantStatus, tc.wantBody)
			if got := leaveCalls.Load(); got != 0 {
				t.Errorf("leaveChat calls = %d, want 0", got)
			}
			if after, ok := f.chats.State(fixtureChatID); !ok || after != current {
				t.Errorf("chat after rejected purge = %+v, present=%t, want %+v", after, ok, current)
			}
			assertPurgePreservesStoredChat(t, f, chats.Active, tc.wantOwner, tc.wantTitle, 0)
		})
	}
}

func TestPurgeRejectsBotDemotionBeforeLeave(t *testing.T) {
	for _, tc := range []struct {
		name  string
		title string
	}{
		{name: "during live authorization", title: "Main room"},
		{name: "during live authorization with renamed chat", title: "Renamed room"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			entered, release := make(chan struct{}), make(chan struct{})
			resume := sync.OnceFunc(func() { close(release) })
			defer resume()
			var leaveEnqueues, leaveCalls atomic.Int64
			f := newLivePatchFixture(t, persistedGeneralETag, nil, func(r *http.Request) (*http.Response, error) {
				switch method := path.Base(r.URL.Path); method {
				case "getChatMember":
					return holdTelegramTestResponse(r.Context(), entered, release, publicOwnerResponse)
				case "leaveChat":
					leaveCalls.Add(1)
					return telegramTestResponse(`{"ok":true,"result":true}`), nil
				default:
					return nil, fmt.Errorf("unexpected Telegram method %q", method)
				}
			}, func(d *chats.Deps) {
				outbound := d.Sender
				d.Sender = enqueueFunc(func(request sender.Request) error {
					if request.Method == "leaveChat" {
						leaveEnqueues.Add(1)
					} else if request.Class == sender.Background {
						return sender.ErrBusy
					}
					return outbound.Enqueue(request)
				})
			})
			before, ok := f.chats.State(fixtureChatID)
			if !ok || before.State != chats.Active || before.OwnerID != ownerID {
				t.Fatalf("initial chat = %+v, present=%t, want active with owner %d", before, ok, ownerID)
			}
			purged, done := f.startRequest(t, ownerID, http.MethodPost, detailPath+"/purge", `{"confirm":"Main room"}`, "")
			f.await(t, entered, "purge authorization to reach getChatMember")
			chat := models.Chat{ID: before.ChatID, Type: before.Type, Title: tc.title}
			commitPurgeBotMembershipUpdate(t, f, chat, models.ChatMember{Type: models.ChatMemberTypeMember, Member: &models.ChatMemberMember{}})
			demoted, ok := f.chats.State(fixtureChatID)
			if !ok || demoted.State != chats.Onboarding || demoted.MemberEpoch != before.MemberEpoch || demoted.OwnerID != before.OwnerID || demoted.Title != tc.title {
				t.Fatalf("chat after bot demotion = %+v, present=%t, want onboarding with epoch %d, owner %d and title %q", demoted, ok, before.MemberEpoch, before.OwnerID, tc.title)
			}

			resume()
			f.await(t, done, "purge response")
			assertResponse(t, purged, http.StatusForbidden, errorJSON("forbidden", "Access denied."))
			if got := leaveEnqueues.Load(); got != 0 {
				t.Errorf("leaveChat enqueues = %d, want 0", got)
			}
			if got := leaveCalls.Load(); got != 0 {
				t.Errorf("leaveChat calls = %d, want 0", got)
			}
			if after, ok := f.chats.State(fixtureChatID); !ok || after != demoted {
				t.Errorf("chat after rejected purge = %+v, present=%t, want %+v", after, ok, demoted)
			}
			assertPurgePreservesStoredChat(t, f, chats.Onboarding, before.OwnerID, tc.title, 0)
		})
	}
}

func TestPurgeRejectsErasedOwnerBeforeCheckingStaleTitle(t *testing.T) {
	checking, release := make(chan struct{}), make(chan struct{})
	finishCheck := sync.OnceFunc(func() { close(release) })
	defer finishCheck()
	var leaveCalls atomic.Int64
	f := newLivePatchFixture(t, persistedGeneralETag, nil, func(r *http.Request) (*http.Response, error) {
		switch method := path.Base(r.URL.Path); method {
		case "getChatMember":
			return holdTelegramTestResponse(r.Context(), checking, release, publicOwnerResponse)
		case "leaveChat":
			leaveCalls.Add(1)
			return telegramTestResponse(`{"ok":true,"result":true}`), nil
		default:
			return nil, fmt.Errorf("unexpected Telegram method %q", method)
		}
	})
	before, ok := f.chats.State(fixtureChatID)
	if !ok || before.State != chats.Active || before.OwnerID != ownerID || before.Title != "Main room" {
		t.Fatalf("initial chat = %+v, present=%t, want active Main room with owner %d", before, ok, ownerID)
	}
	purged, purgeDone := f.startRequest(t, ownerID, http.MethodPost, detailPath+"/purge", `{"confirm":"Main room"}`, "")
	f.await(t, checking, "purge authorization to reach getChatMember")

	const renamedRoom = "Renamed room"
	chat := models.Chat{ID: before.ChatID, Type: before.Type, Title: renamedRoom}
	commitPurgeBotMembershipUpdate(t, f, chat, models.ChatMember{
		Type:          models.ChatMemberTypeAdministrator,
		Administrator: &models.ChatMemberAdministrator{CanInviteUsers: true, CanPinMessages: true},
	})
	deleted, deleteDone := f.startRequest(t, ownerID, http.MethodPost, deleteURL, `{"confirm":true}`, "")
	f.await(t, deleteDone, "user erasure response")
	assertResponse(t, deleted, http.StatusOK, `{"ok":true}`)
	current, ok := f.chats.State(fixtureChatID)
	if !ok || current.State != chats.Active || current.MemberEpoch != before.MemberEpoch || current.OwnerID != 0 || current.Title != renamedRoom {
		t.Fatalf("chat after rename and erasure = %+v, present=%t, want active %q in epoch %d without an owner", current, ok, renamedRoom, before.MemberEpoch)
	}

	finishCheck()
	f.await(t, purgeDone, "purge response")
	assertResponse(t, purged, http.StatusForbidden, errorJSON("forbidden", "Access denied."))
	if got := leaveCalls.Load(); got != 0 {
		t.Errorf("leaveChat calls = %d, want 0", got)
	}
	assertPurgePreservesStoredChat(t, f, chats.Active, 0, renamedRoom, 0)
}

func commitPurgeBotMembershipUpdate(t *testing.T, f *livePatchFixture, chat models.Chat, member models.ChatMember) {
	t.Helper()
	admin := models.ChatMember{
		Type: models.ChatMemberTypeAdministrator, Administrator: &models.ChatMemberAdministrator{CanInviteUsers: true},
	}
	commitPurgeBotMembershipTransition(t, f, time.Now(), 1, chat, admin, member)
}

func commitPurgeBotMembershipTransition(t *testing.T, f *livePatchFixture, now time.Time, updateID int64, chat models.Chat, old, member models.ChatMember) {
	t.Helper()
	update := &models.Update{ID: updateID, MyChatMember: &models.ChatMemberUpdated{
		Chat:          chat,
		Date:          int(now.Unix()),
		OldChatMember: old,
		NewChatMember: member,
	}}
	if err := f.router.Accept(update, now).Wait(livePatchWait); err != nil {
		t.Fatalf("commit bot membership update: %v", err)
	}
}

func TestSecondPurgeConflictsAfterJanitorClearsChatDuringLiveAuthorization(t *testing.T) {
	leaving, leaveRelease := make(chan struct{}), make(chan struct{})
	leaveSettled := make(chan struct{})
	checking, checkRelease := make(chan struct{}), make(chan struct{})
	finishLeave := sync.OnceFunc(func() { close(leaveRelease) })
	finishCheck := sync.OnceFunc(func() { close(checkRelease) })
	defer finishLeave()
	defer finishCheck()
	var checks, leaves atomic.Int64
	f := newLivePatchFixture(t, persistedGeneralETag, nil, func(r *http.Request) (*http.Response, error) {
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
	const url, body = detailPath + "/purge", `{"confirm":"Main room"}`
	first, firstDone := f.startRequest(t, ownerID, http.MethodPost, url, body, "")
	f.await(t, leaving, "first purge to call leaveChat")
	f.await(t, firstDone, "first purge response")
	assertResponse(t, first, http.StatusAccepted, `{"ok":true}`)
	second, secondDone := f.startRequest(t, ownerID, http.MethodPost, url, body, "")
	f.await(t, checking, "second purge authorization to reach getChatMember")

	finishLeave()
	f.await(t, leaveSettled, "leaveChat completion to queue on the shard")
	f.settleChatWrites(t)
	if n, err := f.tasks["chats_purge"](f.ctx); err != nil || n != 1 {
		t.Fatalf("purge sweep = (%d, %v), want (1, nil)", n, err)
	}
	if _, exists := f.chats.State(fixtureChatID); exists {
		t.Fatal("chat still in snapshot after janitor cleared it")
	}
	f.assertChatRemoved(t)

	finishCheck()
	f.await(t, secondDone, "second purge response")
	assertResponse(t, second, http.StatusConflict, errorJSON("conflict", "The content has changed. Refresh and try again."))
	if got := leaves.Load(); got != 1 {
		t.Errorf("leaveChat calls across both purges = %d, want 1 for the first purge", got)
	}
	f.assertChatRemoved(t)
}

func TestPurgeReceiptDoesNotChangeMembershipAfterRejoin(t *testing.T) {
	for _, tc := range []struct {
		name        string
		departAgain bool
	}{
		{name: "still in the chat"},
		{name: "removed again in the same second", departAgain: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			leaving, leaveRelease, leaveSettled := make(chan struct{}), make(chan struct{}), make(chan struct{})
			finishLeave := sync.OnceFunc(func() { close(leaveRelease) })
			defer finishLeave()
			var leaveCalls atomic.Int64
			now := time.Now()
			f := newLivePatchFixture(t, persistedGeneralETag, nil, func(r *http.Request) (*http.Response, error) {
				switch method := path.Base(r.URL.Path); method {
				case "getChatMember":
					return confirmPublicOwner(r)
				case "leaveChat":
					if leaveCalls.Add(1) != 1 {
						return nil, errors.New("unexpected extra leaveChat")
					}
					return holdTelegramTestResponse(r.Context(), leaving, leaveRelease, `{"ok":true,"result":true}`)
				default:
					return nil, fmt.Errorf("unexpected Telegram method %q", method)
				}
			}, func(d *chats.Deps) {
				d.Now = func() time.Time { return now }
				outbound := d.Sender
				d.Sender = enqueueFunc(func(req sender.Request) error {
					if req.Method != "leaveChat" && req.Class == sender.Background {
						return sender.ErrBusy
					}
					return outbound.Enqueue(req)
				})
			}, observeLeaveCompletion(leaveSettled))
			before, ok := f.chats.State(fixtureChatID)
			if !ok || before.State != chats.Active {
				t.Fatalf("initial chat = %+v, present=%t, want active", before, ok)
			}
			purged, purgeDone := f.startRequest(t, ownerID, http.MethodPost, detailPath+"/purge", `{"confirm":"Main room"}`, "")
			f.await(t, leaving, "purge to call leaveChat")
			f.await(t, purgeDone, "purge response")
			assertResponse(t, purged, http.StatusAccepted, `{"ok":true}`)

			chat := models.Chat{ID: before.ChatID, Type: before.Type, Title: before.Title}
			admin := models.ChatMember{Type: models.ChatMemberTypeAdministrator,
				Administrator: &models.ChatMemberAdministrator{CanInviteUsers: true}}
			left := models.ChatMember{Type: models.ChatMemberTypeLeft}
			commitPurgeBotMembershipTransition(t, f, now, 1, chat, admin, left)
			firstRemoval, ok := f.chats.State(fixtureChatID)
			if !ok || firstRemoval.State != chats.Removed || firstRemoval.MemberEpoch != before.MemberEpoch ||
				firstRemoval.RemovedAt != now.Unix() || firstRemoval.PurgeAfter != firstRemoval.RemovedAt {
				t.Fatalf("first removal = %+v, present=%t, want immediate purge in epoch %d", firstRemoval, ok, before.MemberEpoch)
			}
			commitPurgeBotMembershipTransition(t, f, now, 2, chat, left, admin)
			current, ok := f.chats.State(fixtureChatID)
			if !ok || current.State != chats.Active || current.MemberEpoch == before.MemberEpoch || current.PurgeAfter != 0 {
				t.Fatalf("after rejoin = %+v, present=%t, want active with a new epoch", current, ok)
			}
			if tc.departAgain {
				commitPurgeBotMembershipTransition(t, f, now, 3, chat, admin, left)
				secondRemoval, ok := f.chats.State(fixtureChatID)
				const retention = 30 * 24 * time.Hour
				if !ok || secondRemoval.State != chats.Removed || secondRemoval.MemberEpoch != current.MemberEpoch ||
					secondRemoval.RemovedAt != firstRemoval.RemovedAt || secondRemoval.PurgeAfter != now.Add(retention).Unix() {
					t.Fatalf("second removal = %+v, present=%t, want removal in epoch %d with ordinary retention", secondRemoval, ok, current.MemberEpoch)
				}
				current = secondRemoval
			}

			finishLeave()
			f.await(t, leaveSettled, "leaveChat completion to queue on the shard")
			f.settleChatWrites(t)
			if after, ok := f.chats.State(fixtureChatID); !ok || after != current {
				t.Errorf("chat after old leaveChat response = %+v, present=%t, want %+v", after, ok, current)
			}
			if n, err := f.tasks["chats_purge"](f.ctx); err != nil || n != 0 {
				t.Errorf("purge sweep = (%d, %v), want (0, nil)", n, err)
			}
			assertPurgePreservesStoredChat(t, f, current.State, current.OwnerID, current.Title, current.PurgeAfter)
			if got := leaveCalls.Load(); got != 1 {
				t.Errorf("leaveChat calls = %d, want 1", got)
			}
		})
	}
}

func applyConsoleBotRejoin(router *dispatch.Router, chat models.Chat, rejoinTitle string, now time.Time, wait time.Duration) error {
	admin := models.ChatMember{Type: models.ChatMemberTypeAdministrator, Administrator: &models.ChatMemberAdministrator{CanInviteUsers: true}}
	left := models.ChatMember{Type: models.ChatMemberTypeLeft}
	for i, pair := range [][2]models.ChatMember{{admin, left}, {left, admin}} {
		update := &models.Update{ID: int64(i + 1), MyChatMember: &models.ChatMemberUpdated{
			Chat: chat, Date: int(now.Unix()), OldChatMember: pair[0], NewChatMember: pair[1],
		}}
		if err := router.Accept(update, now).Wait(wait); err != nil {
			return fmt.Errorf("settle membership update %d: %w", update.ID, err)
		}
		chat.Title = rejoinTitle
	}
	return nil
}

func assertPurgePreservesStoredChat(t *testing.T, f *livePatchFixture, wantState chats.ChatState, wantOwner int64, wantTitle string, wantPurgeAfter int64) {
	t.Helper()
	var state chats.ChatState
	var owner sql.NullInt64
	var purgeAfter sql.NullInt64
	var title, etag, data string
	var audits int
	err := f.db.Read().QueryRowContext(f.ctx, `SELECT c.state, c.owner_id, c.title, c.purge_after, s.etag, s.data,
		(SELECT count(*) FROM settings_audit AS a WHERE a.chat_id = c.chat_id AND a.feature = s.feature)
		FROM chats AS c JOIN chat_settings AS s USING (chat_id) WHERE c.chat_id = ? AND s.feature = 'general'`, fixtureChatID).
		Scan(&state, &owner, &title, &purgeAfter, &etag, &data, &audits)
	if err != nil {
		t.Fatal(err)
	}
	if state != wantState || owner != (sql.NullInt64{Int64: wantOwner, Valid: wantOwner != 0}) || title != wantTitle ||
		purgeAfter != (sql.NullInt64{Int64: wantPurgeAfter, Valid: wantPurgeAfter != 0}) ||
		etag != persistedGeneralETag || data != `{"language":"zh-Hans"}` || audits != 1 {
		t.Errorf("stored chat state=%q owner=%+v title=%q purge_after=%v etag=%q data=%q audits=%d, want state=%q owner=%d title=%q purge_after=%d with saved settings",
			state, owner, title, purgeAfter, etag, data, audits, wantState, wantOwner, wantTitle, wantPurgeAfter)
	}
	assertStoredPurgeIntent(t, f, false)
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

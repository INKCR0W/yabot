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
	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"

	"github.com/INKCR0W/yabot/internal/platform/dispatch"
	"github.com/INKCR0W/yabot/internal/platform/i18n"
	"github.com/INKCR0W/yabot/internal/platform/janitor"
	"github.com/INKCR0W/yabot/internal/platform/obs"
	"github.com/INKCR0W/yabot/internal/platform/scheduler"
	"github.com/INKCR0W/yabot/internal/platform/sender"
	"github.com/INKCR0W/yabot/internal/platform/store"
	"github.com/INKCR0W/yabot/internal/platform/telegram"
	"github.com/INKCR0W/yabot/internal/tenant/authz"
	"github.com/INKCR0W/yabot/internal/tenant/chats"
	"github.com/INKCR0W/yabot/internal/tenant/contract"
	"github.com/INKCR0W/yabot/internal/tenant/erasure"
	"github.com/INKCR0W/yabot/internal/tenant/settings"
)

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
			f := newLivePatchFixture(t, persistedGeneralETag, nil, func(r *http.Request) (*http.Response, error) {
				switch method := path.Base(r.URL.Path); method {
				case "getChatMember":
					return holdTelegramTestResponse(r.Context(), checking, release, publicOwnerResponse)
				case "getChat":
					response := telegramTestResponse(fmt.Sprintf(`{"ok":false,"error_code":400,"description":"Bad Request: group chat was upgraded to a supergroup chat","parameters":{"migrate_to_chat_id":%d}}`, migratedChatID))
					response.StatusCode = http.StatusBadRequest
					return response, nil
				case "leaveChat":
					response := telegramTestResponse(`{"ok":false,"error_code":403,"description":"Forbidden: bot is not a member of the group chat"}`)
					response.StatusCode = http.StatusForbidden
					return response, nil
				default:
					return nil, fmt.Errorf("unexpected Telegram method %q", method)
				}
			}, func(d *chats.Deps) {
				d.Now = clock.Now
				outbound := d.Sender
				d.Sender = enqueueFunc(func(request sender.Request) error {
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
			assertResponse(t, purged, http.StatusOK, `{"ok":true}`)
			want := removed
			want.PurgeAfter = clock.Now().Unix()
			if after, ok := f.chats.State(fixtureChatID); !ok || after != want {
				t.Fatalf("chat after purge = %+v, present=%t, want %+v", after, ok, want)
			}
			var purgeAfter int64
			if err := f.db.Read().QueryRowContext(f.ctx, `SELECT purge_after FROM chats WHERE chat_id = ?`, fixtureChatID).Scan(&purgeAfter); err != nil || purgeAfter != want.PurgeAfter {
				t.Fatalf("stored purge_after = %d, err=%v, want %d", purgeAfter, err, want.PurgeAfter)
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
		{"bot rejoins renamed chat", true, false, ownerID, renamedRoom, http.StatusConflict, errorJSON("conflict", "The request conflicts with the current state.")},
		{"bot rejoins without an owner", true, false, 0, "Main room", http.StatusConflict, errorJSON("conflict", "The request conflicts with the current state.")},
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
					if request.Class == sender.Background && !tc.probe {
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
		name   string
		title  string
		queued bool
	}{
		{name: "during live authorization", title: "Main room"},
		{name: "during live authorization with renamed chat", title: "Renamed room"},
		{name: "after sender enqueue", title: "Main room", queued: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			entered, release := make(chan struct{}), make(chan struct{})
			resume := sync.OnceFunc(func() { close(release) })
			defer resume()
			var leaveEnqueues, leaveCalls atomic.Int64
			f := newLivePatchFixture(t, persistedGeneralETag, nil, func(r *http.Request) (*http.Response, error) {
				switch method := path.Base(r.URL.Path); method {
				case "getChatMember":
					if !tc.queued {
						return holdTelegramTestResponse(r.Context(), entered, release, publicOwnerResponse)
					}
					return telegramTestResponse(publicOwnerResponse), nil
				case "leaveChat":
					leaveCalls.Add(1)
					return telegramTestResponse(`{"ok":true,"result":true}`), nil
				default:
					return nil, fmt.Errorf("unexpected Telegram method %q", method)
				}
			}, func(d *chats.Deps) {
				outbound := d.Sender
				d.Sender = enqueueFunc(func(request sender.Request) error {
					if request.Class == sender.Background {
						return sender.ErrBusy
					}
					if request.Method == "leaveChat" {
						leaveEnqueues.Add(1)
						if tc.queued {
							send := request.Do
							request.Do = func(ctx context.Context, b *bot.Bot) error {
								close(entered)
								select {
								case <-release:
									return send(ctx, b)
								case <-ctx.Done():
									return ctx.Err()
								}
							}
						}
					}
					return outbound.Enqueue(request)
				})
			})
			before, ok := f.chats.State(fixtureChatID)
			if !ok || before.State != chats.Active || before.OwnerID != ownerID {
				t.Fatalf("initial chat = %+v, present=%t, want active with owner %d", before, ok, ownerID)
			}
			purged, done := f.startRequest(t, ownerID, http.MethodPost, detailPath+"/purge", `{"confirm":"Main room"}`, "")
			f.await(t, entered, "purge to reach the blocked call")
			chat := models.Chat{ID: before.ChatID, Type: before.Type, Title: tc.title}
			commitPurgeBotMembershipUpdate(t, f, chat, models.ChatMember{Type: models.ChatMemberTypeMember, Member: &models.ChatMemberMember{}})
			demoted, ok := f.chats.State(fixtureChatID)
			if !ok || demoted.State != chats.Onboarding || demoted.MemberEpoch != before.MemberEpoch || demoted.OwnerID != before.OwnerID || demoted.Title != tc.title {
				t.Fatalf("chat after bot demotion = %+v, present=%t, want onboarding with epoch %d, owner %d and title %q", demoted, ok, before.MemberEpoch, before.OwnerID, tc.title)
			}

			resume()
			f.await(t, done, "purge response")
			assertResponse(t, purged, http.StatusForbidden, errorJSON("forbidden", "Access denied."))
			var wantEnqueues int64
			if tc.queued {
				wantEnqueues = 1
			}
			if got := leaveEnqueues.Load(); got != wantEnqueues {
				t.Errorf("leaveChat enqueues = %d, want %d", got, wantEnqueues)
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

func TestPurgePreservesSendRejectionAfterBotIsKicked(t *testing.T) {
	for _, tc := range []struct {
		name   string
		demote bool
	}{
		{name: "bot demoted to member", demote: true},
		{name: "ownership transferred and reclaimed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sending, release := make(chan struct{}), make(chan struct{})
			resumeSend := sync.OnceFunc(func() { close(release) })
			defer resumeSend()
			type leaveReceipt struct {
				result sender.Result
				settle func(sender.Result)
			}
			receipts := make(chan leaveReceipt, 1)
			var leaveCalls atomic.Int64
			clock := scheduler.NewFakeClock(time.Now())
			f := newLivePatchFixture(t, persistedGeneralETag, nil, func(r *http.Request) (*http.Response, error) {
				switch method := path.Base(r.URL.Path); method {
				case "getChatMember":
					return confirmPublicOwner(r)
				case "leaveChat":
					leaveCalls.Add(1)
					return telegramTestResponse(`{"ok":true,"result":true}`), nil
				default:
					return nil, fmt.Errorf("unexpected Telegram method %q", method)
				}
			}, func(d *chats.Deps) {
				d.Now = clock.Now
				outbound := d.Sender
				d.Sender = enqueueFunc(func(request sender.Request) error {
					if request.Class == sender.Background {
						return sender.ErrBusy
					}
					if request.Method == "leaveChat" {
						send, settle := request.Do, request.Done
						request.Do = func(ctx context.Context, b *bot.Bot) error {
							close(sending)
							select {
							case <-release:
								return send(ctx, b)
							case <-ctx.Done():
								return ctx.Err()
							}
						}
						request.Done = func(result sender.Result) {
							receipts <- leaveReceipt{result: result, settle: settle}
						}
					}
					return outbound.Enqueue(request)
				})
			})
			before, ok := f.chats.State(fixtureChatID)
			if !ok || before.State != chats.Active || before.OwnerID != ownerID {
				t.Fatalf("initial chat = %+v, present=%t", before, ok)
			}
			purged, done := f.startRequest(t, ownerID, http.MethodPost, detailPath+"/purge", `{"confirm":"Main room"}`, "")
			f.await(t, sending, "sender to reach the queued purge")

			chat := models.Chat{ID: before.ChatID, Type: before.Type, Title: before.Title}
			admin := models.ChatMember{
				Type: models.ChatMemberTypeAdministrator, Administrator: &models.ChatMemberAdministrator{CanInviteUsers: true},
			}
			botMember := admin
			now := clock.Now()
			if tc.demote {
				botMember = models.ChatMember{Type: models.ChatMemberTypeMember, Member: &models.ChatMemberMember{}}
				commitPurgeBotMembershipTransition(t, f, now, 1, chat, admin, botMember)
			} else {
				setPurgeTestOwner(t, f, otherUserID)
			}
			resumeSend()
			var receipt leaveReceipt
			select {
			case receipt = <-receipts:
			case <-f.ctx.Done():
				t.Fatalf("waiting for pre-send rejection: %v", f.ctx.Err())
			}
			if !errors.Is(receipt.result.Err, chats.ErrForbidden) {
				t.Errorf("pre-send error = %v, want ErrForbidden", receipt.result.Err)
			}
			if !tc.demote {
				setPurgeTestOwner(t, f, ownerID)
			}
			commitPurgeBotMembershipTransition(t, f, now, 2, chat, botMember, models.ChatMember{Type: models.ChatMemberTypeBanned})
			const retention = 30 * 24 * time.Hour
			removed, ok := f.chats.State(fixtureChatID)
			if !ok || removed.State != chats.Removed || removed.RemovedReason != chats.RemovedKicked ||
				removed.MemberEpoch != before.MemberEpoch || removed.OwnerID != ownerID ||
				removed.PurgeAfter != now.Add(retention).Unix() {
				t.Fatalf("chat before settlement = %+v, present=%t, want removal with 30-day retention", removed, ok)
			}

			receipt.settle(receipt.result)
			f.await(t, done, "purge response")
			assertResponse(t, purged, http.StatusForbidden, errorJSON("forbidden", "Access denied."))
			if got := leaveCalls.Load(); got != 0 {
				t.Errorf("leaveChat calls = %d, want 0", got)
			}
			if n, err := f.tasks["chats_purge"](f.ctx); err != nil || n != 0 {
				t.Errorf("purge sweep = (%d, %v), want (0, nil)", n, err)
			}
			if after, ok := f.chats.State(fixtureChatID); !ok || after != removed {
				t.Errorf("chat after rejected purge = %+v, present=%t, want %+v", after, ok, removed)
			}
			assertPurgePreservesStoredChat(t, f, chats.Removed, ownerID, before.Title, removed.PurgeAfter)
		})
	}
}

func setPurgeTestOwner(t *testing.T, f *livePatchFixture, userID int64) {
	t.Helper()
	token, err := f.chats.ClaimToken(userID, fixtureChatID)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.chats.SetOwner(f.ctx, fixtureChatID, userID, token); err != nil {
		t.Fatal(err)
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

func TestQueuedPurgeRejectsErasedOwnerAfterBotLeaves(t *testing.T) {
	sending, release := make(chan struct{}), make(chan struct{})
	resumeSend := sync.OnceFunc(func() { close(release) })
	defer resumeSend()
	var leaveCalls atomic.Int64
	f := newLivePatchFixture(t, persistedGeneralETag, nil, func(r *http.Request) (*http.Response, error) {
		switch method := path.Base(r.URL.Path); method {
		case "getChatMember":
			return confirmPublicOwner(r)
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
				send := request.Do
				request.Do = func(ctx context.Context, b *bot.Bot) error {
					close(sending)
					select {
					case <-release:
						return send(ctx, b)
					case <-ctx.Done():
						return ctx.Err()
					}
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
	f.await(t, sending, "sender to reach the queued purge")

	removed := erasePurgeOwnerAndCommitDeparture(t, f, before)
	resumeSend()
	f.await(t, purgeDone, "purge response")
	assertForbiddenPurgePreservesRemoval(t, f, purged, removed, leaveCalls.Load())
}

func TestQueuedPurgeExpiredByRateLimitRejectsErasedOwner(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		purgeReady, admitPurge, purgeQueued := make(chan struct{}), make(chan struct{}), make(chan struct{})
		workerStarted := make(chan struct{}, 2)
		release429, releaseWorker := make(chan struct{}), make(chan struct{})
		defer close(releaseWorker)
		var outbound chats.Sender
		var leaveCalls atomic.Int64
		purgeResult := make(chan sender.Result, 1)
		limitedResult := make(chan sender.Result, 1)
		f := newLivePatchFixture(t, persistedGeneralETag, nil, func(r *http.Request) (*http.Response, error) {
			switch method := path.Base(r.URL.Path); method {
			case "getChatMember":
				return confirmPublicOwner(r)
			case "getChat":
				workerStarted <- struct{}{}
				select {
				case <-release429:
					response := telegramTestResponse(`{"ok":false,"error_code":429,"description":"Too Many Requests","parameters":{"retry_after":15}}`)
					response.StatusCode = http.StatusTooManyRequests
					return response, nil
				case <-r.Context().Done():
					return nil, r.Context().Err()
				}
			case "leaveChat":
				leaveCalls.Add(1)
				return telegramTestResponse(`{"ok":true,"result":true}`), nil
			default:
				return nil, fmt.Errorf("unexpected Telegram method %q", method)
			}
		}, func(d *chats.Deps) {
			outbound = d.Sender
			d.Sender = enqueueFunc(func(request sender.Request) error {
				if request.Method != "leaveChat" {
					return outbound.Enqueue(request)
				}
				close(purgeReady)
				select {
				case <-admitPurge:
				case <-t.Context().Done():
					return t.Context().Err()
				}
				done := request.Done
				deadline := request.Deadline
				request.Done = func(result sender.Result) {
					if !time.Now().Before(deadline) {
						t.Error("purge result arrived after its deadline")
					}
					purgeResult <- result
					done(result)
				}
				if err := outbound.Enqueue(request); err != nil {
					return err
				}
				close(purgeQueued)
				return nil
			})
		})

		before, ok := f.chats.State(fixtureChatID)
		if !ok || before.State != chats.Active || before.OwnerID != ownerID {
			t.Fatalf("initial chat = %+v, present=%t", before, ok)
		}
		purged, purgeDone := f.startRequest(t, ownerID, http.MethodPost, detailPath+"/purge", `{"confirm":"Main room"}`, "")
		f.await(t, purgeReady, "purge to reach the sender")
		if err := outbound.Enqueue(sender.Request{
			Class: sender.Background, ChatID: fixtureChatID, Method: "getChat", NoRetry: true,
			Do: func(ctx context.Context, b *bot.Bot) error {
				_, err := b.GetChat(ctx, &bot.GetChatParams{ChatID: fixtureChatID})
				return err
			},
			Done: func(result sender.Result) { limitedResult <- result },
		}); err != nil {
			t.Fatalf("enqueue rate-limited request: %v", err)
		}
		// Occupy the other worker so the purge stays queued until the 429 is recorded.
		if err := outbound.Enqueue(sender.Request{
			Class: sender.Interactive, Method: "getMe", Deadline: time.Now().Add(livePatchWait), NoRetry: true,
			Do: func(ctx context.Context, _ *bot.Bot) error {
				workerStarted <- struct{}{}
				select {
				case <-releaseWorker:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			},
			Done: func(sender.Result) {},
		}); err != nil {
			t.Fatalf("enqueue worker blocker: %v", err)
		}
		for range 2 {
			f.await(t, workerStarted, "sender worker to start")
		}
		close(admitPurge)
		f.await(t, purgeQueued, "sender to enqueue purge")
		removed := erasePurgeOwnerAndCommitDeparture(t, f, before)
		close(release429)

		f.await(t, purgeDone, "purge response")
		select {
		case result := <-limitedResult:
			if result.Attempts != 1 || result.Outcome.RetryAfter != 15*time.Second {
				t.Errorf("rate-limited request result = %+v, want one attempt with a 15s retry-after", result)
			}
		case <-f.ctx.Done():
			t.Fatalf("waiting for rate-limited request: %v", f.ctx.Err())
		}
		select {
		case result := <-purgeResult:
			if result.Dropped != sender.Expired || result.Attempts != 0 {
				t.Errorf("purge sender result = %+v, want expired before the first attempt", result)
			}
		case <-f.ctx.Done():
			t.Fatalf("waiting for purge sender result: %v", f.ctx.Err())
		}
		assertForbiddenPurgePreservesRemoval(t, f, purged, removed, leaveCalls.Load())
	})
}

func erasePurgeOwnerAndCommitDeparture(t *testing.T, f *livePatchFixture, before chats.ChatSnapshot) chats.ChatSnapshot {
	t.Helper()
	deleted, deleteDone := f.startRequest(t, ownerID, http.MethodPost, deleteURL, `{"confirm":true}`, "")
	f.await(t, deleteDone, "user erasure response")
	assertResponse(t, deleted, http.StatusOK, `{"ok":true}`)
	erased, ok := f.chats.State(fixtureChatID)
	if !ok || erased.State != chats.Active || erased.OwnerID != 0 {
		t.Fatalf("chat after user erasure = %+v, present=%t, want active with no owner", erased, ok)
	}

	chat := models.Chat{ID: before.ChatID, Type: before.Type, Title: before.Title}
	commitPurgeBotMembershipUpdate(t, f, chat, models.ChatMember{Type: models.ChatMemberTypeLeft})
	removed, ok := f.chats.State(fixtureChatID)
	if !ok || removed.State != chats.Removed || removed.MemberEpoch != before.MemberEpoch {
		t.Fatalf("chat after bot departure = %+v, present=%t, want removed in epoch %d", removed, ok, before.MemberEpoch)
	}
	const retention = 30 * 24 * time.Hour
	wantPurgeAfter := time.Unix(removed.RemovedAt, 0).Add(retention).Unix()
	if removed.PurgeAfter != wantPurgeAfter {
		t.Fatalf("purge_after after bot departure = %d, want %d", removed.PurgeAfter, wantPurgeAfter)
	}
	return removed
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

func assertForbiddenPurgePreservesRemoval(t *testing.T, f *livePatchFixture, purged *httptest.ResponseRecorder, removed chats.ChatSnapshot, leaveCalls int64) {
	t.Helper()
	if leaveCalls != 0 {
		t.Errorf("leaveChat calls = %d, want 0", leaveCalls)
	}
	var purgeAfter int64
	err := f.db.Read().QueryRowContext(f.ctx, `SELECT purge_after FROM chats WHERE chat_id = ?`, fixtureChatID).Scan(&purgeAfter)
	if err != nil || purgeAfter != removed.PurgeAfter {
		t.Errorf("stored purge_after after purge = %d, err=%v, want %d", purgeAfter, err, removed.PurgeAfter)
	}
	if n, err := f.tasks["chats_purge"](f.ctx); err != nil || n != 0 {
		t.Errorf("purge sweep = (%d, %v), want (0, nil)", n, err)
	}
	assertResponse(t, purged, http.StatusForbidden, errorJSON("forbidden", "Access denied."))
	f.assertSettingsIdentityErased(t, persistedGeneralETag, "zh-Hans", 1)
}

func TestSecondPurgeConflictsAfterJanitorClearsChatDuringLiveAuthorization(t *testing.T) {
	leaving, leaveRelease := make(chan struct{}), make(chan struct{})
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
	})
	const url, body = detailPath + "/purge", `{"confirm":"Main room"}`
	first, firstDone := f.startRequest(t, ownerID, http.MethodPost, url, body, "")
	f.await(t, leaving, "first purge to call leaveChat")
	second, secondDone := f.startRequest(t, ownerID, http.MethodPost, url, body, "")
	f.await(t, checking, "second purge authorization to reach getChatMember")

	finishLeave()
	f.await(t, firstDone, "first purge response")
	assertResponse(t, first, http.StatusOK, `{"ok":true}`)
	if n, err := f.tasks["chats_purge"](f.ctx); err != nil || n != 1 {
		t.Fatalf("purge sweep = (%d, %v), want (1, nil)", n, err)
	}
	if _, exists := f.chats.State(fixtureChatID); exists {
		t.Fatal("chat still in snapshot after janitor cleared it")
	}
	f.assertChatRemoved(t)

	finishCheck()
	f.await(t, secondDone, "second purge response")
	assertResponse(t, second, http.StatusConflict, errorJSON("conflict", "The request conflicts with the current state."))
	if got := leaves.Load(); got != 1 {
		t.Errorf("leaveChat calls across both purges = %d, want 1 for the first purge", got)
	}
	f.assertChatRemoved(t)
}

func TestPurgeConflictsAfterBotRejoinsAndLeavesAgain(t *testing.T) {
	leaving, release := make(chan struct{}), make(chan struct{})
	finishLeave := sync.OnceFunc(func() { close(release) })
	defer finishLeave()
	var leaveCalls atomic.Int64
	now := time.Now()
	f := newLivePatchFixture(t, persistedGeneralETag, nil, func(r *http.Request) (*http.Response, error) {
		switch method := path.Base(r.URL.Path); method {
		case "getChatMember":
			return confirmPublicOwner(r)
		case "leaveChat":
			if leaveCalls.Add(1) != 1 {
				return nil, fmt.Errorf("unexpected extra leaveChat")
			}
			response, err := holdTelegramTestResponse(r.Context(), leaving, release, `{"ok":true,"result":true}`)
			if err != nil {
				t.Errorf("leaveChat response was not delivered: %v", err)
			}
			return response, err
		case "getChat":
			// Answer the rejoin probe only after the second departure is committed.
			select {
			case <-release:
				response := telegramTestResponse(`{"ok":false,"error_code":400,"description":"Bad Request: chat not found"}`)
				response.StatusCode = http.StatusBadRequest
				return response, nil
			case <-r.Context().Done():
				return nil, r.Context().Err()
			}
		default:
			return nil, fmt.Errorf("unexpected Telegram method %q", method)
		}
	}, func(d *chats.Deps) {
		d.Now = func() time.Time { return now }
	})
	before, ok := f.chats.State(fixtureChatID)
	if !ok || before.State != chats.Active || before.OwnerID != ownerID {
		t.Fatalf("initial chat = %+v, present=%t, want active with owner %d", before, ok, ownerID)
	}
	purged, purgeDone := f.startRequest(t, ownerID, http.MethodPost, detailPath+"/purge", `{"confirm":"Main room"}`, "")
	f.await(t, leaving, "purge to call leaveChat")

	chat := models.Chat{ID: before.ChatID, Title: before.Title, Type: before.Type}
	admin := models.ChatMember{Type: models.ChatMemberTypeAdministrator, Administrator: &models.ChatMemberAdministrator{CanInviteUsers: true}}
	left := models.ChatMember{Type: models.ChatMemberTypeLeft}
	current := before
	for i, step := range []struct {
		name     string
		from, to models.ChatMember
		state    chats.ChatState
		newEpoch bool
	}{
		{"first departure", admin, left, chats.Removed, false},
		{"rejoin", left, admin, chats.Active, true},
		{"second departure", admin, left, chats.Removed, false},
	} {
		update := &models.Update{ID: int64(i + 1), MyChatMember: &models.ChatMemberUpdated{
			Chat: chat, Date: int(now.Unix()), OldChatMember: step.from, NewChatMember: step.to,
		}}
		if err := f.router.Accept(update, now).Wait(livePatchWait); err != nil {
			t.Fatalf("commit %s: %v", step.name, err)
		}
		next, ok := f.chats.State(fixtureChatID)
		if !ok || next.State != step.state || (next.MemberEpoch != current.MemberEpoch) != step.newEpoch {
			t.Fatalf("after %s: state=%s, present=%t, epoch=%d (previous %d), want state=%s with epoch change=%t",
				step.name, next.State, ok, next.MemberEpoch, current.MemberEpoch, step.state, step.newEpoch)
		}
		current = next
	}
	const retention = 30 * 24 * time.Hour
	wantPurgeAfter := now.Add(retention).Unix()
	if current.RemovedAt != now.Unix() || current.PurgeAfter != wantPurgeAfter {
		t.Fatalf("second removal timestamps = (%d, %d), want (%d, %d)",
			current.RemovedAt, current.PurgeAfter, now.Unix(), wantPurgeAfter)
	}

	finishLeave()
	f.await(t, purgeDone, "purge response")
	if got := leaveCalls.Load(); got != 1 {
		t.Errorf("leaveChat calls = %d, want 1", got)
	}
	if after, ok := f.chats.State(fixtureChatID); !ok || after != current {
		t.Errorf("chat after stale leave response = %+v, present=%t, want %+v", after, ok, current)
	}
	var purgeAfter int64
	err := f.db.Read().QueryRowContext(f.ctx, `SELECT purge_after FROM chats WHERE chat_id = ?`, fixtureChatID).Scan(&purgeAfter)
	if err != nil || purgeAfter != wantPurgeAfter {
		t.Errorf("stored purge_after after stale leave response = %d, err=%v, want %d", purgeAfter, err, wantPurgeAfter)
	}
	if n, err := f.tasks["chats_purge"](f.ctx); err != nil || n != 0 {
		t.Errorf("purge sweep = (%d, %v), want (0, nil)", n, err)
	}
	assertResponse(t, purged, http.StatusConflict, errorJSON("conflict", "The request conflicts with the current state."))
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
}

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
			chat := models.Chat{ID: chatID, Title: title, Type: models.ChatTypeSupergroup}
			// Commit both membership updates before the leave response reaches the purge verdict.
			if err := applyConsoleBotRejoin(router, chat, title, now, wait); err != nil {
				return nil, err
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

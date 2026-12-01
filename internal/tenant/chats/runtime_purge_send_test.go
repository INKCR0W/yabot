package chats

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"

	"github.com/INKCR0W/yabot/internal/platform/dispatch"
	"github.com/INKCR0W/yabot/internal/platform/sender"
	"github.com/INKCR0W/yabot/internal/platform/telegram"
)

func TestRuntimePurgeCanceledInMailboxDoesNotEnqueueLeave(t *testing.T) {
	t.Parallel()
	const id = -100847
	entryRan := make(chan struct{}, 1)
	var watchEntry atomic.Bool
	h := newRuntimeHarness(t, runtimeOptions{
		beforeStart: func(h *runtimeHarness) { h.seedActive(id, 1) },
		configure: func(d *Deps) {
			actual := d.Dispatcher
			d.Dispatcher = maintenanceDispatcher{Dispatcher: actual, submit: func(k dispatch.Key, task dispatch.Task) error {
				if !watchEntry.Swap(false) {
					return actual.Submit(k, task)
				}
				return actual.Submit(k, func(ctx context.Context, sh *dispatch.Shard) {
					task(ctx, sh)
					entryRan <- struct{}{}
				})
			}}
		},
	})
	k := keyOf(id)
	if err := h.dispatcher.Submit(k, func(_ context.Context, sh *dispatch.Shard) { sh.Hold(k) }); err != nil {
		t.Fatal(err)
	}
	release := sync.OnceFunc(func() {
		if err := h.dispatcher.Submit(k, func(_ context.Context, sh *dispatch.Shard) { sh.Release(k) }); err != nil {
			t.Error(err)
		}
	})
	defer release()
	h.barrier(id)
	before := h.snapshot(id)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	result := make(chan error, 1)
	watchEntry.Store(true)
	go func() { result <- h.chats.Purge(ctx, id, before.OwnerID, before.MemberEpoch) }()
	runtimeReceive(t, entryRan)
	h.assertNoRequest()
	cancel()
	if err := runtimeReceive(t, result); !errors.Is(err, context.Canceled) {
		t.Fatalf("Purge returned %v, want context.Canceled", err)
	}
	release()
	h.settleEffects(id)
	h.assertNoRequest()
	h.assertProbeTicket(0)
	assertRuntimePurgeState(h, id, before, true)
}

func TestRuntimePurgeSkipsLeaveWhenRejoinedBeforeAdmission(t *testing.T) {
	t.Parallel()
	const id = -100845
	delayed := &runtimeDelayedStoreDone{callbacks: make(chan func(), 1)}
	entryRan := make(chan struct{}, 1)
	var watchEntry atomic.Bool
	h := newRuntimeHarness(t, runtimeOptions{
		beforeStart: func(h *runtimeHarness) {
			h.seedActive(id, 1)
			seedPurgeSettings(h, id)
		},
		configure: func(d *Deps) {
			delayed.Store = d.Store
			d.Store = delayed
			actual := d.Dispatcher
			d.Dispatcher = maintenanceDispatcher{Dispatcher: actual, submit: func(k dispatch.Key, task dispatch.Task) error {
				if !watchEntry.Swap(false) {
					return actual.Submit(k, task)
				}
				return actual.Submit(k, func(ctx context.Context, sh *dispatch.Shard) {
					task(ctx, sh)
					entryRan <- struct{}{}
				})
			}}
		},
	})
	defer delayed.resume(h)
	initial := h.snapshot(id)
	left := h.update(purgeMemberUpdate(h, id, 2, models.ChatMemberTypeAdministrator, models.ChatMemberTypeLeft, false))
	commitLeft := runtimeReceive(t, delayed.callbacks)
	defer commitLeft()
	rejoin := h.update(purgeMemberUpdate(h, id, 3, models.ChatMemberTypeLeft, models.ChatMemberTypeAdministrator, true))
	h.barrier(id)

	watchEntry.Store(true)
	result := make(chan error, 1)
	go func() { result <- h.chats.Purge(t.Context(), id, initial.OwnerID, initial.MemberEpoch) }()
	runtimeReceive(t, entryRan)
	if got := h.snapshot(id); got != initial || got.MemberEpoch != 1 {
		t.Fatalf("snapshot at Purge entry = %+v, want the original membership", got)
	}
	h.assertNoRequest()

	commitLeft()
	if err := left.Wait(runtimeWait); err != nil {
		t.Fatal(err)
	}
	commitRejoin := runtimeReceive(t, delayed.callbacks)
	defer commitRejoin()
	if got := h.snapshot(id); got.State != Removed || got.MemberEpoch != 1 {
		t.Fatalf("snapshot before rejoin publication = %+v, want removed with the original membership", got)
	}
	h.assertNoRequest()
	delayed.open.Store(true)
	commitRejoin()
	if err := rejoin.Wait(runtimeWait); err != nil {
		t.Fatal(err)
	}
	h.nextRequest("getChat").Done(purgeLeaveResult(telegram.Retry))
	leave := h.nextRequest("leaveChat")
	want, version := h.snapshot(id), h.chats.Version()
	if want.State != Active || want.MemberEpoch != 2 || want.Watermark.ID != 3 || want.PurgeAfter != 0 {
		t.Fatalf("snapshot after rejoin publication = %+v, want active with the new membership", want)
	}

	runPurgeLeaveRequest(t, leave, 0)
	if err := runtimeReceive(t, result); !errors.Is(err, ErrMembershipChanged) {
		t.Fatalf("Purge returned %v, want ErrMembershipChanged", err)
	}
	assertRuntimePurgeState(h, id, want, true)
	if got := h.chats.Version(); got != version {
		t.Fatalf("Purge changed view version from %d to %d", version, got)
	}
	assertPurgeSettings(h, id)
	h.assertProbeTicket(0)
	h.assertNoRequest()
}

func TestRuntimePurgeRejectsInvalidSnapshotBeforeEnqueue(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		onboarding bool
		stale      bool
		eraseOwner bool
		user       int64
		want       error
	}{
		{name: "old membership", stale: true, user: 81, want: ErrMembershipChanged},
		{name: "different owner", user: 82, want: ErrForbidden},
		{name: "old membership and different owner", stale: true, user: 82, want: ErrMembershipChanged},
		{name: "owner erased", eraseOwner: true, user: 81, want: ErrForbidden},
		{name: "onboarding with matching owner and membership", onboarding: true, user: 81, want: ErrForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			const id = -100848
			var enqueued, telegramCalls atomic.Int64
			upstream, err := bot.New("12345:test", bot.WithSkipGetMe(), bot.WithHTTPClient(0, &http.Client{
				Transport: runtimeTransport(func(r *http.Request) (*http.Response, error) {
					telegramCalls.Add(1)
					return nil, errors.Join(errors.New("unexpected Telegram request"), r.Body.Close())
				}),
			}))
			if err != nil {
				t.Fatal(err)
			}
			h := newRuntimeHarness(t, runtimeOptions{
				beforeStart: func(h *runtimeHarness) {
					h.seedActive(id, 1)
					if tc.onboarding {
						h.exec(`UPDATE chats SET state = ?, bot_rights = 0 WHERE chat_id = ?`, Onboarding, id)
					}
				},
				configure: func(d *Deps) {
					d.Sender = purgeSenderFunc(func(request sender.Request) error {
						enqueued.Add(1)
						err := request.Do(t.Context(), upstream)
						request.Done(sender.Result{Outcome: telegram.Classify(err), Err: err, Attempts: 1})
						return nil
					})
				},
			})
			want := h.snapshot(id)
			if tc.onboarding && (want.State != Onboarding || want.OwnerID != tc.user || want.MemberEpoch == 0) {
				t.Fatalf("expected an onboarding snapshot with matching owner and membership: %+v", want)
			}
			epoch := want.MemberEpoch
			if tc.stale {
				epoch--
			}
			ctx, cancel := context.WithTimeout(t.Context(), runtimeWait)
			defer cancel()
			if tc.eraseOwner {
				if err := h.eraseUser(ctx, want.OwnerID); err != nil {
					t.Fatal(err)
				}
				want.OwnerID = 0
			}
			if err := h.chats.Purge(ctx, id, tc.user, epoch); !errors.Is(err, tc.want) {
				t.Errorf("Purge returned %v, want %v", err, tc.want)
			}
			if got := enqueued.Load(); got != 0 {
				t.Errorf("enqueued %d Telegram requests, want 0", got)
			}
			if got := telegramCalls.Load(); got != 0 {
				t.Errorf("made %d Telegram calls, want 0", got)
			}
			assertRuntimePurgeState(h, id, want, true)
			if tc.eraseOwner {
				assertStoredOwner(t, h, id, 0)
			}
		})
	}
}

func TestRuntimePurgeRechecksSnapshotBeforeSenderCallsTelegram(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		change    string
		wantEpoch uint64
		wantErr   error
		wantCalls int
	}{
		{name: "rejoined while queued", change: "rejoin", wantEpoch: 2, wantErr: ErrMembershipChanged},
		{name: "owner changed while queued", change: "owner", wantEpoch: 1, wantErr: ErrForbidden},
		{name: "owner erased while queued", change: "erase", wantEpoch: 1, wantErr: ErrForbidden},
		{name: "permission changed while queued", change: "downgrade", wantEpoch: 1, wantCalls: 1},
		{name: "record disappeared while queued", change: "clear", wantErr: ErrMembershipChanged},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			const id = -100846
			h := newRuntimeHarness(t, runtimeOptions{beforeStart: func(h *runtimeHarness) {
				h.seedActive(id, 1)
				seedPurgeSettings(h, id)
			}})
			before := h.snapshot(id)
			leave, result := startRuntimePurge(h, t.Context(), id)
			if tc.change == "rejoin" || tc.change == "clear" {
				h.apply(purgeMemberUpdate(h, id, 2, models.ChatMemberTypeAdministrator, models.ChatMemberTypeLeft, false))
			}
			switch tc.change {
			case "rejoin":
				h.apply(purgeMemberUpdate(h, id, 3, models.ChatMemberTypeLeft, models.ChatMemberTypeAdministrator, true))
				h.nextRequest("getChat").Done(purgeLeaveResult(telegram.Retry))
			case "owner":
				if err := h.setOwner(t.Context(), id, 82); err != nil {
					t.Fatal(err)
				}
			case "erase":
				if err := h.eraseUser(t.Context(), before.OwnerID); err != nil {
					t.Fatal(err)
				}
				before.OwnerID = 0
				assertRuntimePurgeState(h, id, before, true)
			case "downgrade":
				h.apply(purgeMemberUpdate(h, id, 2, models.ChatMemberTypeAdministrator, models.ChatMemberTypeAdministrator, false))
				h.nextRequest("getChat").Done(purgeLeaveResult(telegram.Retry))
			case "clear":
				submitRuntimeClear(t, h, h.snapshot(id))
			}
			h.settleEffects(id)
			want, exists := h.chats.State(id)
			if want.MemberEpoch != tc.wantEpoch || exists != (tc.wantEpoch != 0) {
				t.Fatalf("membership before send = (%t, %d), want epoch %d", exists, want.MemberEpoch, tc.wantEpoch)
			}
			version := h.chats.Version()

			runPurgeLeaveRequest(t, leave, tc.wantCalls)
			if err := runtimeReceive(t, result); !errors.Is(err, tc.wantErr) {
				t.Fatalf("Purge returned %v, want %v", err, tc.wantErr)
			}
			if tc.wantCalls == 0 {
				h.assertCounter(`yabot_chats_effects_total{effect="leave_outcome",outcome="canceled"}`, 1)
				h.assertCounter(`yabot_chats_effects_total{effect="leave_outcome",outcome="unknown"}`, 0)
				h.assertLog(slog.LevelInfo, "chat purge leave canceled before execution", "chat_id", id)
			} else if exists {
				want.State, want.BotRights, want.RemovedReason = Removed, 0, RemovedByPurge
				want.RemovedAt, want.UpdatedAt, want.PurgeAfter = h.now().Unix(), h.now().Unix(), h.now().Unix()
				version++
			}
			assertRuntimePurgeState(h, id, want, exists)
			if tc.change == "erase" {
				assertStoredOwner(t, h, id, 0)
			}
			if got := h.chats.Version(); got != version {
				t.Fatalf("view version = %d, want %d", got, version)
			}
			assertPurgeSettings(h, id)
			h.assertProbeTicket(0)
			h.assertNoRequest()
		})
	}
}

func TestRuntimePurgeSettlesSuccessfulLeaveAfterOwnerChanges(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		owner int64
	}{
		{name: "ownership transferred", owner: 82},
		{name: "owner erased"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			const id = -100849
			h := newRuntimeHarness(t, runtimeOptions{beforeStart: func(h *runtimeHarness) { h.seedActive(id, 1) }})
			want := h.snapshot(id)
			leave, result := startRuntimePurge(h, t.Context(), id)
			outcome := executePurgeLeaveRequest(t, leave, 1)
			if outcome.Err != nil || outcome.Outcome.Class != telegram.OK {
				t.Fatalf("leaveChat result = %+v, want success", outcome)
			}

			if tc.owner == 0 {
				if err := h.eraseUser(t.Context(), want.OwnerID); err != nil {
					t.Fatal(err)
				}
			} else if err := h.setOwner(t.Context(), id, tc.owner); err != nil {
				t.Fatal(err)
			}
			want.OwnerID = tc.owner
			assertRuntimePurgeState(h, id, want, true)
			assertStoredOwner(t, h, id, tc.owner)

			h.advance(time.Minute)
			leave.Done(outcome)
			if err := runtimeReceive(t, result); err != nil {
				t.Fatalf("Purge returned %v, want success", err)
			}
			want.State, want.BotRights, want.RemovedReason = Removed, 0, RemovedByPurge
			want.RemovedAt, want.UpdatedAt, want.PurgeAfter = h.now().Unix(), h.now().Unix(), h.now().Unix()
			assertRuntimePurgeState(h, id, want, true)
			assertStoredOwner(t, h, id, tc.owner)
			h.assertNoRequest()
		})
	}
}

func TestRuntimePurgeSettlesAgainstOwnerOfRemovedChat(t *testing.T) {
	t.Parallel()
	const originalOwner, transferredOwner = 81, 82
	for _, tc := range []struct {
		name    string
		owner   int64
		left    bool
		sent    bool
		drop    sender.DropReason
		wantErr error
	}{
		{name: "expired after ownership transfer", owner: transferredOwner, left: true, drop: sender.Expired, wantErr: ErrForbidden},
		{name: "expired after owner erasure", left: true, drop: sender.Expired, wantErr: ErrForbidden},
		{name: "expired with the original owner", owner: originalOwner, left: true, drop: sender.Expired},
		{name: "expired while still active after transfer", owner: transferredOwner, drop: sender.Expired},
		{name: "sent before ownership transfer", owner: transferredOwner, left: true, sent: true},
		{name: "shutdown after sending and owner erasure", left: true, sent: true, drop: sender.Shutdown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			const id = -100850
			h := newRuntimeHarness(t, runtimeOptions{beforeStart: func(h *runtimeHarness) { h.seedActive(id, 1) }})
			before := h.snapshot(id)
			leave, result := startRuntimePurge(h, t.Context(), id)
			var outcome sender.Result
			if tc.sent {
				outcome = executePurgeLeaveRequest(t, leave, 1)
				if outcome.Err != nil || outcome.Outcome.Class != telegram.OK {
					t.Fatalf("leaveChat result = %+v, want success", outcome)
				}
			}
			if tc.drop != 0 {
				outcome.Dropped = tc.drop
				outcome.Outcome.Class = telegram.Retry
			}
			switch {
			case tc.owner == 0:
				if err := h.eraseUser(t.Context(), before.OwnerID); err != nil {
					t.Fatal(err)
				}
			case tc.owner != before.OwnerID:
				if err := h.setOwner(t.Context(), id, tc.owner); err != nil {
					t.Fatal(err)
				}
			}
			if tc.left {
				h.apply(purgeMemberUpdate(h, id, 2, models.ChatMemberTypeAdministrator, models.ChatMemberTypeLeft, false))
			}
			want := h.snapshot(id)
			if want.OwnerID != tc.owner || want.MemberEpoch != before.MemberEpoch {
				t.Fatalf("chat at settlement = %+v, want owner %d and epoch %d", want, tc.owner, before.MemberEpoch)
			}
			const retention = 30 * 24 * time.Hour
			if tc.left && (want.State != Removed || want.PurgeAfter != want.RemovedAt+int64(retention/time.Second)) {
				t.Fatalf("chat after bot departure = %+v, want removed with 30-day retention", want)
			}
			h.advance(time.Minute)
			leave.Done(outcome)
			err := runtimeReceive(t, result)
			if !tc.left {
				assertPurgeTelegramError(t, err, telegram.Outcome{Class: telegram.Retry})
			} else if !errors.Is(err, tc.wantErr) {
				t.Fatalf("Purge returned %v, want %v", err, tc.wantErr)
			} else if tc.wantErr == nil {
				want.PurgeAfter = h.now().Unix()
			}
			assertRuntimePurgeState(h, id, want, true)
			h.assertNoRequest()
		})
	}
}

func TestRuntimePurgePreservesSendRejectionAfterOwnerReclaims(t *testing.T) {
	t.Parallel()
	const id = -100851
	h := newRuntimeHarness(t, runtimeOptions{beforeStart: func(h *runtimeHarness) { h.seedActive(id, 1) }})
	owner := h.snapshot(id).OwnerID
	leave, result := startRuntimePurge(h, t.Context(), id)
	if err := h.setOwner(t.Context(), id, 82); err != nil {
		t.Fatal(err)
	}
	outcome := executePurgeLeaveRequest(t, leave, 0)
	if !errors.Is(outcome.Err, ErrForbidden) {
		t.Fatalf("preflight result = %+v, want ErrForbidden", outcome)
	}
	if err := h.setOwner(t.Context(), id, owner); err != nil {
		t.Fatal(err)
	}
	h.apply(purgeMemberUpdate(h, id, 2, models.ChatMemberTypeAdministrator, models.ChatMemberTypeLeft, false))
	want := h.snapshot(id)
	h.advance(time.Minute)
	leave.Done(outcome)
	if err := runtimeReceive(t, result); !errors.Is(err, ErrForbidden) {
		t.Fatalf("Purge returned %v after the original owner reclaimed the chat, want ErrForbidden", err)
	}
	assertRuntimePurgeState(h, id, want, true)
	h.assertNoRequest()
}

func runPurgeLeaveRequest(t *testing.T, request sender.Request, wantCalls int) {
	t.Helper()
	request.Done(executePurgeLeaveRequest(t, request, wantCalls))
}

func executePurgeLeaveRequest(t *testing.T, request sender.Request, wantCalls int) sender.Result {
	t.Helper()
	calls := 0
	upstream := successfulRuntimeLeaveBot(t, &calls)
	err := request.Do(t.Context(), upstream)
	if calls != wantCalls {
		t.Errorf("leaveChat made %d Telegram calls, want %d", calls, wantCalls)
	}
	return sender.Result{Outcome: telegram.Classify(err), Err: err, Attempts: 1}
}

const purgeSavedSettings = `{"language":"en"}`

func seedPurgeSettings(h *runtimeHarness, id int64) {
	h.t.Helper()
	h.exec(`INSERT INTO chat_settings (chat_id, feature, version, rev, data, etag, updated_at)
		VALUES (?, 'general', 1, 1, ?, 'saved', ?)`, id, purgeSavedSettings, h.now().Unix())
}

func assertPurgeSettings(h *runtimeHarness, id int64) {
	h.t.Helper()
	var data string
	if err := h.store.Read().QueryRowContext(h.t.Context(), `SELECT data FROM chat_settings WHERE chat_id=?`, id).Scan(&data); err != nil || data != purgeSavedSettings {
		h.t.Fatalf("saved setting = %q (%v), want %q", data, err, purgeSavedSettings)
	}
}

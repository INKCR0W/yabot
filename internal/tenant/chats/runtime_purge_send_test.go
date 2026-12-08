package chats

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-telegram/bot/models"

	"github.com/INKCR0W/yabot/internal/platform/dispatch"
	"github.com/INKCR0W/yabot/internal/platform/sender"
	"github.com/INKCR0W/yabot/internal/platform/telegram"
	"github.com/INKCR0W/yabot/internal/tenant/contract"
)

func TestRuntimePurgeCanceledInMailboxDoesNotEnqueueLeave(t *testing.T) {
	t.Parallel()
	const id = -100847
	entryRan := make(chan struct{}, 1)
	var watchEntry atomic.Bool
	h := newRuntimeHarness(t, runtimeOptions{
		beforeStart: func(h *runtimeHarness) { h.seedActive(id, 1) },
		configure: func(d *runtimeDeps) {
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

func TestRuntimePurgeInvalidatesQueuedLeave(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		change func(*runtimeHarness, int64)
		state  ChatState
		owner  int64
	}{
		{"probe changes owner", func(h *runtimeHarness, id int64) {
			finishPurgeProbe(h, h.startReportedProbe(id), runtimeProbeAdmin, runtimeProbeOwner)
		}, Active, 555},
		{"claim changes owner", func(h *runtimeHarness, id int64) {
			if err := h.setOwner(h.t.Context(), id, 82); err != nil {
				h.t.Fatal(err)
			}
		}, Active, 82},
		{"erasure clears owner", func(h *runtimeHarness, _ int64) {
			if err := h.eraseUser(h.t.Context(), 81); err != nil {
				h.t.Fatal(err)
			}
		}, Active, 0},
		{"membership epoch changes", func(h *runtimeHarness, id int64) {
			h.apply(purgeMemberUpdate(h, id, 2, models.ChatMemberTypeLeft, models.ChatMemberTypeAdministrator, true))
			finishPurgeProbe(h, h.nextRequest("getChat"), runtimeProbeAdmin, purgeOriginalOwner)
		}, Active, 81},
		{"membership demotes bot", func(h *runtimeHarness, id int64) {
			h.apply(purgeMemberUpdate(h, id, 2, models.ChatMemberTypeAdministrator, models.ChatMemberTypeMember, false))
			finishPurgeProbe(h, h.nextRequest("getChat"), runtimeProbeMember, purgeOriginalOwner)
		}, Onboarding, 81},
		{"probe demotes bot", func(h *runtimeHarness, id int64) {
			finishPurgeProbe(h, h.startReportedProbe(id), runtimeProbeMember, purgeOriginalOwner)
		}, Onboarding, 81},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			const id = -100846
			h := newRuntimeHarness(t, runtimeOptions{beforeStart: func(h *runtimeHarness) {
				h.seedActive(id, 1)
				h.exec(`UPDATE chats SET type = 'channel' WHERE chat_id = ?`, id)
			}})
			leave := acceptRuntimePurge(h, id)
			tc.change(h, id)
			if got := h.snapshot(id); got.State != tc.state || got.OwnerID != tc.owner {
				t.Fatalf("chat after invalidation = %+v, want %s with owner %d", got, tc.state, tc.owner)
			}
			assertStoredPurgeIntent(h, id, false)
			assertStoredOwner(t, h, id, tc.owner)
			if tc.state == Onboarding {
				h.apply(purgeMemberUpdate(h, id, 3, models.ChatMemberTypeMember, models.ChatMemberTypeAdministrator, true))
				finishPurgeProbe(h, h.nextRequest("getChat"), runtimeProbeAdmin, purgeOriginalOwner)
				h.settleEffects(id)
				assertStoredPurgeIntent(h, id, false)
			}

			runPurgeLeaveRequest(t, leave, 0)
			h.settleEffects(id)
			runPurgeRetry(h, id)
			h.assertNoRequest()
			h.apply(purgeMemberUpdate(h, id, 4, models.ChatMemberTypeAdministrator, models.ChatMemberTypeLeft, false))
			assertStoredPurgeRemoval(h, id, RemovedLeft, 30*24*time.Hour)
		})
	}
}

func TestRuntimePurgeProbeInvalidatesIntentWhenErasureBlocksOwnerWrite(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		stale     bool
		wantTitle string
	}{
		{"accepted Probe", false, "Initial title"},
		{"stale Probe", true, "Current title"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			const id = -100860
			h := newRuntimeHarness(t, runtimeOptions{beforeStart: func(h *runtimeHarness) { h.seedActive(id, 1) }})
			leave := acceptRuntimePurge(h, id)
			h.finishRequest(h.startReportedProbe(id), `{"type":"supergroup","title":"Initial title"}`)
			h.finishRequest(h.nextRequest("getChatMember"), runtimeProbeAdmin)
			admins := h.nextRequest("getChatAdministrators")
			if tc.stale {
				update := runtimeUpdate(id, 2, h.now().Unix(), models.ChatMemberTypeAdministrator, models.ChatMemberTypeAdministrator, true)
				update.MyChatMember.Chat.Title = "Current title"
				h.apply(update)
			}
			if err := h.eraseUser(t.Context(), 555); err != nil {
				t.Fatal(err)
			}
			assertStoredOwner(t, h, id, 81)
			assertStoredPurgeIntent(h, id, true)
			h.finishRequest(admins, runtimeProbeOwner)
			h.settleEffects(id)
			if current := h.snapshot(id); current.OwnerID != 0 || current.State != Active || current.Title != tc.wantTitle {
				t.Fatalf("chat after Probe = %+v, want active without an owner and title %q", current, tc.wantTitle)
			}
			assertStoredOwner(t, h, id, 0)
			assertStoredPurgeIntent(h, id, false)
			runPurgeLeaveRequest(t, leave, 0)
			h.settleEffects(id)
			h.assertNoRequest()

			h.apply(purgeMemberUpdate(h, id, 3, models.ChatMemberTypeAdministrator, models.ChatMemberTypeBanned, false))
			assertStoredPurgeRemoval(h, id, RemovedKicked, 30*24*time.Hour)
			h.assertProbeTicket(0)
		})
	}
}

func TestRuntimePurgeIntentSurvivesPermissionChanges(t *testing.T) {
	t.Parallel()
	const id = -100847
	h := newRuntimeHarness(t, runtimeOptions{beforeStart: func(h *runtimeHarness) {
		h.seedActive(id, 1)
		h.exec(`UPDATE chats SET type = 'channel' WHERE chat_id = ?`, id)
	}})
	leave := acceptRuntimePurge(h, id)
	for i, tc := range []struct {
		state  ChatState
		invite bool
		member string
	}{
		{Degraded, false, `{"status":"administrator","user":{"id":44,"is_bot":true}}`},
		{Active, true, runtimeProbeAdmin},
	} {
		update := purgeMemberUpdate(h, id, int64(i)+2, models.ChatMemberTypeAdministrator, models.ChatMemberTypeAdministrator, tc.invite)
		update.MyChatMember.OldChatMember.Administrator.CanInviteUsers = !tc.invite
		h.apply(update)
		finishPurgeProbe(h, h.nextRequest("getChat"), tc.member, purgeOriginalOwner)
		if got := h.snapshot(id); got.State != tc.state {
			t.Fatalf("chat state = %s, want %s", got.State, tc.state)
		}
		assertStoredPurgeIntent(h, id, true)
		h.assertNoRequest()
	}

	leave.Done(sender.DroppedResult(sender.Busy, sender.ErrBusy))
	h.settleEffects(id)
	h.apply(purgeMemberUpdate(h, id, 4, models.ChatMemberTypeAdministrator, models.ChatMemberTypeLeft, false))
	assertStoredPurgeRemoval(h, id, RemovedLeft, 0)
}

func TestRuntimePurgeRenewedAfterDemotionAuthorizesQueuedLeave(t *testing.T) {
	t.Parallel()
	const id = -100853
	h := newRuntimeHarness(t, runtimeOptions{beforeStart: func(h *runtimeHarness) {
		h.seedActive(id, 1)
		h.exec(`UPDATE chats SET type = 'channel' WHERE chat_id = ?`, id)
	}})
	leave := acceptRuntimePurge(h, id)
	h.apply(purgeMemberUpdate(h, id, 2, models.ChatMemberTypeAdministrator, models.ChatMemberTypeMember, false))
	finishPurgeProbe(h, h.nextRequest("getChat"), runtimeProbeMember, purgeOriginalOwner)
	assertStoredPurgeIntent(h, id, false)
	h.apply(purgeMemberUpdate(h, id, 3, models.ChatMemberTypeMember, models.ChatMemberTypeAdministrator, true))
	finishPurgeProbe(h, h.nextRequest("getChat"), runtimeProbeAdmin, purgeOriginalOwner)
	assertStoredPurgeIntent(h, id, false)
	h.assertNoRequest()

	renewed := acceptRuntimePurge(h, id)
	runPurgeLeaveRequest(t, leave, 1)
	h.settleEffects(id)
	assertStoredPurgeRemoval(h, id, RemovedByPurge, 0)
	runPurgeLeaveRequest(t, renewed, 0)
	h.settleEffects(id)
	h.assertProbeTicket(0)
}

func TestRuntimePurgeStartsNewOwnerLeaveWhileCanceledReceiptIsPending(t *testing.T) {
	t.Parallel()
	const id = -100861
	h := newRuntimeHarness(t, runtimeOptions{beforeStart: func(h *runtimeHarness) { h.seedActive(id, 1) }})
	oldLeave := acceptRuntimePurge(h, id)
	before := h.snapshot(id)
	if err := h.setOwner(t.Context(), id, 82); err != nil {
		t.Fatal(err)
	}
	if current := h.snapshot(id); current.MemberEpoch != before.MemberEpoch || current.OwnerID != 82 {
		t.Fatalf("chat after claim = %+v, want owner 82 in epoch %d", current, before.MemberEpoch)
	}
	assertStoredPurgeIntent(h, id, false)
	canceled := executePurgeLeaveRequest(t, oldLeave, 0)
	newLeave := acceptRuntimePurge(h, id)
	oldLeave.Done(canceled)
	h.settleEffects(id)
	assertStoredPurgeIntent(h, id, true)
	runPurgeRetry(h, id)
	h.assertNoRequest()

	runPurgeLeaveRequest(t, newLeave, 1)
	h.settleEffects(id)
	assertStoredPurgeRemoval(h, id, RemovedByPurge, 0)
	h.assertNoRequest()
	h.assertProbeTicket(0)
}

func TestRuntimePurgeRecoversFromSynchronousLeaveRejection(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		err  error
		drop sender.DropReason
	}{
		{"busy", sender.ErrBusy, sender.Busy},
		{"closed", sender.ErrClosed, sender.Shutdown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			const id = -100867
			h := newRuntimeHarness(t, runtimeOptions{
				tickets:     1,
				beforeStart: func(h *runtimeHarness) { h.seedActive(id, 1) },
				configure: func(d *runtimeDeps) {
					outbound := d.Sender
					firstLeave := true
					d.Sender = purgeSenderFunc(func(req sender.Request) error {
						if req.Method == "leaveChat" && firstLeave {
							firstLeave = false
							return tc.err
						}
						return outbound.Enqueue(req)
					})
				},
			})
			before := h.snapshot(id)
			if err := runtimeReceive(t, requestRuntimePurge(h, t.Context(), before)); err != nil {
				t.Fatalf("accept purge: %v", err)
			}
			h.settleEffects(id)
			before.PurgeRequested = true
			assertRuntimePurgeState(h, id, before, true)
			h.assertNoRequest()
			h.assertProbeTicket(0)
			h.assertCounter(`yabot_chats_effects_total{effect="leave_outcome",outcome="`+tc.drop.String()+`"}`, 1)

			h.advance(5 * time.Minute)
			runPurgeRetry(h, id)
			finishPurgeProbe(h, h.nextRequest("getChat"), runtimeProbeAdmin, purgeOriginalOwner)
			h.assertCounter(`yabot_chats_probe_total{trigger="purge",outcome="ok"}`, 1)
			leave := h.nextRequest("leaveChat")
			assertPurgeLeaveRequest(t, id, leave)
			runPurgeLeaveRequest(t, leave, 1)
			h.settleEffects(id)
			assertStoredPurgeRemoval(h, id, RemovedByPurge, 0)
			h.assertProbeTicket(0)
			h.assertNoRequest()
		})
	}
}

func TestRuntimePurgeRetryPreservesIntent(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		retry bool
	}{
		{"purge sweep retries leave", true},
		{"membership left arrives", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			const id = -100849
			h := newRuntimeHarness(t, runtimeOptions{beforeStart: func(h *runtimeHarness) {
				h.seedActive(id, 1)
			}})
			leave := acceptRuntimePurge(h, id)
			before := h.snapshot(id)
			runPurgeRetry(h, id)
			h.assertNoRequest()

			failPurgeRequest(h, leave)
			h.settleEffects(id)
			assertStoredPurgeIntent(h, id, true)
			assertRuntimePurgeState(h, id, before, true)
			h.assertNoRequest()

			h.advance(time.Minute)
			if tc.retry {
				runPurgeRetry(h, id)
				finishPurgeProbe(h, h.nextRequest("getChat"), runtimeProbeAdmin, purgeOriginalOwner)
				runPurgeLeaveRequest(t, h.nextRequest("leaveChat"), 1)
				h.settleEffects(id)
				assertStoredPurgeRemoval(h, id, RemovedByPurge, 0)
			} else {
				h.apply(purgeMemberUpdate(h, id, 2, models.ChatMemberTypeAdministrator, models.ChatMemberTypeLeft, false))
				assertStoredPurgeRemoval(h, id, RemovedLeft, 0)
			}
			h.assertNoRequest()
		})
	}
}

func TestRuntimePurgePermissionProbeStartsLeaveAfterRetry(t *testing.T) {
	t.Parallel()
	const id = -100862
	h := newRuntimeHarness(t, runtimeOptions{beforeStart: func(h *runtimeHarness) { h.seedActive(id, 1) }})
	failPurgeRequest(h, acceptRuntimePurge(h, id))
	h.settleEffects(id)
	assertStoredPurgeIntent(h, id, true)

	h.chats.ReportPermissionLost(id)
	h.tick()
	probe := h.nextRequest("getChat")
	h.advance(5 * time.Minute)
	runPurgeRetry(h, id)
	h.assertNoRequest()
	h.assertCounter(`yabot_chats_probe_total{trigger="purge",outcome="in_flight"}`, 1)
	finishPurgeProbe(h, probe, runtimeProbeAdmin, purgeOriginalOwner)
	leave := h.nextRequest("leaveChat")
	assertPurgeLeaveRequest(t, id, leave)
	failPurgeRequest(h, leave)
	h.settleEffects(id)
	assertStoredPurgeIntent(h, id, true)

	runPurgeRetry(h, id)
	h.assertNoRequest()
	h.assertCounter(`yabot_chats_probe_total{trigger="purge",outcome="rate_limited"}`, 1)
	h.assertProbeTicket(0)
}

func TestRuntimePurgeRetriesOnlyAfterAcceptedProbe(t *testing.T) {
	t.Parallel()
	const id = -100864
	h := newRuntimeHarness(t, runtimeOptions{beforeStart: func(h *runtimeHarness) {
		h.seedActive(id, 1)
		h.exec(`UPDATE chats SET type='channel' WHERE chat_id=?`, id)
	}})
	failPurgeRequest(h, acceptRuntimePurge(h, id))
	h.settleEffects(id)
	want := h.snapshot(id)
	assertStoredPurgeIntent(h, id, true)

	h.advance(5 * time.Minute)
	probeStartedAt := h.now()
	runPurgeRetry(h, id)
	h.finishRequest(h.nextRequest("getChat"), deliveryProbeChat(id, models.ChatTypeChannel))
	h.finishRequest(h.nextRequest("getChatMember"), runtimeProbeAdmin)
	admins := h.nextRequest("getChatAdministrators")

	h.advance(time.Second)
	h.apply(purgeMemberUpdate(h, id, 2, models.ChatMemberTypeAdministrator, models.ChatMemberTypeAdministrator, true))
	want.Watermark = dispatch.Order{Date: h.now().Unix(), ID: 2}
	assertRuntimePurgeState(h, id, want, true)
	h.finishRequest(admins, purgeOriginalOwner)
	h.settleEffects(id)
	h.assertNoRequest()
	assertRuntimePurgeState(h, id, want, true)
	var purgeAfterUnset bool
	err := h.store.Read().QueryRowContext(t.Context(), `SELECT purge_after IS NULL FROM chats WHERE chat_id=?`, id).Scan(&purgeAfterUnset)
	if err != nil || !purgeAfterUnset {
		t.Fatalf("purge_after after stale Probe is NULL = %t (%v), want true", purgeAfterUnset, err)
	}
	h.assertCounter(`yabot_chats_probe_total{trigger="purge",outcome="stale"}`, 1)

	h.advance(probeStartedAt.Add(ProbeInterval).Sub(h.now()) - time.Nanosecond)
	runPurgeRetry(h, id)
	h.assertNoRequest()
	h.assertCounter(`yabot_chats_probe_total{trigger="purge",outcome="rate_limited"}`, 1)

	h.advance(time.Nanosecond)
	runPurgeRetry(h, id)
	finishPurgeProbe(h, h.nextRequest("getChat"), runtimeProbeAdmin, purgeOriginalOwner)
	leave := h.nextRequest("leaveChat")
	assertPurgeLeaveRequest(t, id, leave)
	runPurgeLeaveRequest(t, leave, 1)
	h.settleEffects(id)
	assertStoredPurgeRemoval(h, id, RemovedByPurge, 0)
	h.assertNoRequest()
	h.assertProbeTicket(0)
}

func TestRuntimePurgeWaitsForOwnerAfterAdministratorsFailure(t *testing.T) {
	t.Parallel()
	const id = -100863
	h := newRuntimeHarness(t, runtimeOptions{beforeStart: func(h *runtimeHarness) { h.seedActive(id, 1) }})
	failPurgeRequest(h, acceptRuntimePurge(h, id))
	h.settleEffects(id)
	owner := h.snapshot(id).OwnerID
	h.advance(5 * time.Minute)
	runPurgeRetry(h, id)
	h.finishRequest(h.nextRequest("getChat"), deliveryProbeChat(id, models.ChatTypeChannel))
	h.finishRequest(h.nextRequest("getChatMember"), runtimeProbeAdmin)
	failPurgeRequest(h, h.nextRequest("getChatAdministrators"))
	h.settleEffects(id)
	h.assertNoRequest()
	assertStoredPurgeIntent(h, id, true)
	assertStoredOwner(t, h, id, owner)

	h.advance(ProbeInterval)
	runPurgeRetry(h, id)
	finishPurgeProbe(h, h.nextRequest("getChat"), runtimeProbeAdmin, runtimeProbeOwner)
	h.assertNoRequest()
	assertStoredPurgeIntent(h, id, false)
	assertStoredOwner(t, h, id, 555)
	h.assertProbeTicket(0)
}

func TestRuntimeProbeWithoutCreatorClearsPurgeIntentAfterSameOwnerClaim(t *testing.T) {
	t.Parallel()
	const id = -100869
	h := newRuntimeHarness(t, runtimeOptions{beforeStart: func(h *runtimeHarness) { h.seedActive(id, 1) }})
	failPurgeRequest(h, acceptRuntimePurge(h, id))
	h.settleEffects(id)

	owner := h.snapshot(id).OwnerID
	h.advance(5 * time.Minute)
	runPurgeRetry(h, id)
	h.finishRequest(h.nextRequest("getChat"), deliveryProbeChat(id, models.ChatTypeChannel))
	h.finishRequest(h.nextRequest("getChatMember"), runtimeProbeAdmin)
	admins := h.nextRequest("getChatAdministrators")
	if err := h.setOwner(t.Context(), id, owner); err != nil {
		t.Fatal(err)
	}
	h.finishRequest(admins, `[{"status":"administrator","user":{"id":555}}]`)
	h.settleEffects(id)
	h.assertNoRequest()
	h.assertCounter(`yabot_chats_probe_total{trigger="purge",outcome="ok"}`, 1)
	assertStoredOwner(t, h, id, owner)
	assertStoredPurgeIntent(h, id, false)

	h.advance(ProbeInterval)
	runPurgeRetry(h, id)
	h.assertNoRequest()
	h.assertProbeTicket(0)
}

func TestRuntimePurgeObservesLeaveAfterOwnershipChanges(t *testing.T) {
	t.Parallel()
	const id = -100850
	h := newRuntimeHarness(t, runtimeOptions{beforeStart: func(h *runtimeHarness) { h.seedActive(id, 1) }})
	leave := acceptRuntimePurge(h, id)
	outcome := executePurgeLeaveRequest(t, leave, 1)
	if err := h.setOwner(t.Context(), id, 82); err != nil {
		t.Fatal(err)
	}
	assertStoredPurgeIntent(h, id, false)
	leave.Done(outcome)
	h.settleEffects(id)
	assertStoredPurgeRemoval(h, id, RemovedLeft, 30*24*time.Hour)
	assertStoredOwner(t, h, id, 82)
}

func TestRuntimePurgeErasureClearsIntentBeforePublication(t *testing.T) {
	t.Parallel()
	const id = -100852
	delayed := &runtimeDelayedStoreDone{callbacks: make(chan func(), 1)}
	h := newRuntimeHarness(t, runtimeOptions{
		beforeStart: func(h *runtimeHarness) { h.seedActive(id, 1) },
		configure: func(d *runtimeDeps) {
			delayed.Store, d.Store = d.Store, delayed
		},
	})
	defer delayed.resume(h)
	before := h.snapshot(id)
	result := requestRuntimePurge(h, t.Context(), before)
	publish := runtimeReceive(t, delayed.callbacks)
	defer publish()
	delayed.open.Store(true)

	if err := h.eraseUser(t.Context(), before.OwnerID); err != nil {
		t.Fatal(err)
	}
	want := before
	want.OwnerID = 0
	assertStoredPurgeIntent(h, id, false)
	assertRuntimePurgeState(h, id, want, true)
	publish()
	if err := runtimeReceive(t, result); err != nil {
		t.Fatalf("Purge returned %v after its commit", err)
	}
	h.settleEffects(id)
	assertRuntimePurgeState(h, id, want, true)
	h.assertNoRequest()
}

func TestRuntimePurgeStartsNewMembershipLeaveWhileOldReceiptIsPending(t *testing.T) {
	t.Parallel()
	const id = -100851
	h := newRuntimeHarness(t, runtimeOptions{beforeStart: func(h *runtimeHarness) { h.seedActive(id, 1) }})
	oldEpoch := h.snapshot(id).MemberEpoch
	leave := acceptRuntimePurge(h, id)
	outcome := executePurgeLeaveRequest(t, leave, 1)
	h.apply(purgeMemberUpdate(h, id, 2, models.ChatMemberTypeAdministrator, models.ChatMemberTypeLeft, false))
	assertStoredPurgeRemoval(h, id, RemovedLeft, 0)
	if n, err := h.janitor["chats_purge"].run(t.Context()); n != 1 || err != nil {
		t.Fatalf("purge sweep = (%d, %v), want (1, nil)", n, err)
	}
	assertRuntimePurgeState(h, id, ChatSnapshot{}, false)

	h.apply(purgeMemberUpdate(h, id, 3, models.ChatMemberTypeLeft, models.ChatMemberTypeAdministrator, true))
	finishPurgeProbe(h, h.nextRequest("getChat"), runtimeProbeAdmin, purgeOriginalOwner)
	rebuilt := h.snapshot(id)
	if rebuilt.MemberEpoch <= oldEpoch || rebuilt.State != Active {
		t.Fatalf("rebuilt chat = %+v, want active in a new membership after %d", rebuilt, oldEpoch)
	}
	if err := h.setOwner(t.Context(), id, 82); err != nil {
		t.Fatal(err)
	}
	newLeave := acceptRuntimePurge(h, id)
	newOutcome := executePurgeLeaveRequest(t, newLeave, 1)
	current := h.snapshot(id)
	leave.Done(outcome)
	h.settleEffects(id)
	assertRuntimePurgeState(h, id, current, true)
	newLeave.Done(newOutcome)
	h.settleEffects(id)
	assertStoredPurgeRemoval(h, id, RemovedByPurge, 0)
	h.assertNoRequest()
	h.assertProbeTicket(0)
}

func TestRuntimePurgeProbeRetriesNewMembershipWhileOldReceiptIsPending(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		transition bool
	}{
		{name: "permission transition", transition: true},
		{name: "purge sweep"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			const id = -100865
			h := newRuntimeHarness(t, runtimeOptions{
				beforeStart: func(h *runtimeHarness) { h.seedActive(id, 1) },
				configure:   func(d *runtimeDeps) { d.Purgers = []contract.ChatPurger{d.Settings} },
			})
			oldEpoch := h.snapshot(id).MemberEpoch
			oldLeave := acceptRuntimePurge(h, id)
			oldOutcome := executePurgeLeaveRequest(t, oldLeave, 1)
			if oldOutcome.Outcome.Class != telegram.OK {
				t.Fatalf("old leave result = %+v, want OK", oldOutcome)
			}

			h.advance(time.Second)
			h.apply(purgeMemberUpdate(h, id, 2, models.ChatMemberTypeAdministrator, models.ChatMemberTypeLeft, false))
			assertStoredPurgeRemoval(h, id, RemovedLeft, 0)
			h.advance(time.Second)
			h.apply(purgeMemberUpdate(h, id, 3, models.ChatMemberTypeLeft, models.ChatMemberTypeAdministrator, true))
			finishPurgeProbe(h, h.nextRequest("getChat"), runtimeProbeAdmin, purgeOriginalOwner)
			rejoined := h.snapshot(id)
			if rejoined.State != Active || rejoined.MemberEpoch == oldEpoch || rejoined.OwnerID == 0 {
				t.Fatalf("rejoined chat = %+v, want active with an owner and a new epoch after %d", rejoined, oldEpoch)
			}
			assertStoredPurgeIntent(h, id, false)
			seedPurgeSettings(h, id)
			failPurgeRequest(h, acceptRuntimePurge(h, id))
			h.settleEffects(id)
			assertStoredPurgeIntent(h, id, true)
			h.assertNoRequest()

			member := runtimeProbeAdmin
			wantState := Active
			if tc.transition {
				h.apply(purgeMemberUpdate(h, id, 4, models.ChatMemberTypeAdministrator, models.ChatMemberTypeAdministrator, false))
				member = `{"status":"administrator","user":{"id":44,"is_bot":true},"can_invite_users":false}`
				wantState = Degraded
			} else {
				h.advance(ProbeInterval)
				runPurgeRetry(h, id)
			}
			finishPurgeProbe(h, h.nextRequest("getChat"), member, purgeOriginalOwner)
			ready := h.snapshot(id)
			if ready.State != wantState || ready.MemberEpoch != rejoined.MemberEpoch || ready.OwnerID != rejoined.OwnerID {
				t.Fatalf("chat after confirming its owner = %+v, want %s with epoch %d and owner %d",
					ready, wantState, rejoined.MemberEpoch, rejoined.OwnerID)
			}
			assertStoredPurgeIntent(h, id, true)
			retry := h.nextRequest("leaveChat")
			assertPurgeLeaveRequest(t, id, retry)
			runPurgeLeaveRequest(t, retry, 1)
			h.settleEffects(id)
			assertStoredPurgeRemoval(h, id, RemovedByPurge, 0)

			if n, err := h.janitor["chats_purge"].run(t.Context()); n != 1 || err != nil {
				t.Fatalf("purge sweep = (%d, %v), want (1, nil)", n, err)
			}
			assertRuntimePurgeState(h, id, ChatSnapshot{}, false)
			var settingsRows int
			err := h.store.Read().QueryRowContext(t.Context(), `SELECT count(*) FROM chat_settings WHERE chat_id=?`, id).Scan(&settingsRows)
			if err != nil || settingsRows != 0 {
				t.Fatalf("settings after purge = %d rows (%v), want 0", settingsRows, err)
			}
			oldLeave.Done(oldOutcome)
			h.settleEffects(id)
			assertRuntimePurgeState(h, id, ChatSnapshot{}, false)
			h.assertNoRequest()
			h.assertProbeTicket(0)
		})
	}
}

func TestRuntimePurgeQueuedLeaveCannotUseNewMembershipIntent(t *testing.T) {
	t.Parallel()
	const id = -100854
	h := newRuntimeHarness(t, runtimeOptions{beforeStart: func(h *runtimeHarness) { h.seedActive(id, 1) }})
	oldLeave := acceptRuntimePurge(h, id)
	h.apply(purgeMemberUpdate(h, id, 2, models.ChatMemberTypeAdministrator, models.ChatMemberTypeLeft, false))
	h.apply(purgeMemberUpdate(h, id, 3, models.ChatMemberTypeLeft, models.ChatMemberTypeAdministrator, true))
	finishPurgeProbe(h, h.nextRequest("getChat"), runtimeProbeAdmin, purgeOriginalOwner)
	newLeave := acceptRuntimePurge(h, id)
	current := h.snapshot(id)
	runPurgeLeaveRequest(t, oldLeave, 0)
	h.settleEffects(id)
	assertRuntimePurgeState(h, id, current, true)
	runPurgeLeaveRequest(t, newLeave, 1)
	h.settleEffects(id)
	assertStoredPurgeRemoval(h, id, RemovedByPurge, 0)
	h.assertNoRequest()
}

func TestRuntimePurgePendingReceiptBlocksSweepProbe(t *testing.T) {
	t.Parallel()
	const id = -100855
	writes := &runtimeDelayedStoreDone{callbacks: make(chan func(), 8)}
	writes.open.Store(true)
	h := newRuntimeHarness(t, runtimeOptions{
		beforeStart: func(h *runtimeHarness) { h.seedActive(id, 1) },
		configure: func(d *runtimeDeps) {
			writes.Store, d.Store = d.Store, writes
		},
	})
	defer writes.resume(h)
	leave := acceptRuntimePurge(h, id)
	writes.open.Store(false)
	update := purgeMemberUpdate(h, id, 2, models.ChatMemberTypeAdministrator, models.ChatMemberTypeAdministrator, true)
	ack := submitRuntimeMemberWithAck(h, update)
	completeMember := runtimeReceive(t, writes.callbacks)
	defer completeMember()

	runPurgeRetry(h, id)
	runPurgeLeaveRequest(t, leave, 1)
	h.barrier(id)
	assertRuntimeAckPending(t, ack)
	if got := h.snapshot(id); got.State != Active || !got.PurgeRequested {
		t.Fatalf("chat with a pending leave receipt = %+v, want active with purge intent", got)
	}
	writes.open.Store(true)
	completeMember()
	if err := runtimeReceive(t, ack); err != nil {
		t.Fatal(err)
	}
	h.settleEffects(id)
	assertStoredPurgeRemoval(h, id, RemovedByPurge, 0)
	h.assertNoRequest()
	h.assertProbeTicket(0)
}

func TestRuntimePurgeSweepDeduplicatesWhileMembershipWriteIsHeld(t *testing.T) {
	t.Parallel()
	const id = -100868
	h := newRuntimeHarness(t, runtimeOptions{
		beforeStart: func(h *runtimeHarness) {
			h.seedActive(id, 1)
			h.exec(`UPDATE chats SET purge_requested=1 WHERE chat_id=?`, id)
			seedPurgeSettings(h, id)
		},
		configure: func(d *runtimeDeps) { d.Purgers = []contract.ChatPurger{d.Settings} },
	})
	release := blockMaintenanceWriter(t, h)
	update := purgeMemberUpdate(h, id, 2, models.ChatMemberTypeAdministrator, models.ChatMemberTypeAdministrator, true)
	ack := submitRuntimeMemberWithAck(h, update)
	h.barrier(id)
	task, ok := h.janitor["chats_purge_leave"]
	if !ok {
		t.Fatal("purge leave task was not registered")
	}
	for i, want := range []int{1, 0, 0} {
		if n, err := task.run(t.Context()); n != want || err != nil {
			t.Fatalf("purge leave scan %d accepted %d (%v), want %d", i+1, n, err, want)
		}
		h.barrier(id)
		assertRuntimeAckPending(t, ack)
		h.assertNoRequest()
	}

	release()
	if err := runtimeReceive(t, ack); err != nil {
		t.Fatal(err)
	}
	finishPurgeProbe(h, h.nextRequest("getChat"), runtimeProbeAdmin, purgeOriginalOwner)
	runPurgeLeaveRequest(t, h.nextRequest("leaveChat"), 1)
	h.settleEffects(id)
	assertStoredPurgeRemoval(h, id, RemovedByPurge, 0)

	ctx, cancel := context.WithTimeout(t.Context(), runtimeWait)
	defer cancel()
	if n, err := h.janitor["chats_purge"].run(ctx); n != 1 || err != nil {
		t.Fatalf("purge sweep = (%d, %v), want (1, nil)", n, err)
	}
	assertRuntimePurgeState(h, id, ChatSnapshot{}, false)
	var rows int
	err := h.store.Read().QueryRowContext(ctx, `SELECT count(*) FROM chat_settings WHERE chat_id=?`, id).Scan(&rows)
	if err != nil || rows != 0 {
		t.Fatalf("settings after purge = %d rows (%v), want 0", rows, err)
	}
	h.assertNoRequest()
}

func TestRuntimePurgeSweepProbeReplaysWhenAdmissionReturns(t *testing.T) {
	t.Parallel()
	const id = -100856
	h := newRuntimeHarness(t, runtimeOptions{tickets: 1, beforeStart: func(h *runtimeHarness) {
		h.seedActive(id, 1)
		h.exec(`UPDATE chats SET purge_requested=1 WHERE chat_id=?`, id)
	}})
	release := holdOnlyRuntimeTicket(t, h, id)
	runPurgeRetry(h, id)
	h.assertNoRequest()
	release()
	h.advance(time.Second)
	h.tick()
	h.barrier(id)
	select {
	case probe := <-h.sender.requests:
		if probe.Method != "getChat" {
			t.Fatalf("purge retry started %q, want getChat", probe.Method)
		}
		finishPurgeProbe(h, probe, runtimeProbeAdmin, purgeOriginalOwner)
	default:
		t.Fatal("purge Probe was lost when admission was full")
	}
	h.assertCounter(`yabot_chats_probe_total{trigger="purge",outcome="ok"}`, 1)
	runPurgeLeaveRequest(t, h.nextRequest("leaveChat"), 1)
	h.settleEffects(id)
	assertStoredPurgeRemoval(h, id, RemovedByPurge, 0)
	h.assertNoRequest()
}

func TestRuntimePurgeSweepProbeSkipsReplayAfterErasure(t *testing.T) {
	t.Parallel()
	const id = -100857
	h := newRuntimeHarness(t, runtimeOptions{tickets: 1, beforeStart: func(h *runtimeHarness) {
		h.seedActive(id, 1)
		h.exec(`UPDATE chats SET purge_requested=1 WHERE chat_id=?`, id)
	}})
	owner := h.snapshot(id).OwnerID
	release := holdOnlyRuntimeTicket(t, h, id)
	runPurgeRetry(h, id)
	h.assertCounter(`yabot_chats_overload_total{source="sender_ticket"}`, 1)
	h.assertNoRequest()

	if err := h.eraseUser(t.Context(), owner); err != nil {
		t.Fatal(err)
	}
	assertStoredPurgeIntent(h, id, false)
	release()
	h.advance(time.Second)
	h.tick()
	h.settleEffects(id)
	h.assertNoRequest()
	h.assertProbeTicket(0)
}

func TestRuntimePurgeSweepProbeRejectsDifferentObservedOwner(t *testing.T) {
	t.Parallel()
	const id = -100858
	h := newRuntimeHarness(t, runtimeOptions{beforeStart: func(h *runtimeHarness) {
		h.seedActive(id, 1)
		h.exec(`UPDATE chats SET purge_requested=1 WHERE chat_id=?`, id)
	}})
	owner := h.snapshot(id).OwnerID
	runPurgeRetry(h, id)
	probe := h.nextRequest("getChat")
	if err := h.setOwner(t.Context(), id, owner); err != nil {
		t.Fatal(err)
	}
	finishPurgeProbe(h, probe, runtimeProbeAdmin, runtimeProbeOwner)
	assertStoredOwner(t, h, id, owner)
	assertStoredPurgeIntent(h, id, false)
	h.assertNoRequest()
	h.assertProbeTicket(0)
}

func acceptRuntimePurge(h *runtimeHarness, id int64) sender.Request {
	h.t.Helper()
	before := h.snapshot(id)
	ctx, cancel := context.WithTimeout(h.t.Context(), runtimeWait)
	defer cancel()
	if err := h.chats.Purge(ctx, id, before.OwnerID, before.MemberEpoch); err != nil {
		h.t.Fatalf("accept purge: %v", err)
	}
	assertStoredPurgeIntent(h, id, true)
	if state := h.snapshot(id).State; state != before.State {
		h.t.Fatalf("state after accepting purge = %s, want %s", state, before.State)
	}
	leave := h.nextRequest("leaveChat")
	if leave.ChatID != id || leave.Class != sender.Background || !leave.NoRetry || !leave.Deadline.IsZero() {
		h.t.Fatalf("unexpected purge leave request: chat_id=%d class=%v NoRetry=%t deadline=%v", leave.ChatID, leave.Class, leave.NoRetry, leave.Deadline)
	}
	h.assertNoRequest()
	return leave
}

func assertStoredPurgeIntent(h *runtimeHarness, id int64, want bool) {
	h.t.Helper()
	var got int
	err := h.store.Read().QueryRowContext(h.t.Context(), `SELECT purge_requested FROM chats WHERE chat_id = ?`, id).Scan(&got)
	if err != nil || got != 0 && got != 1 || (got == 1) != want || h.snapshot(id).PurgeRequested != want {
		h.t.Fatalf("stored purge intent = %d (%v), snapshot = %t, want %t", got, err, h.snapshot(id).PurgeRequested, want)
	}
}

func assertStoredPurgeRemoval(h *runtimeHarness, id int64, reason RemovedReason, retention time.Duration) {
	h.t.Helper()
	removed := h.snapshot(id)
	if removed.State != Removed || removed.RemovedReason != reason || removed.RemovedAt != h.now().Unix() ||
		removed.PurgeAfter != removed.RemovedAt+int64(retention/time.Second) {
		h.t.Fatalf("removed chat = %+v, want reason %s and retention %v", removed, reason, retention)
	}
	assertStoredPurgeIntent(h, id, false)
	assertRuntimePurgeState(h, id, removed, true)
}

func runPurgeRetry(h *runtimeHarness, id int64) {
	h.t.Helper()
	task, ok := h.janitor["chats_purge_leave"]
	if !ok || task.every != 5*time.Minute {
		h.t.Fatalf("purge leave task interval = %s, registered = %t, want 5m", task.every, ok)
	}
	if _, err := task.run(h.t.Context()); err != nil {
		h.t.Fatalf("run purge leave task: %v", err)
	}
	h.barrier(id)
}

const purgeOriginalOwner = `[{"status":"creator","user":{"id":81}}]`

func failPurgeRequest(h *runtimeHarness, request sender.Request) {
	h.t.Helper()
	h.finishRequestStatus(request, http.StatusInternalServerError, `{"ok":false,"error_code":500,"description":"upstream failure"}`)
}

func finishPurgeProbe(h *runtimeHarness, probe sender.Request, member, owners string) {
	h.t.Helper()
	h.finishRequest(probe, deliveryProbeChat(probe.ChatID, models.ChatTypeChannel))
	h.finishRequest(h.nextRequest("getChatMember"), member)
	h.finishRequest(h.nextRequest("getChatAdministrators"), owners)
	h.settleEffects(probe.ChatID)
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

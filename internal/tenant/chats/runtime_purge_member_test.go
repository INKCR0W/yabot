package chats

import (
	"testing"
	"time"

	"github.com/go-telegram/bot/models"
)

func TestRuntimePurgeIntentFollowsCommittedMemberState(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		status      models.ChatMemberType
		state       ChatState
		latestFirst bool
	}{
		{"promotion arrives first", models.ChatMemberTypeAdministrator, Active, true},
		{"promotion arrives in order", models.ChatMemberTypeAdministrator, Active, false},
		{"kick arrives first", models.ChatMemberTypeBanned, Removed, true},
		{"kick arrives in order", models.ChatMemberTypeBanned, Removed, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			const id = -100864
			h := newRuntimeHarness(t, runtimeOptions{beforeStart: func(h *runtimeHarness) {
				h.seedActive(id, 1)
				h.exec(`UPDATE chats SET type = 'channel' WHERE chat_id = ?`, id)
			}})
			epoch := h.snapshot(id).MemberEpoch
			leave := acceptRuntimePurge(h, id)
			demotion := purgeMemberUpdate(h, id, 2, models.ChatMemberTypeAdministrator, models.ChatMemberTypeMember, false)
			latest := purgeMemberUpdate(h, id, 3, models.ChatMemberTypeMember, tc.status, tc.state == Active)

			if !tc.latestFirst {
				h.apply(demotion)
				assertStoredPurgeIntent(h, id, false)
				finishPurgeProbe(h, h.nextRequest("getChat"), runtimeProbeMember, purgeOriginalOwner)
			}
			h.apply(latest)
			afterLatest := h.snapshot(id)
			if afterLatest.State != tc.state || afterLatest.MemberEpoch != epoch || afterLatest.Watermark.ID != latest.ID {
				t.Fatalf("chat after latest update = %+v, want state %s, epoch %d and watermark %d",
					afterLatest, tc.state, epoch, latest.ID)
			}
			wantIntent := tc.latestFirst && tc.state == Active
			assertStoredPurgeIntent(h, id, wantIntent)
			if tc.state == Removed {
				retention := 30 * 24 * time.Hour
				if tc.latestFirst {
					retention = 0
				}
				assertStoredPurgeRemoval(h, id, RemovedKicked, retention)
			}
			if tc.latestFirst {
				h.apply(demotion)
				assertRuntimePurgeState(h, id, afterLatest, true)
			}

			wantCalls, finalState := 0, tc.state
			if wantIntent {
				wantCalls, finalState = 1, Removed
			}
			runPurgeLeaveRequest(t, leave, wantCalls)
			if tc.state == Active && !tc.latestFirst {
				finishPurgeProbe(h, h.nextRequest("getChat"), runtimeProbeAdmin, purgeOriginalOwner)
			}
			h.settleEffects(id)
			h.assertNoRequest()
			if got := h.snapshot(id); got.State != finalState || got.PurgeRequested {
				t.Fatalf("chat after queued leave = %+v, want state %s without purge intent", got, finalState)
			}
			if wantIntent {
				assertStoredPurgeRemoval(h, id, RemovedByPurge, 0)
			}
		})
	}
}

func TestRuntimePromotionObservedByProbePreservesPurgeIntent(t *testing.T) {
	t.Parallel()
	const id = -100865
	h := newRuntimeHarness(t, runtimeOptions{beforeStart: func(h *runtimeHarness) {
		seedIdleChat(h, id, h.now().Unix(), false)
	}})
	date := h.now().Unix()
	promotion := runtimeUpdate(id, 1, date, models.ChatMemberTypeMember, models.ChatMemberTypeAdministrator, true)
	h.advance(time.Minute)
	h.inspectProbeRequest(h.startReportedProbe(id), id, deliveryProbeChat(id, models.ChatTypeSupergroup))
	h.inspectProbeRequest(h.nextRequest("getChatMember"), id, runtimeProbeAdmin)
	h.inspectProbeRequest(h.nextRequest("getChatAdministrators"), id, runtimeProbeOwner)
	h.settleEffects(id)
	if got := h.snapshot(id); got.State != Active || !got.EverActive || got.OwnerID != 555 {
		t.Fatalf("Probe did not activate the chat and record its owner: %+v", got)
	}
	leave := acceptRuntimePurge(h, id)
	want := h.snapshot(id)
	h.advance(time.Minute)
	h.apply(promotion)
	h.settleEffects(id)
	want.Watermark.Date, want.Watermark.ID = date, promotion.ID
	assertRuntimePurgeState(h, id, want, true)
	h.assertNoRequest()

	runPurgeLeaveRequest(t, leave, 1)
	h.settleEffects(id)
	assertStoredPurgeRemoval(h, id, RemovedByPurge, 0)
}

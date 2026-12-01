package chats

import (
	"testing"
	"time"

	"github.com/go-telegram/bot/models"
)

func TestRuntimePurgeIntentClearsAcrossMemberUpdateOrders(t *testing.T) {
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
			assertStoredPurgeIntent(h, id, false)
			if tc.state == Removed {
				assertStoredPurgeRemoval(h, id, RemovedKicked, 30*24*time.Hour)
			}
			if tc.latestFirst {
				h.apply(demotion)
				assertRuntimePurgeState(h, id, afterLatest, true)
			}

			runPurgeLeaveRequest(t, leave, 0)
			if !tc.latestFirst && tc.state == Active {
				finishPurgeProbe(h, h.nextRequest("getChat"), runtimeProbeAdmin, purgeOriginalOwner)
			}
			h.settleEffects(id)
			h.assertNoRequest()
			if got := h.snapshot(id); got.State != tc.state || got.PurgeRequested {
				t.Fatalf("chat after queued leave = %+v, want state %s without purge intent", got, tc.state)
			}
		})
	}
}

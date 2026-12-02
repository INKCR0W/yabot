package chats_test

import (
	"slices"
	"testing"
	"time"

	"github.com/go-telegram/bot/models"

	"github.com/INKCR0W/yabot/internal/tenant/chats"
	"github.com/INKCR0W/yabot/internal/tenant/erasure"
)

func TestStepBanPreservesMembershipTransitions(t *testing.T) {
	now, policy := lifecycleNow(), lifecyclePolicy()
	const admin, left, member = models.ChatMemberTypeAdministrator, models.ChatMemberTypeLeft, models.ChatMemberTypeMember
	for _, tc := range []struct {
		name     string
		before   chats.ChatState
		after    chats.ChatState
		old, new models.ChatMemberType
		rights   chats.BotRights
	}{
		{"new record", chats.NoRecord, chats.Active, left, admin, chats.InviteUsers},
		{"removed rejoins", chats.Removed, chats.Active, left, admin, chats.InviteUsers},
		{"stays active", chats.Active, chats.Active, admin, admin, chats.InviteUsers},
		{"loses invite rights", chats.Active, chats.Degraded, admin, admin, 0},
		{"loses administrator", chats.Active, chats.Onboarding, admin, member, 0},
		{"stays idle", chats.Degraded, chats.Degraded, admin, admin, 0},
		{"leaves", chats.Active, chats.Removed, admin, left, 0},
	} {
		for _, source := range []string{"member update", "probe"} {
			t.Run(tc.name+"/"+source, func(t *testing.T) {
				state := lifecycleState(tc.before)
				state.Record.PurgeRequested = tc.before == chats.Active
				var event chats.Event
				if source == "member update" {
					event = lifecycleUpdate(1, tc.old, tc.new, tc.rights)
				} else {
					intent := chats.StartProbe{Trigger: chats.ProbePeriodic}
					if tc.before == chats.Degraded {
						intent = chats.StartProbe{Trigger: chats.ProbeIdle, Actions: chats.FollowUp{Idle: true}}
					}
					var request chats.ProbeRequest
					state, request = chats.BeginProbe(state, intent, now, erasure.Mark{})
					probe := lifecycleProbe(request, tc.new, tc.rights)
					if state.Record.PurgeRequested {
						probe.Admins.CreatorID = state.Record.OwnerID
					}
					event = probe
				}

				usual := chats.Step(state, event, now, policy)
				if usual.Next.Record.State != tc.after {
					t.Fatalf("unbanned state = %s, want %s", usual.Next.Record.State, tc.after)
				}
				bannedPolicy := policy
				bannedPolicy.Banned = true
				banned := chats.Step(state, event, now, bannedPolicy)
				assertBanEffects(t, usual, banned, tc.after != chats.Removed)
			})
		}
	}
}

func TestStepBanSkipsIgnoredEventsAndRejectedChats(t *testing.T) {
	now, policy := lifecycleNow(), lifecyclePolicy()
	const admin, left = models.ChatMemberTypeAdministrator, models.ChatMemberTypeLeft
	join := lifecycleUpdate(40, left, admin, chats.InviteUsers)
	active := lifecycleState(chats.Active)
	active.Record.Watermark = join.Order
	inFlight, request := chats.BeginProbe(active, chats.StartProbe{
		Trigger: chats.ProbeTransition, Actions: chats.FollowUp{Onboarding: true},
	}, now, erasure.Mark{})
	staleFacts := inFlight
	staleFacts.Version++
	otherRequest := request
	otherRequest.StartedAt = request.StartedAt.Add(-time.Second)
	unknown, discovery := chats.BeginProbe(lifecycleState(chats.NoRecord), chats.StartProbe{Trigger: chats.ProbeUnknown}, now, erasure.Mark{})

	for _, tc := range []struct {
		name             string
		state            chats.State
		event            chats.Event
		acceptNewChats   bool
		wantRejectedChat bool
	}{
		{"member order already applied", active, join, true, false},
		{"member status unknown", active, lifecycleUpdate(41, admin, "future_status", 0), true, false},
		{"probe facts changed", staleFacts, lifecycleProbe(request, admin, chats.InviteUsers), true, false},
		{"different probe request", inFlight, lifecycleProbe(otherRequest, admin, chats.InviteUsers), true, false},
		{"new member rejected", lifecycleState(chats.NoRecord), join, false, true},
		{"probe discovery rejected", unknown, lifecycleProbe(discovery, admin, chats.InviteUsers), false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			policy := policy
			policy.AcceptNewChats = tc.acceptNewChats
			usual := chats.Step(tc.state, tc.event, now, policy)
			policy.Banned = true
			banned := chats.Step(tc.state, tc.event, now, policy)
			assertBanEffects(t, usual, banned, false)
			if tc.wantRejectedChat {
				leaves := matrixEffects[chats.LeaveChat](banned)
				if len(leaves) != 1 || leaves[0].Source != chats.LeaveRejected || banned.Next.Record.State != chats.NoRecord {
					t.Fatalf("rejected chat decision = %+v", banned)
				}
			}
		})
	}
}

func TestAbandonProbeSuppressesBannedChatGuidance(t *testing.T) {
	now, policy := lifecycleNow(), lifecyclePolicy()
	state, request := chats.BeginProbe(lifecycleState(chats.Active), chats.StartProbe{
		Trigger: chats.ProbeTransition, Actions: chats.FollowUp{Onboarding: true},
	}, now, erasure.Mark{})
	usual := chats.AbandonProbe(state, request, now, policy)
	lifecycleRequire[chats.OnboardingMessage](t, usual)
	policy.Banned = true
	assertBanEffects(t, usual, chats.AbandonProbe(state, request, now, policy), false)
}

func assertBanEffects(t *testing.T, usual, banned chats.Decision, wantLeave bool) {
	t.Helper()
	if banned.Next != usual.Next || banned.NewMemberEpoch != usual.NewMemberEpoch || banned.Stale != usual.Stale {
		t.Fatalf("ban changed membership: got %+v, want %+v", banned, usual)
	}
	var ordinary []chats.Effect
	for _, effect := range usual.Effects {
		switch effect.(type) {
		case chats.OnboardingMessage, chats.DowngradeMessage:
		default:
			ordinary = append(ordinary, effect)
		}
	}
	var preserved []chats.Effect
	var bannedLeaves []chats.LeaveChat
	for _, effect := range banned.Effects {
		if leave, ok := effect.(chats.LeaveChat); ok && leave.Source == chats.LeaveBanned {
			bannedLeaves = append(bannedLeaves, leave)
		} else {
			preserved = append(preserved, effect)
		}
	}
	if wantLeave && len(bannedLeaves) != 1 || !wantLeave && len(bannedLeaves) != 0 {
		t.Fatalf("banned leaves = %+v, want one = %t", bannedLeaves, wantLeave)
	}
	if !slices.Equal(preserved, ordinary) {
		t.Fatalf("other effects = %+v, want %+v", preserved, ordinary)
	}
	if len(ordinary) != 0 {
		if _, writes := ordinary[0].(chats.Persist); writes && banned.Effects[0] != ordinary[0] {
			t.Fatalf("effects must begin with persistence, got %+v", banned.Effects)
		}
	}
}

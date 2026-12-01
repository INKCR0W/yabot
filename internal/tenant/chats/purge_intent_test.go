package chats_test

import (
	"testing"
	"time"

	"github.com/go-telegram/bot/models"

	"github.com/INKCR0W/yabot/internal/platform/sender"
	"github.com/INKCR0W/yabot/internal/platform/telegram"
	"github.com/INKCR0W/yabot/internal/tenant/chats"
	"github.com/INKCR0W/yabot/internal/tenant/erasure"
)

func TestRemovalConsumesPurgeIntent(t *testing.T) {
	now, policy := lifecycleNow(), lifecyclePolicy()
	const migratedTo = -100456
	state := lifecycleState(chats.Degraded)
	state.Record.PurgeRequested = true
	probing, request := chats.BeginProbe(state, chats.StartProbe{Trigger: chats.ProbeUnknown}, now, erasure.Mark{})
	migrated := lifecycleResult(telegram.Migrated)
	migrated.Outcome.MigrateTo = migratedTo
	membership := state.MembershipSnapshot()
	admin, left, kicked := models.ChatMemberTypeAdministrator, models.ChatMemberTypeLeft, models.ChatMemberTypeBanned
	for _, tc := range []struct {
		name       string
		before     chats.State
		event      chats.Event
		reason     chats.RemovedReason
		migratedTo int64
	}{
		{"member left", state, lifecycleUpdate(1, admin, left, 0), chats.RemovedLeft, 0},
		{"member kicked", state, lifecycleUpdate(1, admin, kicked, 0), chats.RemovedKicked, 0},
		{"Probe saw departure", probing, lifecycleProbe(request, left, 0), chats.RemovedLeft, 0},
		{"Probe saw migration", probing, chats.ProbeFinished{Request: request, Chat: chats.ProbeChat{Result: migrated}}, chats.RemovedMigrated, migratedTo},
		{"reported migration", state, chats.MigrationReported{To: migratedTo}, chats.RemovedMigrated, migratedTo},
		{"leave succeeded", state, chats.LeaveFinished{Source: chats.LeavePurge, Membership: membership, Result: lifecycleResult(telegram.OK)}, chats.RemovedByPurge, 0},
		{"leave already done", state, chats.LeaveFinished{Source: chats.LeavePurge, Membership: membership, Result: lifecycleResult(telegram.Done)}, chats.RemovedByPurge, 0},
		{"leave forbidden", state, chats.LeaveFinished{Source: chats.LeavePurge, Membership: membership, Result: lifecycleResult(telegram.Forbidden)}, chats.RemovedByPurge, 0},
		{"leave saw migration", state, chats.LeaveFinished{Source: chats.LeavePurge, Membership: membership, Result: migrated}, chats.RemovedMigrated, migratedTo},
		{"idle leave", state, chats.LeaveFinished{
			Source: chats.LeaveIdle, Membership: membership, FactVersion: state.Version, Result: lifecycleResult(telegram.OK),
		}, chats.RemovedByIdle, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			decision := chats.Step(tc.before, tc.event, now, policy)
			row := lifecycleRequire[chats.Persist](t, decision).Record
			if row.State != chats.Removed || row.RemovedAt != now.Unix() || row.PurgeAfter != row.RemovedAt || row.PurgeRequested ||
				row.RemovedReason != tc.reason || row.MigratedTo != tc.migratedTo || decision.NewMemberEpoch {
				t.Fatalf("removal did not persist immediate cleanup and clear intent: %+v", decision)
			}
			lifecycleForbid[chats.Reply](t, decision)
		})
	}
}

func TestUncertainLeavePreservesPurgeIntentForMemberDeparture(t *testing.T) {
	now, policy := lifecycleNow(), lifecyclePolicy()
	state := lifecycleState(chats.Active)
	state.Record.PurgeRequested = true
	left := lifecycleUpdate(1, models.ChatMemberTypeAdministrator, models.ChatMemberTypeLeft, 0)
	for _, tc := range []struct {
		name   string
		result sender.Result
	}{
		{"retry", lifecycleResult(telegram.Retry)},
		{"queue full", sender.DroppedResult(sender.Busy, nil)},
		{"expired", sender.DroppedResult(sender.Expired, nil)},
		{"shutdown", sender.DroppedResult(sender.Shutdown, nil)},
		{"unauthorized", lifecycleResult(telegram.Unauthorized)},
		{"conflict", lifecycleResult(telegram.Conflict)},
		{"fatal", lifecycleResult(telegram.Fatal)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			leave := chats.LeaveFinished{Source: chats.LeavePurge, Membership: state.MembershipSnapshot(), Result: tc.result}
			uncertain := chats.Step(state, leave, now, policy)
			lifecycleForbid[chats.Persist](t, uncertain)
			if uncertain.Stale || uncertain.Next != state {
				t.Fatalf("uncertain leave changed the record: %+v", uncertain)
			}
			removed := chats.Step(uncertain.Next, left, now.Add(time.Second), policy)
			row := lifecycleRequire[chats.Persist](t, removed).Record
			if row.State != chats.Removed || row.PurgeRequested || row.PurgeAfter != now.Add(time.Second).Unix() {
				t.Fatalf("late member departure did not consume purge intent: %+v", row)
			}
			after := chats.Step(removed.Next, leave, now.Add(2*time.Second), policy)
			lifecycleForbid[chats.Persist](t, after)
			if after.Next != removed.Next {
				t.Fatalf("late leave receipt rescheduled a removal: %+v", after)
			}
		})
	}
}

func TestPurgeLeaveCompletionRejectsStaleMembership(t *testing.T) {
	now, policy := lifecycleNow(), lifecyclePolicy()
	active, removed := lifecycleState(chats.Active), lifecycleState(chats.Removed)
	active.Record.PurgeRequested = true
	oldMembership := active.MembershipSnapshot()
	oldMembership.Epoch--
	migrated := lifecycleResult(telegram.Migrated)
	migrated.Outcome.MigrateTo = -100456
	for _, tc := range []struct {
		name       string
		state      chats.State
		membership chats.MembershipSnapshot
		result     sender.Result
	}{
		{"successful leave from earlier membership", active, oldMembership, lifecycleResult(telegram.OK)},
		{"migration from earlier membership", removed, oldMembership, migrated},
		{"missing membership snapshot", active, chats.MembershipSnapshot{Epoch: active.MemberEpoch}, lifecycleResult(telegram.OK)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			decision := chats.Step(tc.state, chats.LeaveFinished{
				Source: chats.LeavePurge, Membership: tc.membership, Result: tc.result,
			}, now, policy)
			if !decision.Stale || decision.Next != tc.state || decision.NewMemberEpoch || len(decision.Effects) != 0 {
				t.Fatalf("stale leave affected a different membership: %+v", decision)
			}
		})
	}
}

func TestPurgeIntentFollowsOwnerMembershipAndAdministratorStatus(t *testing.T) {
	now, policy := lifecycleNow(), lifecyclePolicy()
	active, degraded := lifecycleState(chats.Active), lifecycleState(chats.Degraded)
	active.Record.PurgeRequested, degraded.Record.PurgeRequested = true, true
	activeProbe, activeRequest := chats.BeginProbe(active, chats.StartProbe{Trigger: chats.ProbeUnknown}, now, erasure.Mark{})
	degradedProbe, degradedRequest := chats.BeginProbe(degraded, chats.StartProbe{Trigger: chats.ProbeUnknown}, now, erasure.Mark{})
	admin, member, left, kicked := models.ChatMemberTypeAdministrator, models.ChatMemberTypeMember, models.ChatMemberTypeLeft, models.ChatMemberTypeBanned
	const nextOwner = 13
	ownerTransfer := lifecycleProbe(activeRequest, admin, chats.InviteUsers)
	ownerTransfer.Admins.CreatorID = nextOwner
	sameOwnerClaim := chats.OwnerSet{UserID: active.Record.OwnerID}
	// A same-owner claim blocks the Probe's owner write while preserving the intent.
	reclaimed := chats.Step(activeProbe, sameOwnerClaim, now, policy).Next
	noCreator := ownerTransfer
	noCreator.Admins.CreatorID = 0
	ownerless := activeProbe
	ownerless.Record.OwnerID = 0
	memberWrite := chats.Step(reclaimed, lifecycleUpdate(1, admin, admin, chats.InviteUsers), now, policy)
	lifecycleRequire[chats.Persist](t, memberWrite)
	if memberWrite.Next.Version <= activeRequest.Version {
		t.Fatal("member update did not advance the fact version past the in-flight Probe")
	}
	newerFacts := chats.Step(activeProbe, lifecycleUpdate(1, admin, admin, chats.InviteUsers), now, policy).Next
	blockedOwnerTransfer := lifecycleProbe(activeRequest, admin, 0)
	blockedOwnerTransfer.Admins.CreatorID = nextOwner
	blockedOwnerTransfer.SkipOwner = true
	probeDemotion := lifecycleProbe(activeRequest, member, 0)
	probeDemotion.Admins.CreatorID = active.Record.OwnerID
	probeDowngrade := lifecycleProbe(activeRequest, admin, 0)
	probeDowngrade.Admins.CreatorID = active.Record.OwnerID
	probePromotion := lifecycleProbe(degradedRequest, admin, chats.InviteUsers)
	probePromotion.Admins.CreatorID = degraded.Record.OwnerID
	for _, tc := range []struct {
		name     string
		before   chats.State
		event    chats.Event
		state    chats.ChatState
		owner    int64
		newEpoch bool
		intent   bool
		noWrite  bool
	}{
		{"claim by same user", active, sameOwnerClaim, chats.Active, active.Record.OwnerID, false, true, true},
		{"claim by new user", active, chats.OwnerSet{UserID: nextOwner}, chats.Active, nextOwner, false, false, false},
		{"Probe observed new owner", activeProbe, ownerTransfer, chats.Active, nextOwner, false, false, false},
		{"accepted Probe found no creator after a same-owner claim", reclaimed, noCreator, chats.Active, active.Record.OwnerID, false, false, false},
		{"accepted Probe found no creator and owner already empty", ownerless, noCreator, chats.Active, 0, false, true, true},
		{"stale Probe observed different owner", memberWrite.Next, ownerTransfer, chats.Active, active.Record.OwnerID, false, true, true},
		{"stale Probe with blocked owner write", newerFacts, blockedOwnerTransfer, chats.Active, 0, false, false, false},
		{"bot rejoined", active, lifecycleUpdate(1, left, admin, chats.InviteUsers), chats.Active, 0, true, false, false},
		{"member update to onboarding", active, lifecycleUpdate(1, admin, member, 0), chats.Onboarding, active.Record.OwnerID, false, false, false},
		{"Probe to onboarding", activeProbe, probeDemotion, chats.Onboarding, active.Record.OwnerID, false, false, false},
		{"member update to degraded", active, lifecycleUpdate(1, admin, admin, 0), chats.Degraded, active.Record.OwnerID, false, true, false},
		{"member update to active", degraded, lifecycleUpdate(1, admin, admin, chats.InviteUsers), chats.Active, degraded.Record.OwnerID, false, true, false},
		{"Probe to degraded", activeProbe, probeDowngrade, chats.Degraded, active.Record.OwnerID, false, true, false},
		{"Probe to active", degradedProbe, probePromotion, chats.Active, degraded.Record.OwnerID, false, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			decision := chats.Step(tc.before, tc.event, now, policy)
			if tc.noWrite {
				lifecycleForbid[chats.Persist](t, decision)
			} else if persisted := lifecycleRequire[chats.Persist](t, decision).Record; persisted != decision.Next.Record {
				t.Fatalf("committed state differs from the stored row: %+v", decision)
			}
			seq := tc.before.MemberEpoch
			state := lifecycleCommit(decision, now, &seq)
			row := state.Record
			if row.State != tc.state || row.OwnerID != tc.owner || decision.NewMemberEpoch != tc.newEpoch || row.PurgeRequested != tc.intent {
				t.Fatalf("transition persisted unexpected state or intent: %+v", decision)
			}
			departedAt := now.Add(time.Second)
			departure := lifecycleUpdate(2, admin, kicked, 0)
			removed := chats.Step(state, departure, departedAt, policy)
			row = lifecycleRequire[chats.Persist](t, removed).Record
			want := departedAt.Unix()
			if !tc.intent {
				want = departedAt.Add(policy.RemovedRetention).Unix()
			}
			if row.State != chats.Removed || row.RemovedReason != chats.RemovedKicked || row.PurgeAfter != want || row.PurgeRequested {
				t.Fatalf("departure stored %+v, want removed with cleanup at %d and cleared intent", row, want)
			}
		})
	}
}

func TestReentryClearsPurgeIntentBeforeOlderMemberDeparture(t *testing.T) {
	now, policy := lifecycleNow(), lifecyclePolicy()
	for _, old := range []models.ChatMemberType{models.ChatMemberTypeLeft, models.ChatMemberTypeRestricted} {
		t.Run(string(old), func(t *testing.T) {
			state := lifecycleState(chats.Active)
			state.Record.PurgeRequested = true
			seq := state.MemberEpoch
			joined := lifecycleUpdate(2, old, models.ChatMemberTypeAdministrator, chats.InviteUsers)
			newMembership := chats.Step(state, joined, now, policy)
			row := lifecycleRequire[chats.Persist](t, newMembership).Record
			if !newMembership.NewMemberEpoch || row.PurgeRequested || row.State != chats.Active || row.OwnerID != 0 {
				t.Fatalf("reentry did not clear previous intent and owner: %+v", newMembership)
			}
			state = lifecycleCommit(newMembership, now, &seq)
			left := lifecycleUpdate(1, models.ChatMemberTypeAdministrator, models.ChatMemberTypeLeft, 0)
			stale := chats.Step(state, left, now.Add(time.Second), policy)
			lifecycleForbid[chats.Persist](t, stale)
			if !stale.Stale || stale.Next != state {
				t.Fatalf("old departure affected new membership: %+v", stale)
			}
		})
	}
}

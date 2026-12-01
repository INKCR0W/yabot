package chats

import (
	"testing"
	"time"

	"github.com/go-telegram/bot/models"

	"github.com/INKCR0W/yabot/internal/platform/sender"
	"github.com/INKCR0W/yabot/internal/platform/telegram"
)

func TestRuntimePurgeMigrationReceiptEnrichesCommittedDeparture(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		probe bool
	}{
		{"first leave", false},
		{"leave after reported Probe", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assertRuntimePurgeMigrationAfterDeparture(t, tc.probe)
		})
	}
}

func assertRuntimePurgeMigrationAfterDeparture(t *testing.T, probe bool) {
	t.Helper()
	const id = -100857
	h := newRuntimeHarness(t, runtimeOptions{beforeStart: func(h *runtimeHarness) { h.seedActive(id, 1) }})
	leave := acceptRuntimePurge(h, id)
	if probe {
		failPurgeRequest(h, leave)
		h.settleEffects(id)
		finishPurgeProbe(h, h.startReportedProbe(id), runtimeProbeAdmin, purgeOriginalOwner)
		leave = h.nextRequest("leaveChat")
	}
	var result sender.Result
	held := leave
	held.Done = func(completion sender.Result) { result = completion }
	h.finishRequestEnvelope(held, runtimeMigrationEnvelope)
	if result.Outcome.Class != telegram.Migrated || result.Outcome.MigrateTo != runtimeMigrationTarget {
		t.Fatalf("leaveChat outcome = %+v, want migration to %d", result.Outcome, runtimeMigrationTarget)
	}

	h.apply(purgeMemberUpdate(h, id, 2, models.ChatMemberTypeAdministrator, models.ChatMemberTypeLeft, false))
	assertStoredPurgeRemoval(h, id, RemovedLeft, 0)
	want := h.snapshot(id)
	want.RemovedReason, want.MigratedTo = RemovedMigrated, runtimeMigrationTarget
	h.advance(time.Minute)
	leave.Done(result)
	h.settleEffects(id)

	assertRuntimePurgeState(h, id, want, true)
	if _, exists := h.chats.State(runtimeMigrationTarget); exists {
		t.Fatal("purge migration created a record for the destination")
	}
	h.assertProbeTicket(0)
	h.assertNoRequest()
}

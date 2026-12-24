package guard

import (
	"testing"
	"time"

	"github.com/go-telegram/bot/models"

	"github.com/INKCR0W/yabot/internal/platform/dispatch"
	"github.com/INKCR0W/yabot/internal/platform/store"
	"github.com/INKCR0W/yabot/internal/tenant/chats"
	"github.com/INKCR0W/yabot/internal/tenant/contract"
)

const missedChat = int64(-100123)

func newMissedRuntime(t *testing.T, state chats.ChatState, tickets int) *runtimeHarness {
	return newRuntime(t, func(d *Deps, dd *dispatch.Deps) {
		d.Chats = noticeTestView{d.Chats, chats.ChatSnapshot{ChatID: missedChat, State: state, Type: models.ChatTypeSupergroup, OwnerID: 41}}
		dd.TicketsPerShard = tickets
	})
}

func (r *runtimeHarness) acceptLate(user, updateID int64) dispatch.Receipt {
	return r.router.Accept(&models.Update{ID: updateID, ChatJoinRequest: &models.ChatJoinRequest{
		Chat: models.Chat{ID: missedChat}, From: models.User{ID: user, FirstName: "Late", Username: "invented_late"}, QueryID: "late", Date: int(r.clock.Now().Add(-time.Minute).Unix()),
	}}, r.clock.Now())
}

func unrecorded(r *runtimeHarness) uint64 {
	return r.metrics.GetOrCreateCounter("yabot_guard_missed_unrecorded_total").Get()
}

func TestRuntimeRecordsApplicationThatArrivedTooLate(t *testing.T) {
	r := newMissedRuntime(t, chats.Active, 16)
	db := newGuardTestStore(t)
	receipt := r.acceptLate(100, 1)
	// The update is settled without waiting for the record.
	assertApplicationsAck(t, receipt)
	commitFlowWrite(t, db, r.write())
	r.flush(keyOf(missedChat, 100))
	assertNoRuntimeEffects(t, r)

	rows := readGuardRecentHistory(t, db, r.clock.Now().Add(-time.Minute))
	if len(rows) != 1 || rows[0].User != 100 || rows[0].Result != ResultMissed || rows[0].Order.ID != 1 {
		t.Fatalf("history = %+v, want one missed application", rows)
	}
	if sent := r.clock.Now().Add(-time.Minute); !rows[0].RecvAt.Equal(sent) || !rows[0].ClosedAt.Equal(r.clock.Now()) {
		t.Fatalf("recorded at %s, closed at %s, want the request time %s and now", rows[0].RecvAt, rows[0].ClosedAt, sent)
	}
	if got := unrecorded(r); got != 0 {
		t.Fatalf("unrecorded = %d, want none", got)
	}
	var queued int
	if err := db.Read().QueryRowContext(t.Context(), `SELECT queued FROM guard_daily WHERE chat_id = ?`, missedChat).Scan(&queued); err != nil || queued != 1 {
		t.Fatalf("daily queued = %d (%v), want one", queued, err)
	}
	r.g.deps.Store = db
	entries, _, err := r.g.Applications(t.Context(), missedChat, contract.ApplicationQuery{Filter: contract.MissedApplications, Limit: 50})
	if err != nil || len(entries) != 1 || entries[0].UserID != 100 || entries[0].Status != "missed" ||
		entries[0].Name != "Late" || entries[0].Username != "invented_late" {
		t.Fatalf("missed applications = %+v (%v), want user 100", entries, err)
	}
}

func TestRuntimeRecordsMissedApplicationsOnlyInGuardedGroups(t *testing.T) {
	for _, state := range []chats.ChatState{chats.NoRecord, chats.Onboarding, chats.Degraded, chats.Removed} {
		r := newMissedRuntime(t, state, 16)
		assertApplicationsAck(t, r.acceptLate(100, 1))
		r.flush(keyOf(missedChat, 100))
		if len(r.writes) != 0 {
			t.Errorf("chat in state %v got a missed record", state)
		}
	}
	r := newMissedRuntime(t, chats.Active, 16)
	patchRuntimeSettings(t, r, missedChat, "enabled", "false")
	assertApplicationsAck(t, r.acceptLate(100, 1))
	r.flush(keyOf(missedChat, 100))
	if len(r.writes) != 0 {
		t.Error("a group with verification off got a missed record")
	}
}

func TestRuntimeMissedRecordsYieldToNewApplications(t *testing.T) {
	r := newMissedRuntime(t, chats.Active, 4)
	for user := int64(1); user <= 6; user++ {
		assertApplicationsAck(t, r.acceptLate(user, user))
	}
	r.flush(keyOf(missedChat, 1))
	if got := len(r.writes); got != 3 || unrecorded(r) != 3 {
		t.Fatalf("records = %d, unrecorded = %d, want three of each", got, unrecorded(r))
	}
	// The ticket left free admits a new application.
	r.accept(missedChat, 50, 50, "fresh")
	r.flush(keyOf(missedChat, 50))
	if got := len(r.writes); got != 4 {
		t.Fatalf("writes = %d, want the new application's session as well", got)
	}
	for range 4 {
		r.write().done(nil)
	}
	r.send().Done(runtimeShutdownResult())
}

func TestRuntimeMissedRecordFailureIsOnlyCounted(t *testing.T) {
	r := newMissedRuntime(t, chats.Active, 16)
	r.store.failNext(store.ErrBusy)
	assertApplicationsAck(t, r.acceptLate(1, 1))
	r.flush(keyOf(missedChat, 1))
	assertApplicationsAck(t, r.acceptLate(2, 2))
	r.write().done(store.ErrAborted)
	r.flush(keyOf(missedChat, 2))
	assertNoRuntimeEffects(t, r)
	if got := unrecorded(r); got != 2 {
		t.Fatalf("unrecorded = %d, want both failures", got)
	}
}

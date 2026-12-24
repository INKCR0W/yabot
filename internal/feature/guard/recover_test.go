package guard

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/INKCR0W/yabot/internal/platform/dispatch"
	"github.com/INKCR0W/yabot/internal/platform/sender"
	"github.com/INKCR0W/yabot/internal/platform/store"
	"github.com/INKCR0W/yabot/internal/platform/store/storetest"
	"github.com/INKCR0W/yabot/internal/platform/telegram"
)

func TestRecoverMergesHistoryByOrderAndCooldownByClosure(t *testing.T) {
	db := newGuardTestStore(t)
	r := newRuntime(t, func(d *Deps, _ *dispatch.Deps) { d.Store = db })
	now := r.clock.Now()
	latest := recoverySession(now, -501, 1, 30)
	latest.Reason = ReasonVerified
	older := recoverySession(now, latest.Chat, latest.User, 20)
	older.Reason = ReasonVerifyFailed
	earliest := recoverySession(now, latest.Chat, latest.User, 10)
	earliest.Reason = ReasonAttemptsExhausted
	excluded := recoverySession(now, latest.Chat, latest.User, 5)
	excluded.Reason = ReasonCooldown
	active := recoverySession(now, latest.Chat, 2, 40)
	previous := recoverySession(now, active.Chat, active.User, 25)
	previous.Reason = ReasonTimeout
	tooOld := recoverySession(now, latest.Chat, 3, 50)
	writes := newSessionWrites(db)
	writeGuardOp(t, db, func(tx *sql.Tx) error {
		for _, row := range []struct {
			session Session
			result  Result
			age     time.Duration
		}{
			{excluded, ResultDeclined, 5 * time.Minute},
			{older, ResultDeclined, 10 * time.Minute},
			{latest, ResultApproved, 20 * time.Minute},
			{earliest, ResultDeclined, 25 * time.Minute},
			{previous, ResultDeclined, 30 * time.Minute},
			{tooOld, ResultApproved, time.Hour},
		} {
			if err := writes.insertHistory(tx, row.session, row.result, now.Add(-row.age)); err != nil {
				return err
			}
		}
		if err := writes.writeSession(tx, active); err != nil {
			return err
		}
		oldActive := recoverySession(now, latest.Chat, latest.User, 15)
		return writes.writeSession(tx, oldActive)
	})
	startGuardForTest(t, r)
	for _, tc := range []struct {
		name       string
		session    Session
		result     Result
		declinedAt time.Time
		present    bool
	}{
		{"newest history", latest, ResultApproved, now.Add(-10 * time.Minute), true},
		{"newest active session", active, "", now.Add(-30 * time.Minute), true},
		{"outside preload window", tooOld, "", time.Time{}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := recoveredRecent(t, r, tc.session, now)
			if ok != tc.present {
				t.Fatalf("recent application present = %t, want %t", ok, tc.present)
			}
			if ok && (got.Order != tc.session.Order() || got.RecvMilli != tc.session.RecvAt.UnixMilli() ||
				got.QueryHash != hashQuery(tc.session.QueryID) || got.Result != tc.result || !got.DeclinedAt.Equal(tc.declinedAt)) {
				t.Fatalf("restored application = %+v, want order %v, result %q and decline time %v", got, tc.session.Order(), tc.result, tc.declinedAt)
			}
		})
	}
	if _, ok := recoveredRecent(t, r, latest, now.Add(49*time.Minute)); !ok {
		t.Fatal("history entry expired before the qualifying closure's hour elapsed")
	}
	if _, ok := recoveredRecent(t, r, latest, now.Add(50*time.Minute)); ok {
		t.Fatal("history entry expiry was reset to recovery time")
	}
	if _, ok := recoveredRecent(t, r, active, now.Add(59*time.Minute)); !ok {
		t.Fatal("active entry expired before its hour elapsed")
	}
	if _, ok := recoveredRecent(t, r, active, now.Add(time.Hour)); ok {
		t.Fatal("active entry survived past its hour")
	}
}

func TestRecoverAfterRestartReplaysApprovalAndRestoresClosedRequests(t *testing.T) {
	dir := storetest.TempDir(t)
	var unsent, closed, declined Session
	if !t.Run("before stop", func(t *testing.T) {
		db := openGuardTestStore(t, dir)
		r := newRuntime(t, func(d *Deps, _ *dispatch.Deps) { d.Store = db })
		now := r.clock.Now()
		unsent = recoverySession(now, -511, 1, 10)
		closed = recoverySession(now, -512, 2, 20)
		declined = recoverySession(now, -513, 3, 30)
		unsent.Name, unsent.Username = "Dana Reyes", "invented_one"
		for _, s := range []*Session{&unsent, &closed, &declined} {
			s.State, s.Decision, s.Reason, s.DecidingSince = StateDeciding, DecisionApprove, ReasonVerified, now
		}
		declined.Decision, declined.Reason = DecisionDecline, ReasonVerifyFailed
		writeRecoverySessions(t, db, unsent, closed, declined)
		startGuardForTest(t, r)
		for range 3 {
			req := r.send()
			if req.ChatID == unsent.Chat {
				req.Done(sender.Result{Dropped: sender.Shutdown})
			} else {
				req.Done(flowResult(telegram.OK, telegram.ReasonNone))
			}
		}
		settleRecoveryWrite(t, r, db, keyOf(unsent.Chat, unsent.User))
		if got := readGuardSessions(t, db); len(got) != 1 || got[0].QueryID != unsent.QueryID {
			t.Fatalf("active rows before restart = %+v", got)
		}
	}) {
		return
	}

	db := openGuardTestStore(t, dir)
	r := newRuntime(t, func(d *Deps, _ *dispatch.Deps) { d.Store = db })
	startGuardForTest(t, r)
	approval := r.send()
	approval.Done(flowResult(telegram.OK, telegram.ReasonNone))
	assertFlowRequest(t, approval, answerMethod, sender.Decision, unsent.Chat, time.Time{},
		map[string][]string{"chat_join_request_query_id": {unsent.QueryID}, "result": {"approve"}})
	assertApplicationsAck(t, r.accept(closed.Chat, closed.User, closed.UpdateID, closed.QueryID))
	assertNoRuntimeEffects(t, r)
	if count := r.metrics.GetOrCreateCounter(`yabot_dispatch_stale_updates_total{route="chat_join_request"}`).Get(); count != 1 {
		t.Fatalf("replayed closed application counted as stale %d times", count)
	}
	if got, ok := recoveredRecent(t, r, closed, r.clock.Now()); !ok || got.QueryHash != hashQuery(closed.QueryID) || got.Result.APIResult() != "approved" {
		t.Fatalf("closed result for open = %+v, present = %t", got, ok)
	}
	assertApplicationsAck(t, r.accept(declined.Chat, declined.User, declined.UpdateID+1, "cooldown-retry"))
	finishCooldownNotice(t, r, declined.User)
	cooldown := r.send()
	cooldown.Done(flowResult(telegram.OK, telegram.ReasonNone))
	assertFlowRequest(t, cooldown, answerMethod, sender.Deadline, declined.Chat, r.clock.Now().Add(8*time.Second),
		map[string][]string{"chat_join_request_query_id": {"cooldown-retry"}, "result": {"decline"}})
	settleRecoveryWrite(t, r, db, keyOf(declined.Chat, declined.User))
	var approvals, cooldowns int
	for _, row := range readGuardRecentHistory(t, db, r.clock.Now().Add(-time.Minute)) {
		if row.QueryHash == hashQuery(unsent.QueryID) && row.Result == ResultApproved {
			approvals++
		}
		if row.QueryHash == hashQuery("cooldown-retry") && row.Result == ResultDeclined && row.Reason == ReasonCooldown {
			cooldowns++
		}
	}
	if approvals != 1 || cooldowns != 1 {
		t.Fatalf("history contains %d recovered approvals and %d cooldown declines", approvals, cooldowns)
	}
	entries, err := r.g.ApplicantHistory(t.Context(), unsent.Chat, unsent.User)
	if err != nil || len(entries) != 1 || entries[0].Name != unsent.Name || entries[0].Username != unsent.Username {
		t.Fatalf("recovered approval = %+v (%v), want the applicant's name and username", entries, err)
	}
	today := r.clock.Now().Unix() / 86400
	checkDaily(t, db, dailyRow{declined.Chat, today, 0, 2, 0}, dailyRow{closed.Chat, today, 1, 0, 0},
		dailyRow{unsent.Chat, today, 1, 0, 0})
}

func TestRecoverCountsSessionsAboveQuotaUntilTheyClose(t *testing.T) {
	const chat, otherChat = -521, -522
	db := newGuardTestStore(t)
	r := newRuntime(t, func(d *Deps, _ *dispatch.Deps) {
		d.Store, d.MaxActivePerChat, d.MaxActiveTotal = db, 1, 2
	})
	now := r.clock.Now()
	var sessions []Session
	for i := int64(1); i <= 3; i++ {
		s := recoverySession(now, chat, i, i)
		s.Deadline = now.Add(time.Duration(i) * time.Second)
		sessions = append(sessions, s)
	}
	writeRecoverySessions(t, db, sessions...)
	startGuardForTest(t, r)
	active := r.metrics.GetOrCreateGauge("yabot_guard_sessions_active", nil)
	if got := active.Get(); got != 3 {
		t.Fatalf("recovered active sessions = %v, want 3", got)
	}
	for i, s := range sessions {
		if i < 2 {
			id := int64(10 + i)
			assertApplicationsAck(t, r.accept(otherChat, id, id, "over-global-quota"))
			assertNoRuntimeEffects(t, r)
		} else {
			assertApplicationsAck(t, r.accept(chat, 20, 20, "over-chat-quota"))
			request := r.send()
			request.Done(flowResult(telegram.OK, telegram.ReasonNone))
			assertFlowRequest(t, request, answerMethod, sender.Deadline, chat, r.clock.Now().Add(8*time.Second),
				map[string][]string{"chat_join_request_query_id": {"over-chat-quota"}, "result": {"queue"}})
			settleRecoveryWrite(t, r, db, keyOf(chat, 20))
		}
		advanceFlowTimer(t, r, s.Deadline)
		request := r.send()
		request.Done(flowResult(telegram.OK, telegram.ReasonNone))
		settleRecoveryWrite(t, r, db, keyOf(s.Chat, s.User))
		if got, want := active.Get(), float64(2-i); got != want {
			t.Fatalf("active sessions after closure = %v, want %v", got, want)
		}
	}
	assertApplicationsAck(t, r.accept(chat, 21, 21, "within-quota"))
	request := r.send()
	request.Done(sender.Result{Dropped: sender.Shutdown})
	if request.Method != p0Method || active.Get() != 1 {
		t.Fatalf("admission after closing recovered sessions sent %s with %v active", request.Method, active.Get())
	}
}

func TestRecoverSendsAUserCausedDecisionWithoutTheDisplayDelay(t *testing.T) {
	const chat = -525
	db := newGuardTestStore(t)
	r := newRuntime(t, func(d *Deps, _ *dispatch.Deps) { d.Store = db })
	now := r.clock.Now()
	s := recoverySession(now, chat, 1, 1)
	s.State, s.Decision, s.Reason, s.DecidingSince = StateDeciding, DecisionDecline, ReasonClientFailed, now
	s.ClientError = "600010"
	writeRecoverySessions(t, db, s)
	startGuardForTest(t, r)
	answer := r.send()
	assertFlowRequest(t, answer, answerMethod, sender.Decision, chat, time.Time{},
		map[string][]string{"chat_join_request_query_id": {s.QueryID}, "result": {"decline"}})
	answer.Done(flowResult(telegram.OK, telegram.ReasonNone))
	settleRecoveryWrite(t, r, db, keyOf(chat, s.User))
	assertClientError(t, r, chat, "declined", "600010")
}

func TestRecoverPreDecisionUsesOnlyGlobalQuota(t *testing.T) {
	const chat, otherChat = -523, -524
	db := newGuardTestStore(t)
	r := newRuntime(t, func(d *Deps, _ *dispatch.Deps) {
		d.Store, d.MaxActivePerChat, d.MaxActiveTotal = db, 1, 2
	})
	now := r.clock.Now()
	s := recoverySession(now, chat, 1, 1)
	s.State, s.Decision, s.Reason = StateDeciding, DecisionQueue, ReasonDisabled
	s.Deadline, s.DecidingSince = time.Time{}, now
	writeRecoverySessions(t, db, s)
	startGuardForTest(t, r)
	answer := r.send()
	assertFlowRequest(t, answer, answerMethod, sender.Deadline, chat, s.PresentBy,
		map[string][]string{"chat_join_request_query_id": {s.QueryID}, "result": {"queue"}})

	assertApplicationsAck(t, r.accept(chat, 2, 2, "during-recovery"))
	during := r.send()
	if during.Method != p0Method {
		t.Errorf("same-chat request during recovery = %s, want %s", during.Method, p0Method)
	}
	globalMisses := r.metrics.GetOrCreateCounter(`yabot_guard_missed_total{reason="global_limit"}`)
	assertApplicationsAck(t, r.accept(otherChat, 3, 3, "global-limit"))
	r.flush(keyOf(otherChat, 3))
	assertNoRuntimeEffects(t, r)
	if got := globalMisses.Get(); got != 1 {
		t.Errorf("global quota misses during recovery = %d, want 1", got)
	}

	during.Done(flowResult(telegram.Done, telegram.RequestMissing))
	settleRecoveryWrite(t, r, db, keyOf(chat, 2))
	answer.Done(flowResult(telegram.OK, telegram.ReasonNone))
	settleRecoveryWrite(t, r, db, keyOf(chat, 1))
	if got := r.metrics.GetOrCreateGauge("yabot_guard_sessions_active", nil).Get(); got != 0 {
		t.Errorf("active sessions after closing recovered pre decision = %v, want 0", got)
	}

	assertApplicationsAck(t, r.accept(chat, 4, 4, "after-recovery"))
	fresh := r.send()
	fresh.Done(runtimeShutdownResult())
	if fresh.Method != p0Method {
		t.Errorf("same-chat request after recovery = %s, want %s", fresh.Method, p0Method)
	}
	assertApplicationsAck(t, r.accept(chat, 5, 5, "chat-limit"))
	queued := r.send()
	queued.Done(runtimeShutdownResult())
	assertFlowRequest(t, queued, answerMethod, sender.Deadline, chat, now.Add(8*time.Second),
		map[string][]string{"chat_join_request_query_id": {"chat-limit"}, "result": {"queue"}})
	assertApplicationsAck(t, r.accept(otherChat, 6, 6, "global-limit-again"))
	r.flush(keyOf(otherChat, 6))
	assertNoRuntimeEffects(t, r)
	if got := globalMisses.Get(); got != 2 {
		t.Errorf("global quota misses after filling released slots = %d, want 2", got)
	}
}

func TestRecoverLoadsAllSessionsWithSingleSlotInboxes(t *testing.T) {
	db := newGuardTestStore(t)
	r := newRuntime(t, func(d *Deps, dispatcher *dispatch.Deps) {
		d.Store, dispatcher.Inbox, dispatcher.Shards = db, 1, 3
	})
	const total = 37
	var sessions []Session
	for i := range int64(total) {
		sessions = append(sessions, recoverySession(r.clock.Now(), -531, i+1, i+1))
	}
	writeRecoverySessions(t, db, sessions...)
	startGuardForTest(t, r)
	if count := r.metrics.GetOrCreateGauge("yabot_guard_sessions_active", nil).Get(); count != total {
		t.Errorf("active sessions when Start returned = %v, want %d", count, total)
	}
	if count := r.metrics.GetOrCreateGauge("yabot_scheduler_pending", nil).Get(); count != total {
		t.Errorf("scheduled timers when Start returned = %v, want %d", count, total)
	}
}

func TestRecoverStartCancelsWithFullInbox(t *testing.T) {
	db := newGuardTestStore(t)
	unblock := make(chan struct{})
	defer close(unblock)
	scheduler := &recoveryBlockingScheduler{entered: make(chan struct{}), unblock: unblock}
	r := newRuntime(t, func(d *Deps, dispatcher *dispatch.Deps) {
		d.Store, d.Scheduler, dispatcher.Inbox = db, scheduler, 1
	})
	scheduler.taskScheduler = r.scheduler
	now := r.clock.Now()
	const chat = -532
	writeRecoverySessions(t, db, recoverySession(now, chat, 1, 1), recoverySession(now, chat, 2, 2), recoverySession(now, chat, 3, 3))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	started := make(chan error, 1)
	go func() { started <- r.g.Start(ctx) }()
	takeRuntime(t, scheduler.entered)
	if err := r.dispatcher.Submit(keyOf(chat, 4), func(context.Context, *dispatch.Shard) {}); err != nil && !errors.Is(err, dispatch.ErrBusy) {
		t.Fatal(err)
	}
	cancel()
	if err := takeRuntime(t, started); !errors.Is(err, context.Canceled) {
		t.Fatalf("Start with canceled context returned %v", err)
	}
}

func TestRecoverStartRejectsCorruptRows(t *testing.T) {
	for _, tc := range []struct {
		name, sql, want string
	}{
		{"history", "UPDATE guard_history SET query_hash = x'01'", "invalid query hash"},
		{"sessions", "UPDATE guard_sessions SET decision = 'invalid'", "invalid decision"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := newGuardTestStore(t)
			r := newRuntime(t, func(d *Deps, _ *dispatch.Deps) { d.Store = db })
			now := r.clock.Now()
			s := recoverySession(now, -533, 1, 1)
			writeRecoverySessions(t, db, s)
			writeGuardOp(t, db, func(tx *sql.Tx) error { return newSessionWrites(db).insertHistory(tx, s, ResultApproved, now) })
			execGuardSQL(t, db, tc.sql)
			ctx, cancel := context.WithTimeout(t.Context(), runtimeWait)
			defer cancel()
			if err := r.g.Start(ctx); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Start read error = %v, want %q", err, tc.want)
			}
		})
	}
}

type recoveryBlockingScheduler struct {
	taskScheduler
	once    sync.Once
	entered chan struct{}
	unblock <-chan struct{}
}

func (s *recoveryBlockingScheduler) At(at time.Time, key dispatch.Key, task dispatch.Task) {
	s.once.Do(func() {
		close(s.entered)
		<-s.unblock
	})
	s.taskScheduler.At(at, key, task)
}

func recoverySession(now time.Time, chat, user, update int64) Session {
	return Session{
		Chat: chat, User: user, UpdateID: update, QueryID: fmt.Sprintf("query-%d-%d-%d", chat, user, update),
		State: StatePresented, ReqDate: now.Unix(), RecvAt: now, PresentBy: now.Add(time.Second), Deadline: now.Add(time.Minute),
	}
}

func writeRecoverySessions(t *testing.T, db *store.Store, sessions ...Session) {
	t.Helper()
	writes := newSessionWrites(db)
	writeGuardOp(t, db, func(tx *sql.Tx) error {
		for _, s := range sessions {
			if err := writes.writeSession(tx, s); err != nil {
				return err
			}
		}
		return nil
	})
}

func recoveredRecent(t *testing.T, r *runtimeHarness, s Session, now time.Time) (recentApplication, bool) {
	t.Helper()
	k := keyOf(s.Chat, s.User)
	var entry recentApplication
	var ok bool
	r.onShard(k, func(sh *dispatch.Shard) { entry, ok = r.g.shards.Get(sh).recent.get(k, now) })
	return entry, ok
}

func settleRecoveryWrite(t *testing.T, r *runtimeHarness, db *store.Store, k dispatch.Key) {
	t.Helper()
	r.flush(k)
	flushGuardStore(t, db)
	r.flush(k)
}

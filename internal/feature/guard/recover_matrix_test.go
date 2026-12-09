package guard

import (
	"database/sql"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/INKCR0W/yabot/internal/platform/dispatch"
	"github.com/INKCR0W/yabot/internal/platform/sender"
	"github.com/INKCR0W/yabot/internal/platform/store"
	"github.com/INKCR0W/yabot/internal/platform/telegram"
	"github.com/INKCR0W/yabot/internal/tenant/chats"
	"github.com/INKCR0W/yabot/internal/tenant/notify"
)

type recoverMatrixStore struct {
	*store.Store
	commits   chan error
	failFirst atomic.Bool
	writeGate <-chan struct{}
}

func newRecoverMatrixStore(t *testing.T) *recoverMatrixStore {
	t.Helper()
	return &recoverMatrixStore{Store: newGuardTestStore(t), commits: make(chan error, 128)}
}

func (s *recoverMatrixStore) Write(op store.Op, done func(error)) error {
	if s.failFirst.Swap(false) {
		return store.ErrBusy
	}
	if s.writeGate != nil {
		original := op
		op = func(tx *sql.Tx) error {
			<-s.writeGate
			return original(tx)
		}
	}
	return s.Store.Write(op, func(err error) {
		done(err)
		s.commits <- err
	})
}

func (s *recoverMatrixStore) awaitCommit(t *testing.T) {
	t.Helper()
	if err := takeRuntime(t, s.commits); err != nil {
		t.Fatalf("guard write failed: %v", err)
	}
}

func recoverMatrixSession(now time.Time, state State) Session {
	received := now.Add(-5 * time.Second)
	return Session{
		Chat: -101, User: 23, QueryID: "restore-query", State: state,
		ReqDate: received.Unix(), UpdateID: 42, RecvAt: received,
		PresentBy: received.Add(8 * time.Second), Seq: 9,
	}
}

func TestRecoverMatrixPresentingPreservesAmbiguity(t *testing.T) {
	for _, tc := range []struct {
		name   string
		window time.Duration
		resend bool
	}{
		{"within window", time.Millisecond, true},
		{"past window", -time.Millisecond, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := newRecoverMatrixStore(t)
			r := newRuntime(t, func(d *Deps, _ *dispatch.Deps) { d.Store = db })
			now := r.clock.Now()
			s := recoverMatrixSession(now, StatePresenting)
			s.PresentBy = now.Add(tc.window)
			writeGuardOp(t, db.Store, newSessionWrites(db.Store).upsertOp(s))
			startGuardForTest(t, r)
			if tc.resend {
				req := r.send()
				assertFlowRequest(t, req, "sendChatJoinRequestWebApp", sender.Deadline, s.Chat, s.PresentBy,
					map[string][]string{"chat_join_request_query_id": {s.QueryID}, "web_app_url": {"https://guard.example/v/"}})
				req.Done(flowResult(telegram.Done, telegram.QueryExpired))
			}
			db.awaitCommit(t)
			deadline := now.Add(5 * time.Minute)
			rows := readGuardSessions(t, db.Store)
			if len(rows) != 1 || rows[0].State != StatePresented || !rows[0].P0Ambiguous || !rows[0].Deadline.Equal(deadline) {
				t.Fatalf("presenting recovery stored %+v, want presented with ambiguity and deadline %v", rows, deadline)
			}
			advanceFlowTimer(t, r, deadline)
			db.awaitCommit(t)
			r.flush(keyOf(s.Chat, s.User))
			assertFlowEmpty(t, r.sends)
			assertRecoveryHistory(t, db.Store, now, ResultMissed, "")
		})
	}
}

func TestRecoverMatrixDecisions(t *testing.T) {
	for _, tc := range []struct {
		name    string
		pre     bool
		window  time.Duration
		age     time.Duration
		request sender.Class
		outcome telegram.Class
		want    Result
	}{
		{"pre decision within window", true, time.Millisecond, time.Second, sender.Deadline, telegram.OK, ResultDeclined},
		{"pre decision past window", true, -time.Millisecond, time.Second, 0, telegram.OK, ResultMissed},
		{"decision within retry window", false, -time.Second, time.Minute, sender.Decision, telegram.OK, ResultApproved},
		{"decision past retry window", false, -time.Second, time.Hour + time.Millisecond, sender.Decision, telegram.Retry, ResultError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := newRecoverMatrixStore(t)
			notices := make(chan notify.Notice, 4)
			r := newRuntime(t, func(d *Deps, _ *dispatch.Deps) {
				d.Store = db
				d.Notifier = noticeSink(func(n notify.Notice) { notices <- n })
			})
			now := r.clock.Now()
			s := recoverMatrixSession(now, StateDeciding)
			s.PresentBy, s.DecidingSince = now.Add(tc.window), now.Add(-tc.age)
			var sendDeadline time.Time
			if tc.pre {
				s.Decision, s.Reason = DecisionDecline, ReasonBlacklisted
				sendDeadline = s.PresentBy
			} else {
				s.RecvAt = s.DecidingSince.Add(-time.Minute)
				s.ReqDate, s.PresentBy = s.RecvAt.Unix(), s.RecvAt.Add(8*time.Second)
				s.Deadline = s.DecidingSince
				s.Decision, s.Reason = DecisionApprove, ReasonVerified
			}
			writeGuardOp(t, db.Store, newSessionWrites(db.Store).upsertOp(s))
			startGuardForTest(t, r)
			if tc.request != 0 {
				req := r.send()
				assertFlowRequest(t, req, "answerChatJoinRequestQuery", tc.request, s.Chat, sendDeadline,
					map[string][]string{"chat_join_request_query_id": {s.QueryID}, "result": {string(s.Decision)}})
				req.Done(flowResult(tc.outcome, telegram.ReasonNone))
			}
			db.awaitCommit(t)
			r.flush(keyOf(s.Chat, s.User))
			assertRecoveryHistory(t, db.Store, now, tc.want, s.Reason)
			if tc.want == ResultMissed {
				if n := takeRuntime(t, notices); n.ChatID != s.Chat || n.Kind != "guard_missed" || n.Cooldown != time.Hour {
					t.Fatalf("recovered missed notice = %+v", n)
				}
			}
			assertFlowEmpty(t, notices)
			assertFlowEmpty(t, r.sends)
			if pending := r.metrics.GetOrCreateGauge("yabot_scheduler_pending", nil).Get(); pending != 0 {
				t.Fatalf("recovered decision left %g timers", pending)
			}
		})
	}
}

func TestRecoverMatrixRearmsDeadline(t *testing.T) {
	for _, tc := range []struct {
		state State
		chat  chats.ChatState
	}{
		{StatePresented, chats.Degraded},
		{StateVerifying, chats.NoRecord},
	} {
		t.Run(string(tc.state), func(t *testing.T) {
			db := newRecoverMatrixStore(t)
			r := newRuntime(t, func(d *Deps, _ *dispatch.Deps) {
				d.Store, d.Chats = db, flowChatView(tc.chat)
			})
			now := r.clock.Now()
			s := recoverMatrixSession(now, tc.state)
			s.Deadline = now.Add(time.Minute)
			writeGuardOp(t, db.Store, newSessionWrites(db.Store).upsertOp(s))
			startGuardForTest(t, r)
			assertFlowEmpty(t, r.sends)
			advanceFlowTimer(t, r, s.Deadline)
			req := r.send()
			assertFlowRequest(t, req, "answerChatJoinRequestQuery", sender.Decision, s.Chat, time.Time{},
				map[string][]string{"chat_join_request_query_id": {s.QueryID}, "result": {"decline"}})
			req.Done(flowResult(telegram.OK, telegram.ReasonNone))
			db.awaitCommit(t)
			db.awaitCommit(t)
			assertRecoveryHistory(t, db.Store, now, ResultDeclined, ReasonTimeout)
		})
	}
}

func TestRecoverMatrixClosesRemovedChat(t *testing.T) {
	db := newRecoverMatrixStore(t)
	gate := make(chan struct{})
	release := sync.OnceFunc(func() { close(gate) })
	defer release()
	db.writeGate = gate
	r := newRuntime(t, func(d *Deps, _ *dispatch.Deps) {
		d.Store, d.Chats = db, flowChatView(chats.Removed)
	})
	now := r.clock.Now()
	s := recoverMatrixSession(now, StatePresenting)
	writeGuardOp(t, db.Store, newSessionWrites(db.Store).upsertOp(s))
	startGuardForTest(t, r)
	if got := readGuardSessions(t, db.Store); len(got) != 1 || got[0].State != StatePresenting {
		t.Fatalf("removed chat before recovery commit = %+v, want original presenting row", got)
	}
	assertFlowEmpty(t, r.sends)
	release()
	db.awaitCommit(t)
	r.flush(keyOf(s.Chat, s.User))
	assertRecoveryHistory(t, db.Store, now, ResultChatClosed, "")
	assertFlowEmpty(t, r.sends)
}

func assertRecoveryHistory(t *testing.T, db *store.Store, start time.Time, result Result, reason Reason) {
	t.Helper()
	if got := readGuardSessions(t, db); len(got) != 0 {
		t.Fatalf("active rows after closure: %+v", got)
	}
	rows := readGuardRecentHistory(t, db, start.Add(-time.Second))
	if len(rows) != 1 || rows[0].Result != result || rows[0].Reason != reason {
		t.Fatalf("history = %+v, want one closure with result %q and reason %q", rows, result, reason)
	}
}

type recoverReplayChat struct{ removed atomic.Bool }

func (c *recoverReplayChat) State(chat int64) (chats.ChatSnapshot, bool) {
	state := chats.Active
	if c.removed.Load() {
		state = chats.Removed
	}
	return chats.ChatSnapshot{ChatID: chat, State: state}, true
}

func (c *recoverReplayChat) Version() uint64 {
	if c.removed.Load() {
		return 1
	}
	return 2
}

func (c *recoverReplayChat) ChangesSince(version uint64) ([]chats.Change, uint64, bool) {
	now := c.Version()
	return nil, now, version != now
}

func TestRecoverMatrixWriteReplayReadsLatestInputs(t *testing.T) {
	db := newRecoverMatrixStore(t)
	db.failFirst.Store(true)
	view := &recoverReplayChat{}
	view.removed.Store(true)
	r := newRuntime(t, func(d *Deps, _ *dispatch.Deps) { d.Store, d.Chats = db, view })
	now := r.clock.Now()
	s := recoverMatrixSession(now, StatePresenting)
	s.PresentBy = now.Add(time.Millisecond)
	writeGuardOp(t, db.Store, newSessionWrites(db.Store).upsertOp(s))
	startGuardForTest(t, r)
	rows := readGuardSessions(t, db.Store)
	if db.failFirst.Load() || len(rows) != 1 || rows[0].State != StatePresenting {
		t.Fatalf("first recovery write did not fail with the presenting row intact: %+v", rows)
	}
	view.removed.Store(false)
	r.advance(time.Second)
	db.awaitCommit(t)
	r.flush(keyOf(s.Chat, s.User))
	rows = readGuardSessions(t, db.Store)
	deadline := r.clock.Now().Add(5 * time.Minute)
	if len(rows) != 1 || rows[0].State != StatePresented || !rows[0].P0Ambiguous || !rows[0].Deadline.Equal(deadline) {
		t.Fatalf("replayed recovery stored %+v, want presented with deadline %v", rows, deadline)
	}
	assertFlowEmpty(t, r.sends)
}

type recoverObservedScheduler struct {
	taskScheduler
	deadlines chan time.Time
}

func (s *recoverObservedScheduler) At(at time.Time, k dispatch.Key, task dispatch.Task) {
	s.taskScheduler.At(at, k, task)
	s.deadlines <- at
}

func TestRecoverSpreadsExpiredDeadlines(t *testing.T) {
	const count = 40
	db := newRecoverMatrixStore(t)
	trace := &recoverObservedScheduler{deadlines: make(chan time.Time, count)}
	r := newRuntime(t, func(d *Deps, dd *dispatch.Deps) {
		d.Store, d.Scheduler = db, trace
		dd.TicketsPerShard = count
	})
	trace.taskScheduler = runtimeScheduler{r.scheduler, r.timers}
	now := r.clock.Now()
	writes := newSessionWrites(db.Store)
	writeGuardOp(t, db.Store, func(tx *sql.Tx) error {
		for i := range count {
			s := recoverMatrixSession(now, StatePresented)
			s.User, s.QueryID = int64(i+1), "expired-"+strconv.Itoa(i)
			s.Deadline = now.Add(-time.Second)
			if err := writes.writeSession(tx, s); err != nil {
				return err
			}
		}
		return nil
	})
	startGuardForTest(t, r)
	deadlines := make([]time.Time, count)
	for i := range deadlines {
		at := takeRuntime(t, trace.deadlines)
		if at.Before(now) || at.After(now.Add(10*time.Second)) {
			t.Fatalf("recovered deadline scheduled for %v, outside the recovery window from %v", at, now)
		}
		deadlines[i] = at
	}
	slices.SortFunc(deadlines, time.Time.Compare)
	if deadlines[0].Equal(deadlines[len(deadlines)-1]) {
		t.Fatalf("all %d expired deadlines were scheduled for %v", count, deadlines[0])
	}
	for _, at := range deadlines {
		if at.After(r.clock.Now()) {
			advanceFlowTimer(t, r, at)
		}
		if fired := takeRuntime(t, r.timers); !fired.Equal(at) {
			t.Fatalf("timer at %v fired, want %v", fired, at)
		}
		req := r.send()
		if req.Method != "answerChatJoinRequestQuery" || req.Class != sender.Decision {
			t.Errorf("timeout request = %q (%v), want an answer in the Decision class", req.Method, req.Class)
		}
		req.Done(flowResult(telegram.OK, telegram.ReasonNone))
	}
	for range 2 * count {
		db.awaitCommit(t)
	}
	if got := readGuardSessions(t, db.Store); len(got) != 0 {
		t.Fatalf("active rows after expired deadlines: %d", len(got))
	}
	history := readGuardRecentHistory(t, db.Store, now.Add(-time.Second))
	if len(history) != count {
		t.Fatalf("expired sessions closed = %d, want %d", len(history), count)
	}
	for _, row := range history {
		if row.Result != ResultDeclined || row.Reason != ReasonTimeout || row.ClosedAt.Before(now) {
			t.Fatalf("unexpected expired session closure: %+v", row)
		}
	}
}

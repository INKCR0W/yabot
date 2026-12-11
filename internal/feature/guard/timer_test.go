package guard

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/INKCR0W/yabot/internal/platform/dispatch"
	"github.com/INKCR0W/yabot/internal/platform/obs"
	"github.com/INKCR0W/yabot/internal/platform/sender"
	"github.com/INKCR0W/yabot/internal/platform/store"
	"github.com/INKCR0W/yabot/internal/platform/telegram"
	"github.com/INKCR0W/yabot/internal/tenant/chats"
)

type timerLog struct {
	Message   string `json:"msg"`
	Metric    string `json:"metric"`
	Reason    string `json:"reason"`
	Phase     string `json:"phase"`
	ErrorKind string `json:"error_kind"`
	ChatID    int64  `json:"chat_id"`
	UserID    int64  `json:"user_id"`
	Query     string `json:"query"`
	UpdateID  int64  `json:"update_id"`
}

type timerLogs struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *timerLogs) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *timerLogs) reset() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.buf.Reset()
}

// events returns the guard event logs written since the last reset.
func (l *timerLogs) events(t *testing.T) []timerLog {
	t.Helper()
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []timerLog
	for line := range bytes.Lines(l.buf.Bytes()) {
		var entry timerLog
		if err := json.Unmarshal(line, &entry); err != nil {
			t.Fatal(err)
		}
		if entry.Message == "guard event" {
			out = append(out, entry)
		}
	}
	return out
}

type reportLog struct {
	Message string `json:"msg"`
	Code    string `json:"code"`
	Phase   string `json:"phase"`
}

// reports returns the client report logs written since the last reset.
func (l *timerLogs) reports(t *testing.T) []reportLog {
	t.Helper()
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []reportLog
	for line := range bytes.Lines(l.buf.Bytes()) {
		var entry reportLog
		if err := json.Unmarshal(line, &entry); err != nil {
			t.Fatal(err)
		}
		if entry.Message == "guard challenge reported by client" {
			out = append(out, entry)
		}
	}
	return out
}

func newTimerRuntime(t *testing.T, configure func(*Deps)) (*runtimeHarness, *timerLogs) {
	t.Helper()
	logs := new(timerLogs)
	r := newRuntime(t, func(d *Deps, _ *dispatch.Deps) {
		d.Log = slog.New(slog.NewJSONHandler(logs, nil))
		d.Verifiers = guardVerifierRegistry(t, apiVerifier{})
		if configure != nil {
			configure(d)
		}
	})
	return r, logs
}

// presentForTimer brings an application to Presented and returns its expiry.
func presentForTimer(t *testing.T, r *runtimeHarness, k dispatch.Key, update int64, query string) time.Time {
	t.Helper()
	receipt := r.accept(k.A, k.B, update, query)
	r.write().done(nil)
	assertApplicationsAck(t, receipt)
	r.send().Done(flowResult(telegram.OK, telegram.ReasonNone))
	r.write().done(nil)
	var s Session
	r.onShard(k, func(sh *dispatch.Shard) { s = r.g.shards.Get(sh).sessions[k].Session })
	if s.QueryID != query || s.State != StatePresented {
		t.Fatalf("session = %+v, want %q presented", s, query)
	}
	return s.Deadline
}

// waitTimer returns once the scheduler has armed its clock for at, so moving the clock cannot skew it.
func waitTimer(t *testing.T, r *runtimeHarness, at time.Time) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), runtimeWait)
	defer cancel()
	if err := r.clock.WaitForTimer(ctx, at); err != nil {
		t.Fatalf("timer at %v: %v", at, err)
	}
}

func fireTimer(t *testing.T, r *runtimeHarness, k dispatch.Key, at time.Time) {
	t.Helper()
	advanceFlowTimer(t, r, at)
	if fired := takeRuntime(t, r.timers); !fired.Equal(at) {
		t.Fatalf("timer fired for %v, want %v", fired, at)
	}
	r.flush(k)
}

func TestExpiryAfterTheSessionEndsLogsTheApplicationItWasSetFor(t *testing.T) {
	for _, tc := range []struct {
		name string
		end  func(t *testing.T, r *runtimeHarness, view *reconcileView, k dispatch.Key)
	}{
		{"chat_removed", func(t *testing.T, r *runtimeHarness, view *reconcileView, k dispatch.Key) {
			view.set(k.A, chats.Removed)
			r.advance(0)
			r.write().done(nil)
			r.flush(k)
		}},
		{"user_data_deleted", func(t *testing.T, r *runtimeHarness, _ *reconcileView, k dispatch.Key) {
			deleted := make(chan error, 1)
			go func() { deleted <- r.g.DeleteUser(t.Context(), k.B) }()
			r.write().done(nil)
			if err := takeRuntime(t, deleted); err != nil {
				t.Fatal(err)
			}
		}},
		{"superseded", func(t *testing.T, r *runtimeHarness, _ *reconcileView, k dispatch.Key) {
			r.advance(time.Minute)
			presentForTimer(t, r, k, 9, "second")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			view := &reconcileView{states: map[int64]chats.ChatState{apiChat: chats.Active}}
			r, logs := newTimerRuntime(t, func(d *Deps) { d.Chats = view })
			k := keyOf(apiChat, apiUser)
			deadline := presentForTimer(t, r, k, 3, "first")
			waitTimer(t, r, deadline)
			tc.end(t, r, view, k)
			logs.reset()

			fireTimer(t, r, k, deadline)
			assertNoRuntimeEffects(t, r)
			want := []timerLog{{Message: "guard event", Metric: "yabot_guard_stale_event_total",
				ChatID: apiChat, UserID: apiUser, Query: obs.QueryTag("first"), UpdateID: 3}}
			if got := logs.events(t); !reflect.DeepEqual(got, want) {
				t.Fatalf("logs = %+v, want %+v", got, want)
			}
		})
	}
}

func TestExpiryWaitsForAHeldSessionAndKeepsItsBackoffAcrossFailedWrites(t *testing.T) {
	r, logs := newTimerRuntime(t, nil)
	k := keyOf(apiChat, apiUser)
	deadline := presentForTimer(t, r, k, 4, "held")
	r.onShard(k, func(sh *dispatch.Shard) { sh.Hold(k) })
	fireTimer(t, r, k, deadline)
	assertNoRuntimeEffects(t, r)
	logs.reset()

	r.onShard(k, func(sh *dispatch.Shard) { sh.Release(k) })
	r.write().done(store.ErrAborted)
	r.flush(k)
	r.advance(100 * time.Millisecond)
	r.write().done(store.ErrAborted)
	r.flush(k)
	r.advance(100 * time.Millisecond)
	r.flush(k)
	assertNoRuntimeEffects(t, r)
	r.advance(100 * time.Millisecond)
	r.write().done(nil)
	answer := r.send()
	if answer.Method != answerMethod || answer.ChatID != apiChat {
		t.Fatalf("timeout request = %s to %d, want the answer", answer.Method, answer.ChatID)
	}
	failed := timerLog{Message: "guard event", Reason: "write_failed", Phase: "commit", ErrorKind: "aborted",
		ChatID: apiChat, UserID: apiUser, Query: obs.QueryTag("held"), UpdateID: 4}
	if got, want := logs.events(t), []timerLog{failed, failed}; !reflect.DeepEqual(got, want) {
		t.Fatalf("logs = %+v, want %+v", got, want)
	}
	answer.Done(flowResult(telegram.OK, telegram.ReasonNone))
	r.write().done(nil)
	r.flush(k)
	if got := r.metrics.GetOrCreateCounter(`yabot_guard_closed_total{result="declined"}`).Get(); got != 1 {
		t.Fatalf("declined closures = %d, want one", got)
	}
}

func TestExpiryQueuedAtShutdownIsAbortedWithTheApplicationLogged(t *testing.T) {
	r, logs := newTimerRuntime(t, nil)
	k := keyOf(apiChat, apiUser)
	deadline := presentForTimer(t, r, k, 5, "stopping")
	r.onShard(k, func(sh *dispatch.Shard) { sh.Hold(k) })
	fireTimer(t, r, k, deadline)
	logs.reset()

	ctx, cancel := context.WithTimeout(t.Context(), runtimeWait)
	defer cancel()
	if err := r.dispatcher.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	assertNoRuntimeEffects(t, r)
	want := []timerLog{{Message: "guard event", Reason: "shutdown",
		ChatID: apiChat, UserID: apiUser, Query: obs.QueryTag("stopping"), UpdateID: 5}}
	if got := logs.events(t); !reflect.DeepEqual(got, want) {
		t.Fatalf("logs = %+v, want %+v", got, want)
	}
}

func TestResentDecisionResultsLogTheApplication(t *testing.T) {
	r, logs := newTimerRuntime(t, nil)
	k := keyOf(apiChat, apiUser)
	presentForTimer(t, r, k, 6, apiQuery)
	report := r.startGuardRequest("report", apiQuery, apiReportBody)
	r.write().done(nil)
	assertGuardJSON(t, takeRuntime(t, report), http.StatusOK, `{"result":"declined"}`)
	passDisplayDelay(t, r)
	logs.reset()

	r.send().Done(syntheticDelivery(sender.ErrBusy))
	r.flush(k)
	busy := timerLog{Message: "guard event", Metric: "yabot_guard_answer_result_total", Reason: "busy",
		ChatID: apiChat, UserID: apiUser, Query: obs.QueryTag(apiQuery), UpdateID: 6}
	if got, want := logs.events(t), []timerLog{busy}; !reflect.DeepEqual(got, want) {
		t.Fatalf("logs after the delayed answer = %+v, want %+v", got, want)
	}
	logs.reset()

	fireTimer(t, r, k, r.clock.Now().Add(decisionRetryDelay))
	again := r.send()
	if again.Method != answerMethod {
		t.Fatalf("retry = %s, want the answer again", again.Method)
	}
	again.Done(syntheticDelivery(sender.ErrBusy))
	r.flush(k)
	if got, want := logs.events(t), []timerLog{busy}; !reflect.DeepEqual(got, want) {
		t.Fatalf("logs after the retried answer = %+v, want %+v", got, want)
	}
}

func TestResentPrivateDecisionResultsLogTheApplication(t *testing.T) {
	logs := new(timerLogs)
	p := newPrivateRuntime(t, func(d *Deps) {
		d.Log = slog.New(slog.NewJSONHandler(logs, nil))
		d.Blacklisted = func(int64, int64) bool { return true }
	})
	k := keyOf(apiChat, apiUser)
	receipt := p.apply(apiUser, 7, time.Second, "")
	p.db.awaitCommit(t)
	assertApplicationsAck(t, receipt)
	var query string
	p.onShard(k, func(sh *dispatch.Shard) { query = p.g.shards.Get(sh).sessions[k].QueryID })
	p.send().Done(syntheticDelivery(sender.ErrBusy))
	p.flush(k)
	logs.reset()

	fireTimer(t, p.runtimeHarness, k, p.clock.Now().Add(decisionRetryDelay))
	again := p.send()
	if again.Method != declineMethod {
		t.Fatalf("retry = %s, want the decline again", again.Method)
	}
	again.Done(syntheticDelivery(sender.ErrBusy))
	p.flush(k)
	want := []timerLog{{Message: "guard event", Metric: "yabot_guard_answer_result_total", Reason: "busy",
		ChatID: apiChat, UserID: apiUser, Query: obs.QueryTag(query), UpdateID: 7}}
	if got := logs.events(t); !reflect.DeepEqual(got, want) {
		t.Fatalf("logs = %+v, want %+v", got, want)
	}
}

type retainedTasks struct{ tasks []dispatch.Task }

func (s *retainedTasks) At(_ time.Time, _ dispatch.Key, t dispatch.Task) {
	s.tasks = append(s.tasks, t)
}

// BenchmarkPendingExpiry measures what one armed expiry keeps until it fires.
func BenchmarkPendingExpiry(b *testing.B) {
	now := time.Unix(1_800_000_000, 0)
	s := Session{Chat: apiChat, User: apiUser, QueryID: apiQuery, State: StatePresented, ReqDate: now.Unix(),
		UpdateID: 1, RecvAt: now, PresentBy: now.Add(8 * time.Second), Deadline: now.Add(5 * time.Minute), Seq: 2}
	tasks := &retainedTasks{tasks: make([]dispatch.Task, 0, b.N)}
	g := &Guard{deps: Deps{Scheduler: tasks}}
	work := &eventWork{source: s, event: event{Kind: eventP0Result, QueryID: s.QueryID, Seq: 1}}
	effects := []effect{scheduleExpiry(s)}
	k := keyOf(s.Chat, s.User)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		g.executeEffects(nil, k, work, effects, false)
	}
}

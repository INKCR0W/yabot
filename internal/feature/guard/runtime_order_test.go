package guard

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/INKCR0W/yabot/internal/platform/dispatch"
	"github.com/INKCR0W/yabot/internal/platform/sender"
	"github.com/INKCR0W/yabot/internal/platform/store"
	"github.com/INKCR0W/yabot/internal/platform/telegram"
	"github.com/go-telegram/bot/models"
)

func TestRuntimeApplicationMissesPresentByWhileWaitingInMailbox(t *testing.T) {
	db := newGuardTestStore(t)
	r := newRuntime(t, nil)
	k := keyOf(-45, 100)
	receivedAt := r.clock.Now()
	first := r.accept(k.A, k.B, 1, "first")
	commitFlowWrite(t, db, r.write())
	assertApplicationsAck(t, first)
	r.send().Done(flowResult(telegram.OK, telegram.ReasonNone))
	presented := r.write()

	second := r.accept(k.A, k.B, 3, "second")
	r.flush(k)
	r.advance(8*time.Second + time.Millisecond)
	commitFlowWrite(t, db, presented)
	r.flush(k)
	commitFlowWrite(t, db, r.write())
	assertNoRuntimeEffects(t, r)
	assertApplicationsAck(t, second)

	if got := r.metrics.GetOrCreateCounter(`yabot_guard_missed_total{reason="present_by"}`).Get(); got != 1 {
		t.Fatalf("present_by misses = %d, want one", got)
	}
	if got := r.metrics.GetOrCreateCounter(`yabot_guard_closed_total{result="missed"}`).Get(); got != 1 {
		t.Fatalf("missed closures = %d, want one", got)
	}
	if got := readGuardSessions(t, db); len(got) != 1 || got[0].QueryID != "first" || got[0].State != StatePresented {
		t.Fatalf("sessions after the missed application = %+v, want the first application still presented", got)
	}
	if got := readGuardRecentHistory(t, db, receivedAt.Add(-time.Second)); len(got) != 1 || got[0].Result != ResultMissed || got[0].Order.ID != 3 {
		t.Fatalf("history after the missed application = %+v, want its record only", got)
	}

	// The replay is still within the Telegram window, so the watermark must reject it.
	replay := r.router.Accept(&models.Update{ID: 3, ChatJoinRequest: &models.ChatJoinRequest{
		Chat: models.Chat{ID: k.A}, From: models.User{ID: k.B}, QueryID: "second", Date: int(receivedAt.Unix()),
	}}, r.clock.Now())
	r.flush(k)
	assertNoRuntimeEffects(t, r)
	assertApplicationsAck(t, replay)
	if got := r.metrics.GetOrCreateCounter(`yabot_dispatch_stale_updates_total{route="chat_join_request"}`).Get(); got != 1 {
		t.Fatalf("stale applications after replaying the missed application = %d, want one", got)
	}
}

func TestRuntimeReplaysTransientInternalWriteAheadOfMailbox(t *testing.T) {
	r := newRuntime(t, nil)
	k := keyOf(-40, 100)
	receipt := r.accept(k.A, k.B, 1, "first")
	r.write().done(nil)
	if err := receipt.Wait(runtimeWait); err != nil {
		t.Fatal(err)
	}
	r.send().Done(sender.Result{Outcome: telegram.Outcome{Class: telegram.OK}})
	presented := r.write()
	second := r.accept(k.A, k.B, 2, "second")
	r.flush(k)
	presented.done(store.ErrAborted)
	r.flush(k)
	if got := r.metrics.GetOrCreateGauge("yabot_scheduler_pending", nil).Get(); got != 0 || len(r.writes) != 0 {
		t.Fatalf("effect or mailbox advanced before replay: scheduler=%v, writes=%d", got, len(r.writes))
	}
	r.advance(100 * time.Millisecond)
	r.write().done(nil)
	replacement := r.write()
	if got := r.metrics.GetOrCreateGauge("yabot_scheduler_pending", nil).Get(); got != 1 {
		t.Fatalf("replacement ran before the replay scheduled expiry: pending timers=%v", got)
	}
	replacement.done(nil)
	if err := second.Wait(runtimeWait); err != nil {
		t.Fatal(err)
	}
	r.send().Done(sender.Result{Dropped: sender.Shutdown})
}

func TestRuntimeAbandonsThirdOpErrorAndClosesEvenIfHistoryFails(t *testing.T) {
	r := newRuntime(t, func(d *Deps, _ *dispatch.Deps) { d.MaxActiveTotal = 1 })
	k := keyOf(-41, 100)
	receipt := r.accept(k.A, k.B, 1, "first")
	r.write().done(nil)
	if err := receipt.Wait(runtimeWait); err != nil {
		t.Fatal(err)
	}
	r.send().Done(sender.Result{Outcome: telegram.Outcome{Class: telegram.Done, Reason: telegram.RequestMissing}})
	opError := &store.OpError{Err: errors.New("injected op failure")}
	for _, err := range []error{opError, store.ErrAborted, opError} {
		r.write().done(err)
		r.flush(k)
		if got := r.metrics.GetOrCreateGauge("yabot_guard_sessions_active", nil).Get(); got != 1 {
			t.Fatalf("session abandoned before three op errors: active=%v", got)
		}
		r.advance(5 * time.Second)
	}
	r.write().done(opError)
	history := r.write()
	if got := r.metrics.GetOrCreateGauge("yabot_guard_sessions_active", nil).Get(); got != 0 {
		t.Fatalf("abandoned session still active: %v", got)
	}
	history.done(store.ErrAborted)
	r.flush(k)
	if got := r.metrics.GetOrCreateCounter(`yabot_guard_closed_total{result="error"}`).Get(); got != 1 {
		t.Fatalf("closed outcomes after best-effort failure = %d", got)
	}
	second := r.accept(k.A, k.B+1, 2, "second")
	r.write().done(nil)
	if err := second.Wait(runtimeWait); err != nil {
		t.Fatal(err)
	}
	r.send().Done(sender.Result{Dropped: sender.Shutdown})
}

func TestRuntimeSynthesizesDeliveryFailuresThroughMailbox(t *testing.T) {
	for _, tc := range []struct {
		name   string
		err    error
		reason string
		closes bool
	}{
		{"busy", sender.ErrBusy, "busy", true},
		{"window_missed", sender.ErrWouldMiss, "expired", true},
		{"closed", sender.ErrClosed, "shutdown", false},
		{"invalid_request", sender.ErrInvalidRequest, "fatal", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRuntime(t, nil)
			r.sender.failNext(tc.err)
			receipt := r.accept(-42, 100, 1, "first")
			r.write().done(nil)
			if err := receipt.Wait(runtimeWait); err != nil {
				t.Fatal(err)
			}
			if tc.closes {
				r.write().done(nil)
			}
			r.flush(keyOf(-42, 100))
			if got := r.metrics.GetOrCreateCounter(metricLabel("yabot_guard_p0_result_total", "reason", tc.reason)).Get(); got != 1 {
				t.Fatalf("synthetic delivery %q count = %d", tc.reason, got)
			}
			if len(r.writes) != 0 || len(r.sends) != 0 {
				t.Fatalf("unexpected work after synthetic result: writes=%d sends=%d", len(r.writes), len(r.sends))
			}
		})
	}
}

func TestRuntimeSyntheticDeliveryFollowsQueuedApplication(t *testing.T) {
	r := newRuntime(t, nil)
	k := keyOf(-43, 100)
	first := r.accept(k.A, k.B, 1, "first")
	write := r.write()
	second := r.accept(k.A, k.B, 2, "second")
	r.flush(k)
	r.sender.failNext(sender.ErrBusy)
	write.done(nil)
	if err := first.Wait(runtimeWait); err != nil {
		t.Fatal(err)
	}
	r.write().done(nil)
	if err := second.Wait(runtimeWait); err != nil {
		t.Fatalf("queued application did not run ahead of the synthetic result: %v", err)
	}
	r.send().Done(sender.Result{Dropped: sender.Shutdown})
	r.flush(k)
	if superseded, stale := r.metrics.GetOrCreateCounter(`yabot_guard_closed_total{result="superseded"}`).Get(),
		r.metrics.GetOrCreateCounter("yabot_guard_stale_event_total").Get(); superseded != 1 || stale != 1 {
		t.Fatalf("closed as superseded=%d, stale events=%d", superseded, stale)
	}
}

func TestRuntimeMailboxReevaluatesOrderAndIgnoresOldDeliveryAndTimer(t *testing.T) {
	r := newRuntime(t, nil)
	k := keyOf(-44, 100)
	first := r.accept(k.A, k.B, 10, "first")
	r.write().done(nil)
	if err := first.Wait(runtimeWait); err != nil {
		t.Fatal(err)
	}
	p0 := r.send()
	p0.Done(sender.Result{Outcome: telegram.Outcome{Class: telegram.OK}})
	r.write().done(nil)
	r.flush(k)
	deadline := r.clock.Now().Add(5 * time.Minute)
	ctx, cancel := context.WithTimeout(t.Context(), runtimeWait)
	defer cancel()
	if err := r.clock.WaitForTimer(ctx, deadline); err != nil {
		t.Fatal(err)
	}
	r.onShard(k, func(sh *dispatch.Shard) {
		s := r.g.shards.Get(sh).sessions[k].Session
		sh.DeferInternal(k, r.g.item(&eventWork{source: s, event: event{Kind: eventReport, QueryID: s.QueryID, Attempt: 1}}))
	})
	r.write().done(nil)
	passDisplayDelay(t, r)
	oldAnswer := r.send()
	waitTimer(t, r, deadline)
	r.advance(deadline.Add(-time.Second).Sub(r.clock.Now()))
	second := r.accept(k.A, k.B, 30, "second")
	proposal := r.write()
	older := r.accept(k.A, k.B, 20, "older")
	r.flush(k)
	oldAnswer.Done(sender.Result{Outcome: telegram.Outcome{Class: telegram.Permission}})
	r.flush(k)
	r.advance(time.Second)
	if fired := takeRuntime(t, r.timers); !fired.Equal(deadline) {
		t.Fatalf("timer fired for %v, want %v", fired, deadline)
	}
	if len(r.writes) != 0 || len(r.sends) != 0 || len(r.reports) != 0 {
		t.Fatal("mailbox caused side effects before commit")
	}
	proposal.done(nil)
	for _, receipt := range []dispatch.Receipt{second, older} {
		if err := receipt.Wait(runtimeWait); err != nil {
			t.Fatal(err)
		}
	}
	next := r.send()
	if next.Method != p0Method {
		t.Fatalf("new application sent %s, want P0", next.Method)
	}
	next.Done(sender.Result{Dropped: sender.Shutdown})
	r.flush(k)
	updates := r.metrics.GetOrCreateCounter(`yabot_dispatch_stale_updates_total{route="chat_join_request"}`).Get()
	events := r.metrics.GetOrCreateCounter("yabot_guard_stale_event_total").Get()
	if updates != 1 || events != 2 || len(r.writes) != 0 || len(r.reports) != 0 {
		t.Fatalf("stale updates=%d, stale events=%d, writes=%d, reports=%d", updates, events, len(r.writes), len(r.reports))
	}
}

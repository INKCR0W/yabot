package guard

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/INKCR0W/yabot/internal/platform/dispatch"
	"github.com/INKCR0W/yabot/internal/platform/i18n"
	"github.com/INKCR0W/yabot/internal/platform/janitor"
	"github.com/INKCR0W/yabot/internal/platform/sender"
	"github.com/INKCR0W/yabot/internal/platform/store"
	"github.com/INKCR0W/yabot/internal/platform/telegram"
	"github.com/INKCR0W/yabot/internal/verifier"
)

type privacyRuntimeStore struct {
	*store.Store
	hold atomic.Bool
	done chan func()
}

func (s *privacyRuntimeStore) Write(op store.Op, done func(error)) error {
	if !s.hold.Swap(false) {
		return s.Store.Write(op, done)
	}
	return s.Store.Write(op, func(err error) { s.done <- func() { done(err) } })
}

func newPrivacyRuntime(t *testing.T, configure func(*Deps, *dispatch.Deps)) (*runtimeHarness, *privacyRuntimeStore) {
	t.Helper()
	db := &privacyRuntimeStore{Store: newGuardTestStore(t), done: make(chan func(), 1)}
	r := newRuntime(t, func(d *Deps, sh *dispatch.Deps) {
		d.Store = db
		d.Verifiers = guardVerifierRegistry(t, apiVerifier{})
		if configure != nil {
			configure(d, sh)
		}
	})
	return r, db
}

func privacyApply(t *testing.T, r *runtimeHarness, id int64, query string) sender.Request {
	t.Helper()
	assertApplicationsAck(t, r.accept(apiChat, apiUser, id, query))
	out := r.send()
	if out.Method != p0Method {
		out.Done(runtimeShutdownResult())
		t.Fatalf("new application sent %s, want presentation", out.Method)
	}
	return out
}

func privacyDelete(t *testing.T, r *runtimeHarness) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), runtimeWait)
	defer cancel()
	if err := r.g.DeleteUser(ctx, apiUser); err != nil {
		t.Fatal(err)
	}
}

func assertPrivacyErased(t *testing.T, r *runtimeHarness, db *store.Store, query string) {
	t.Helper()
	assertGuardError(t, r.guardRoundTrip("open", query, r.clock.Now(), "{}"), http.StatusNotFound, "not_found")
	for _, sql := range []string{privacySessionKeys, privacyHistoryKeys} {
		if got := guardPrivacyKeys(t, db.Read(), sql); len(got) != 0 {
			t.Errorf("rows after deletion for %q = %v", sql, got)
		}
	}
	k := keyOf(apiChat, apiUser)
	r.onShard(k, func(sh *dispatch.Shard) {
		local := r.g.shards.Get(sh)
		if len(local.byChat[k.A]) != 0 || sh.Busy(k) {
			t.Error("deleted application remains indexed or held")
		}
	})
	if got := r.metrics.GetOrCreateGauge("yabot_guard_sessions_active", nil).Get(); got != 0 {
		t.Errorf("active sessions after deletion = %v", got)
	}
	quota := &r.g.quota
	quota.mu.Lock()
	total, chat := quota.total, quota.chats[k.A]
	quota.mu.Unlock()
	if total != 0 || chat != 0 {
		t.Errorf("remaining session quota after deletion = %d total, %d in chat", total, chat)
	}
}

func TestPrivacyDeletesLiveSessionsAndSettlesWaiters(t *testing.T) {
	for _, state := range []State{StatePresenting, StatePresented, StateVerifying, StateDeciding} {
		t.Run(string(state), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				entered, unblock := make(chan struct{}), make(chan struct{})
				release := sync.OnceFunc(func() { close(unblock) })
				defer release()
				r, db := newPrivacyRuntime(t, func(d *Deps, sh *dispatch.Deps) {
					sh.TicketsPerShard = 2
					d.MaxActivePerChat, d.MaxActiveTotal = 1, 1
					d.Verifiers = guardVerifierRegistry(t, apiVerifier{check: func(ctx context.Context, _ verifier.CheckInput) (verifier.Outcome, error) {
						close(entered)
						select {
						case <-unblock:
							return verifier.Pass, nil
						case <-ctx.Done():
							return verifier.Retry, ctx.Err()
						}
					}})
				})
				k := keyOf(apiChat, apiUser)
				start := r.clock.Now()
				presentation := privacyApply(t, r, 1, apiQuery)
				var answer sender.Request
				if state != StatePresenting {
					presentation.Done(flowResult(telegram.OK, telegram.ReasonNone))
					synctest.Wait()
					if got := r.guardRoundTrip("open", apiQuery, start, "{}"); got.Code != http.StatusOK {
						t.Fatalf("open presented application = %d %s", got.Code, got.Body.String())
					}
				}
				if state == StateVerifying || state == StateDeciding {
					reply := requestSubmit(r, t.Context(), apiQuery, submitFirst)
					takeRuntime(t, entered)
					if state == StateDeciding {
						release()
						answer = r.send()
						if answer.Method != answerMethod {
							t.Fatalf("approved application sent %s", answer.Method)
						}
					}
					privacyDelete(t, r)
					assertGuardError(t, takeRuntime(t, reply), http.StatusNotFound, "not_found")
				} else {
					privacyDelete(t, r)
				}
				assertPrivacyErased(t, r, db.Store, apiQuery)

				r.advance(time.Millisecond)
				fresh := privacyApply(t, r, 2, "fresh")
				release()
				switch state {
				case StatePresenting:
					presentation.Done(flowResult(telegram.OK, telegram.ReasonNone))
				case StateDeciding:
					answer.Done(flowResult(telegram.OK, telegram.ReasonNone))
					advanceFlowTimer(t, r, start.Add(approvalWait))
					takeRuntime(t, r.timers)
				}
				if state != StatePresenting {
					advanceFlowTimer(t, r, start.Add(5*time.Minute))
					takeRuntime(t, r.timers)
				}
				fresh.Done(runtimeShutdownResult())
				synctest.Wait()
				r.flush(k)
				if rows := readGuardSessions(t, db.Store); len(rows) != 1 || rows[0].QueryID != "fresh" || rows[0].State != StatePresenting {
					t.Fatalf("sessions after stale async results = %+v", rows)
				}
				if rows := readGuardRecentHistory(t, db.Store, start); len(rows) != 0 {
					t.Fatalf("history after stale async results = %+v", rows)
				}
				assertFlowEmpty(t, r.sends)
				assertSubmitTicketsReturned(t, r, 2)
			})
		})
	}
}

func TestPrivacyDeleteUserBeforeVerificationReturnsOnlyGlobalQuota(t *testing.T) {
	const otherChat, verifyingUser = apiChat - 1, apiUser + 1
	r, _ := newPrivacyRuntime(t, func(d *Deps, _ *dispatch.Deps) {
		d.MaxActivePerChat, d.MaxActiveTotal = 1, 2
		d.Blacklisted = func(chat, user int64) bool { return chat == apiChat && user == apiUser }
	})
	patchRuntimeSettings(t, r, apiChat, "raid_policy", `"ignore"`)
	openPrivacySession(t, r, apiChat, verifyingUser, 1, "verifying")
	assertApplicationsAck(t, r.accept(apiChat, apiUser, 2, apiQuery))
	decision := r.send()
	decision.Done(runtimeShutdownResult())
	if decision.Method != answerMethod {
		t.Fatalf("blacklisted application sent %q, want %q", decision.Method, answerMethod)
	}
	r.flush(keyOf(apiChat, apiUser))

	privacyDelete(t, r)
	assertPrivacyOpen(t, r, apiChat, apiUser, apiQuery, http.StatusNotFound)
	assertPrivacyOpen(t, r, apiChat, verifyingUser, "verifying", http.StatusOK)
	summary, ok := r.g.Summary(t.Context(), apiChat, i18n.En)
	if !ok || !slices.Contains(summary.Lines, "Applicants in verification (1)") {
		t.Fatalf("summary after deletion = (%+v, %t), want one applicant in verification", summary, ok)
	}

	const newUser = apiUser + 2
	assertApplicationsAck(t, r.accept(apiChat, newUser, 3, "same-chat"))
	r.flush(keyOf(apiChat, newUser))
	assertFlowEmpty(t, r.sends)
	assertApplicationsAck(t, r.accept(otherChat, newUser, 4, "other-chat"))
	presentation := r.send()
	presentation.Done(runtimeShutdownResult())
	if presentation.Method != p0Method || presentation.ChatID != otherChat {
		t.Fatalf("new application sent %q to chat %d, want %q to chat %d", presentation.Method, presentation.ChatID, p0Method, otherChat)
	}
}

func TestPrivacyDeletesPendingWritesAndDiscardsTheirEffects(t *testing.T) {
	for _, name := range []string{"create", "transition", "reserve from presenting", "close", "supersede"} {
		t.Run(name, func(t *testing.T) {
			r, db := newPrivacyRuntime(t, func(d *Deps, _ *dispatch.Deps) {
				d.MaxActivePerChat, d.MaxActiveTotal = 2, 2
			})
			k := keyOf(apiChat, apiUser)
			var presentation sender.Request
			if name != "create" {
				presentation = privacyApply(t, r, 1, apiQuery)
			}
			var ack dispatch.Receipt
			db.hold.Store(true)
			switch name {
			case "create":
				ack = r.accept(apiChat, apiUser, 1, apiQuery)
			case "transition":
				presentation.Done(flowResult(telegram.OK, telegram.ReasonNone))
			case "reserve from presenting":
				reply := r.startGuardRequest("submit", apiQuery, submitFirst)
				late := takeRuntime(t, db.done)
				privacyDelete(t, r)
				assertGuardError(t, takeRuntime(t, reply), http.StatusNotFound, "not_found")
				late()
			case "close":
				presentation.Done(flowResult(telegram.Done, telegram.RequestMissing))
			case "supersede":
				ack = r.accept(apiChat, apiUser, 2, "replacement")
			}
			if name != "reserve from presenting" {
				late := takeRuntime(t, db.done)
				queued := r.accept(apiChat, apiUser, 3, "queued")
				r.flush(k)
				privacyDelete(t, r)
				if name == "create" || name == "supersede" {
					assertApplicationsAck(t, ack)
				}
				assertApplicationsAck(t, queued)
				late()
			}
			if name == "reserve from presenting" || name == "supersede" {
				presentation.Done(flowResult(telegram.OK, telegram.ReasonNone))
			}
			r.flush(k)
			assertPrivacyErased(t, r, db.Store, apiQuery)
			assertFlowEmpty(t, r.sends)
			assertNoDuplicateApplicationAck(t, r)
			privacyApply(t, r, 4, "fresh").Done(runtimeShutdownResult())
		})
	}
}

func TestPrivacyDeletesApplicationWaitingForReplay(t *testing.T) {
	r, db := newPrivacyRuntime(t, nil)
	k := keyOf(apiChat, apiUser)
	p0 := privacyApply(t, r, 1, apiQuery)
	execGuardSQL(t, db.Store, `CREATE TRIGGER fail_guard_transition BEFORE UPDATE ON guard_sessions
		BEGIN SELECT RAISE(FAIL, 'cannot transition session'); END`)
	db.hold.Store(true)
	p0.Done(flowResult(telegram.OK, telegram.ReasonNone))
	takeRuntime(t, db.done)()
	r.onShard(k, func(sh *dispatch.Shard) {
		if !sh.Busy(k) {
			t.Error("failed transition did not schedule replay")
		}
	})
	queued := r.accept(apiChat, apiUser, 2, "queued")
	r.flush(k)
	privacyDelete(t, r)
	assertApplicationsAck(t, queued)
	execGuardSQL(t, db.Store, `DROP TRIGGER fail_guard_transition`)
	r.advance(100 * time.Millisecond)
	assertPrivacyErased(t, r, db.Store, apiQuery)
	assertFlowEmpty(t, r.sends)
	privacyApply(t, r, 3, "fresh").Done(runtimeShutdownResult())
}

func pausePrivacyCutoff(d *Deps) (arm func(), captured <-chan time.Time, release func()) {
	var next atomic.Bool
	now := d.Now
	cutoff, resume := make(chan time.Time, 1), make(chan struct{})
	d.Now = func() time.Time {
		at := now()
		if next.Swap(false) {
			cutoff <- at
			<-resume
		}
		return at
	}
	return func() { next.Store(true) }, cutoff, sync.OnceFunc(func() { close(resume) })
}

func TestPrivacyKeepsNewerReplacementAndItsHold(t *testing.T) {
	var arm, resume func()
	var captured <-chan time.Time
	r, db := newPrivacyRuntime(t, func(d *Deps, _ *dispatch.Deps) {
		arm, captured, resume = pausePrivacyCutoff(d)
	})
	defer resume()
	k := keyOf(apiChat, apiUser)
	old := privacyApply(t, r, 1, apiQuery)
	arm()
	done := make(chan error, 1)
	ctx, cancel := context.WithTimeout(t.Context(), runtimeWait)
	defer cancel()
	go func() { done <- r.g.DeleteUser(ctx, apiUser) }()
	cutoff := takeRuntime(t, captured)
	r.advance(time.Millisecond)
	db.hold.Store(true)
	newer := r.accept(apiChat, apiUser, 2, "newer")
	commit := takeRuntime(t, db.done)
	resume()
	if err := takeRuntime(t, done); err != nil {
		t.Fatal(err)
	}
	if got := readGuardSessions(t, db.Store); len(got) != 1 || got[0].QueryID != "newer" || !got[0].RecvAt.After(cutoff) {
		t.Fatalf("sessions after deletion = %+v", got)
	}
	if got := readGuardRecentHistory(t, db.Store, cutoff.Add(-time.Second)); len(got) != 0 {
		t.Fatalf("old replacement history survived: %+v", got)
	}
	r.onShard(k, func(sh *dispatch.Shard) {
		if !sh.Busy(k) {
			t.Error("newer replacement lost its hold")
		}
	})
	old.Done(flowResult(telegram.OK, telegram.ReasonNone))
	commit()
	assertApplicationsAck(t, newer)
	fresh := r.send()
	if fresh.Method != p0Method {
		t.Errorf("replacement sent %q, want presentation", fresh.Method)
	}
	fresh.Done(runtimeShutdownResult())
	r.flush(k)
	assertFlowEmpty(t, r.sends)
}

func TestPrivacyCutoffCoversItsWholeMillisecond(t *testing.T) {
	var arm, resume func()
	var captured <-chan time.Time
	r, db := newPrivacyRuntime(t, func(d *Deps, _ *dispatch.Deps) {
		arm, captured, resume = pausePrivacyCutoff(d)
	})
	defer resume()
	arm()
	done := make(chan error, 1)
	ctx, cancel := context.WithTimeout(t.Context(), runtimeWait)
	defer cancel()
	go func() { done <- r.g.DeleteUser(ctx, apiUser) }()
	takeRuntime(t, captured)
	r.advance(time.Microsecond)
	p0 := privacyApply(t, r, 1, apiQuery)
	resume()
	if err := takeRuntime(t, done); err != nil {
		t.Fatal(err)
	}
	p0.Done(flowResult(telegram.OK, telegram.ReasonNone))
	r.flush(keyOf(apiChat, apiUser))
	assertPrivacyErased(t, r, db.Store, apiQuery)
}

func TestPrivacyClearsCooldownFromNewerRecentEntry(t *testing.T) {
	var arm, resume func()
	var captured <-chan time.Time
	r, db := newPrivacyRuntime(t, func(d *Deps, _ *dispatch.Deps) {
		arm, captured, resume = pausePrivacyCutoff(d)
		d.Verifiers = guardVerifierRegistry(t, apiVerifier{check: func(context.Context, verifier.CheckInput) (verifier.Outcome, error) {
			return verifier.Fail, nil
		}})
	})
	defer resume()
	k := keyOf(apiChat, apiUser)
	p0 := privacyApply(t, r, 1, apiQuery)
	p0.Done(flowResult(telegram.OK, telegram.ReasonNone))
	submit := requestSubmit(r, t.Context(), apiQuery, submitFirst)
	passDisplayDelay(t, r)
	answer := r.send()

	arm()
	done := make(chan error, 1)
	ctx, cancel := context.WithTimeout(t.Context(), runtimeWait)
	defer cancel()
	go func() { done <- r.g.DeleteUser(ctx, apiUser) }()
	takeRuntime(t, captured)
	r.advance(time.Millisecond)
	// The decline completes after the cutoff, so its time alone does not tell that the application is being erased.
	db.hold.Store(true)
	answer.Done(flowResult(telegram.OK, telegram.ReasonNone))
	takeRuntime(t, db.done)()
	r.flush(k)
	assertGuardJSON(t, takeRuntime(t, submit), http.StatusOK, `{"result":"declined"}`)
	assertApplicationsAck(t, r.accept(apiChat, apiUser, 2, "cooldown"))
	bounced := r.send()
	if bounced.Method != answerMethod {
		t.Fatalf("cooldown received %q, want answer", bounced.Method)
	}
	db.hold.Store(true)
	bounced.Done(flowResult(telegram.OK, telegram.ReasonNone))
	takeRuntime(t, db.done)()
	r.flush(k)
	resume()
	if err := takeRuntime(t, done); err != nil {
		t.Fatal(err)
	}
	assertGuardError(t, r.guardRoundTrip("open", apiQuery, r.clock.Now(), "{}"), http.StatusNotFound, "not_found")
	if got := r.guardRoundTrip("open", "cooldown", r.clock.Now(), "{}"); got.Code != http.StatusOK {
		t.Fatalf("newer closed result was erased: %d %s", got.Code, got.Body.String())
	}
	privacyApply(t, r, 3, "fresh").Done(runtimeShutdownResult())
}

type privacyHistoryTask struct {
	name  string
	every time.Duration
	sweep func(context.Context) (int, error)
}

func (j *privacyHistoryTask) Register(name string, every time.Duration, sweep func(context.Context) (int, error)) {
	j.name, j.every, j.sweep = name, every, sweep
}

func TestPrivacyJanitorSweepsExpiredHistory(t *testing.T) {
	var task privacyHistoryTask
	r, db := newPrivacyRuntime(t, func(d *Deps, _ *dispatch.Deps) {
		d.Janitor, d.HistoryRetention = &task, 2*time.Hour
	})
	if task.name != "guard_history" || task.every != time.Hour || task.sweep == nil {
		t.Fatalf("unexpected history task registration: %s, %v", task.name, task.every)
	}
	r.advance(time.Hour)
	cutoff := r.clock.Now().Add(-2 * time.Hour)
	session := Session{Chat: apiChat, User: apiUser, State: StatePresenting, RecvAt: cutoff.Add(-time.Hour), PresentBy: cutoff}
	for _, closedAt := range []time.Time{cutoff.Add(-time.Millisecond), cutoff, cutoff.Add(time.Millisecond)} {
		writeGuardOp(t, db.Store, closeOp(session, ResultExpired, closedAt))
	}
	writeGuardOp(t, db.Store, upsertOp(session))
	ctx, cancel := context.WithTimeout(t.Context(), runtimeWait)
	defer cancel()
	var total int
	for {
		n, err := task.sweep(ctx)
		total += n
		if !errors.Is(err, janitor.ErrBacklog) {
			if err != nil {
				t.Fatal(err)
			}
			break
		}
	}
	rows := readGuardRecentHistory(t, db.Store, cutoff.Add(-time.Second))
	if total != 1 || len(rows) != 2 || !rows[0].ClosedAt.Equal(cutoff) || !rows[1].ClosedAt.Equal(cutoff.Add(time.Millisecond)) {
		t.Fatalf("sweep deleted %d rows and retained %+v", total, rows)
	}
	if got := readGuardSessions(t, db.Store); len(got) != 1 {
		t.Fatalf("sessions after sweep = %+v", got)
	}
}

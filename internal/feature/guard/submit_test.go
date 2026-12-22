package guard

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/INKCR0W/yabot/internal/platform/dispatch"
	"github.com/INKCR0W/yabot/internal/platform/sender"
	"github.com/INKCR0W/yabot/internal/platform/store"
	"github.com/INKCR0W/yabot/internal/platform/telegram"
	"github.com/INKCR0W/yabot/internal/tenant/chats"
	"github.com/INKCR0W/yabot/internal/verifier"
)

const (
	submitQuery   = "submit-query"
	submitPayload = `{ "token" : "opaque" }`
	submitFirst   = `{"attempt":1,"payload":` + submitPayload + `}`
)

func newSubmitRuntime(t *testing.T, check func(context.Context, verifier.CheckInput) (verifier.Outcome, error)) *runtimeHarness {
	t.Helper()
	return newRuntime(t, func(d *Deps, sh *dispatch.Deps) {
		d.Verifiers = guardVerifierRegistry(t, apiVerifier{check: check})
		sh.TicketsPerShard = 8
	})
}

func prepareSubmit(t *testing.T, r *runtimeHarness, query string, updateID int64, presented bool) sender.Request {
	t.Helper()
	receipt := r.accept(apiChat, apiUser, updateID, query)
	r.write().done(nil)
	assertApplicationsAck(t, receipt)
	p0 := r.send()
	if p0.Method != p0Method {
		t.Fatalf("new application sent %q, want presentation", p0.Method)
	}
	if presented {
		p0.Done(sender.Result{Outcome: telegram.Outcome{Class: telegram.OK}})
		r.write().done(nil)
		r.flush(keyOf(apiChat, apiUser))
	}
	return p0
}

func requestSubmit(r *runtimeHarness, ctx context.Context, query, body string) <-chan *httptest.ResponseRecorder {
	return queuedGuardRequest(r, ctx, "submit", query, body)
}

func queuedGuardRequest(r *runtimeHarness, ctx context.Context, endpoint, query, body string) <-chan *httptest.ResponseRecorder {
	replies := make(chan *httptest.ResponseRecorder, 1)
	authDate := r.clock.Now()
	go func() { replies <- r.guardRequest(ctx, endpoint, query, authDate, body) }()
	return replies
}

func assertSubmitPending(t *testing.T, replies <-chan *httptest.ResponseRecorder) {
	t.Helper()
	synctest.Wait()
	select {
	case reply := <-replies:
		t.Fatalf("submit replied before settlement: %d %s", reply.Code, reply.Body.String())
	default:
	}
}

func assertSubmitTicketsReturned(t *testing.T, r *runtimeHarness, tickets int) {
	t.Helper()
	r.onShard(keyOf(apiChat, apiUser), func(sh *dispatch.Shard) {
		var acquired []dispatch.Ticket
		for range tickets {
			ticket, ok := sh.Admit()
			if !ok {
				t.Errorf("available tickets = %d, want %d", len(acquired), tickets)
				break
			}
			acquired = append(acquired, ticket)
		}
		for _, ticket := range acquired {
			ticket.Cancel()
		}
	})
	for _, op := range []string{"cancel", "complete"} {
		if got := r.metrics.GetOrCreateCounter(metricLabel("yabot_dispatch_ticket_late_total", "op", op)).Get(); got != 0 {
			t.Errorf("duplicate ticket operations %s = %d", op, got)
		}
	}
}

func TestSubmitAllowsOneCheckAndRejectsInflightReport(t *testing.T) {
	entered := make(chan verifier.CheckInput, 2)
	release := make(chan struct{}, 1)
	var checks atomic.Int32
	r := newSubmitRuntime(t, func(ctx context.Context, in verifier.CheckInput) (verifier.Outcome, error) {
		checks.Add(1)
		entered <- in
		select {
		case <-release:
			return verifier.Retry, nil
		case <-ctx.Done():
			return verifier.Retry, ctx.Err()
		}
	})
	defer close(release)
	prepareSubmit(t, r, submitQuery, 1, true)
	now := r.clock.Now()
	assertGuardError(t, r.guardRequest(t.Context(), "submit", submitQuery, now, `{"attempt":2,"payload":{}}`),
		http.StatusConflict, "conflict")

	first := requestSubmit(r, t.Context(), submitQuery, submitFirst)
	in := takeRuntime(t, entered)
	if in.ChatID != apiChat || in.UserID != apiUser || in.QueryID != submitQuery || in.Seq == 0 ||
		!in.ReceivedAt.Equal(now) || string(in.Payload) != submitPayload {
		t.Fatalf("check received %+v, payload %s", in, in.Payload)
	}
	second := requestSubmit(r, t.Context(), submitQuery, submitFirst)
	assertGuardError(t, takeRuntime(t, second), http.StatusConflict, "conflict")
	assertGuardError(t, r.guardRequest(t.Context(), "report", submitQuery, now, `{"attempt":1,"code":"110100","phase":"challenge"}`),
		http.StatusConflict, "conflict")
	if got := checks.Load(); got != 1 {
		t.Fatalf("checks = %d, want one", got)
	}
	release <- struct{}{}
	r.write().done(nil)
	assertGuardJSON(t, takeRuntime(t, first), http.StatusOK, `{"result":"retry","attempt":2}`)
	assertSubmitTicketsReturned(t, r, 8)
}

func TestSubmitCheckSurvivesFirstOpenCommit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		entered, release := make(chan struct{}), make(chan struct{}, 1)
		r := newSubmitRuntime(t, func(ctx context.Context, _ verifier.CheckInput) (verifier.Outcome, error) {
			close(entered)
			select {
			case <-release:
				return verifier.Retry, nil
			case <-ctx.Done():
				return verifier.Retry, ctx.Err()
			}
		})
		defer close(release)
		prepareSubmit(t, r, submitQuery, 1, true)
		submit := requestSubmit(r, t.Context(), submitQuery, submitFirst)
		takeRuntime(t, entered)

		open := r.startGuardRequest("open", submitQuery, "{}")
		written := r.write()
		synctest.Wait()
		assertFlowEmpty(t, open)
		written.done(nil)
		assertGuardJSON(t, takeRuntime(t, open), http.StatusOK,
			openJSON(StateVerifying, "null", "", 300, 1, 3, guardTestChallengeJSON))
		assertSubmitPending(t, submit)

		release <- struct{}{}
		r.write().done(nil)
		assertGuardJSON(t, takeRuntime(t, submit), http.StatusOK, `{"result":"retry","attempt":2}`)
		assertSubmitTicketsReturned(t, r, 8)
	})
}

func TestSubmitClientDisconnectKeepsCheckAlive(t *testing.T) {
	entered := make(chan context.Context, 1)
	release := make(chan struct{}, 1)
	reports := make(chan bool, 1)
	r := newRuntime(t, func(d *Deps, sh *dispatch.Deps) {
		d.Verifiers = guardVerifierRegistry(t, apiVerifier{check: func(ctx context.Context, _ verifier.CheckInput) (verifier.Outcome, error) {
			entered <- ctx
			select {
			case <-ctx.Done():
				return verifier.Retry, ctx.Err()
			case <-release:
				return verifier.Pass, nil
			}
		}})
		d.VerifierResult = func(_ string, ok bool) { reports <- ok }
		sh.TicketsPerShard = 8
	})
	defer close(release)
	prepareSubmit(t, r, submitQuery, 1, true)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	first := requestSubmit(r, ctx, submitQuery, submitFirst)
	checkCtx := takeRuntime(t, entered)
	cancel()
	takeRuntime(t, first)
	if err := checkCtx.Err(); err != nil {
		t.Fatalf("client disconnect canceled check: %v", err)
	}
	release <- struct{}{}
	if !takeRuntime(t, reports) {
		t.Error("passed check was reported as a service failure")
	}
	r.write().done(nil)
	answer := r.send()
	if answer.Method != answerMethod {
		t.Fatalf("completed check sent %q, want answer", answer.Method)
	}
	answer.Done(sender.Result{Outcome: telegram.Outcome{Class: telegram.OK}})
	r.write().done(nil)
	r.flush(keyOf(apiChat, apiUser))
	assertGuardJSON(t, r.guardRequest(t.Context(), "submit", submitQuery, r.clock.Now(), submitFirst),
		http.StatusOK, `{"result":"approved"}`)
	assertSubmitTicketsReturned(t, r, 8)
}

func TestSubmitClientDisconnectBeforeReserveStillChecks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var checks atomic.Int32
		r := newSubmitRuntime(t, func(ctx context.Context, _ verifier.CheckInput) (verifier.Outcome, error) {
			checks.Add(1)
			if err := ctx.Err(); err != nil {
				return verifier.Retry, err
			}
			return verifier.Pass, nil
		})
		prepareSubmit(t, r, submitQuery, 1, true)
		open := r.startGuardRequest("open", submitQuery, "{}")
		opened := r.write()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		submit := requestSubmit(r, ctx, submitQuery, submitFirst)
		assertSubmitPending(t, submit)
		cancel()
		takeRuntime(t, submit)
		if got := checks.Load(); got != 0 {
			t.Fatalf("checks before the pending open settled = %d, want none", got)
		}

		opened.done(nil)
		takeRuntime(t, open)
		r.write().done(nil)
		answer := r.send()
		if answer.Method != answerMethod {
			t.Fatalf("completed check sent %q, want answer", answer.Method)
		}
		answer.Done(sender.Result{Outcome: telegram.Outcome{Class: telegram.OK}})
		r.write().done(nil)
		r.flush(keyOf(apiChat, apiUser))
		assertGuardJSON(t, r.guardRequest(t.Context(), "submit", submitQuery, r.clock.Now(), submitFirst),
			http.StatusOK, `{"result":"approved"}`)
		if got := checks.Load(); got != 1 {
			t.Errorf("checks = %d, want one", got)
		}
		assertSubmitTicketsReturned(t, r, 8)
	})
}

func TestSubmitCheckFailuresReturnRetryAndReleaseTicket(t *testing.T) {
	for _, tc := range []struct {
		name  string
		check func(context.Context, verifier.CheckInput) (verifier.Outcome, error)
	}{
		{"panic", func(context.Context, verifier.CheckInput) (verifier.Outcome, error) { panic("injected check panic") }},
		{"error", func(context.Context, verifier.CheckInput) (verifier.Outcome, error) {
			return verifier.Pass, errors.New("injected check error")
		}},
		{"zero_outcome", func(context.Context, verifier.CheckInput) (verifier.Outcome, error) { return 0, nil }},
		{"invalid_outcome", func(context.Context, verifier.CheckInput) (verifier.Outcome, error) { return 255, nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newSubmitRuntime(t, tc.check)
			prepareSubmit(t, r, submitQuery, 1, true)
			first := requestSubmit(r, t.Context(), submitQuery, submitFirst)
			r.write().done(nil)
			assertGuardJSON(t, takeRuntime(t, first), http.StatusOK, `{"result":"retry","attempt":2}`)
			assertSubmitTicketsReturned(t, r, 8)
		})
	}
}

func TestSubmitReportsVerifierResultBeforeCommit(t *testing.T) {
	type observation struct {
		kind string
		ok   bool
	}
	healthy := []observation{{kind: "test", ok: true}}
	unhealthy := []observation{{kind: "test", ok: false}}
	for _, tc := range []struct {
		name        string
		outcome     verifier.Outcome
		err         error
		timeout     bool
		noCallback  bool
		panicReport bool
		want        []observation
		result      string
	}{
		{name: "error", outcome: verifier.Pass, err: errors.New("injected service error"), want: unhealthy, result: "retry"},
		{name: "service timeout", err: context.DeadlineExceeded, want: unhealthy, result: "retry"},
		{name: "timeout", timeout: true, want: unhealthy, result: "retry"},
		{name: "pass", outcome: verifier.Pass, want: healthy, result: "approved"},
		{name: "retry", outcome: verifier.Retry, result: "retry"},
		{name: "fail", outcome: verifier.Fail, result: "declined"},
		{name: "invalid", outcome: 255, result: "retry"},
		{name: "nil callback", outcome: verifier.Pass, noCallback: true, result: "approved"},
		{name: "callback panic", outcome: verifier.Pass, panicReport: true, want: healthy, result: "approved"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				checked := make(chan struct{})
				reports := make(chan observation, 2)
				r := newRuntime(t, func(d *Deps, _ *dispatch.Deps) {
					d.Verifiers = guardVerifierRegistry(t, apiVerifier{check: func(ctx context.Context, _ verifier.CheckInput) (verifier.Outcome, error) {
						defer close(checked)
						if tc.timeout {
							<-ctx.Done()
							return verifier.Retry, ctx.Err()
						}
						return tc.outcome, tc.err
					}})
					if !tc.noCallback {
						d.VerifierResult = func(kind string, ok bool) {
							reports <- observation{kind: kind, ok: ok}
							if tc.panicReport {
								panic("injected callback panic")
							}
						}
					}
				})
				prepareSubmit(t, r, submitQuery, 1, true)
				reply := requestSubmit(r, t.Context(), submitQuery, submitFirst)
				select {
				case <-checked:
				case <-time.After(checkTimeout + runtimeWait):
					t.Fatal("check did not return")
				}
				write := r.write()
				for _, want := range tc.want {
					select {
					case got := <-reports:
						if got != want {
							t.Errorf("verifier result = %+v, want %+v", got, want)
						}
					default:
						t.Error("missing verifier result before commit")
					}
				}
				write.done(nil)
				body := `{"result":"` + tc.result + `"}`
				if tc.result == "retry" {
					body = `{"result":"retry","attempt":2}`
				} else {
					if tc.outcome == verifier.Fail {
						passDisplayDelay(t, r)
					}
					r.send().Done(sender.Result{Outcome: telegram.Outcome{Class: telegram.OK}})
					r.write().done(nil)
				}
				assertGuardJSON(t, takeRuntime(t, reply), http.StatusOK, body)
				synctest.Wait()
				assertFlowEmpty(t, reports)
				panics := r.metrics.GetOrCreateCounter(`yabot_guard_events_total{reason="check_panic"}`).Get()
				if got := panics > 0; got != tc.panicReport {
					t.Errorf("reported callback panic = %t, want %t", got, tc.panicReport)
				}
			})
		})
	}
}

func TestSubmitLastAttemptUsesTheFailurePolicyForTheCheckResult(t *testing.T) {
	for _, tc := range []struct {
		name    string
		outcome verifier.Outcome
		err     error
		result  string
	}{
		{"fail", verifier.Fail, nil, "declined"},
		{"retry", verifier.Retry, nil, "declined"},
		{"service_error", verifier.Pass, errors.New("injected service error"), "queued"},
		{"invalid_outcome", 0, nil, "queued"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newSubmitRuntime(t, func(context.Context, verifier.CheckInput) (verifier.Outcome, error) {
				return tc.outcome, tc.err
			})
			patchRuntimeSettings(t, r, apiChat, "max_attempts", "1")
			patchRuntimeSettings(t, r, apiChat, "on_client_fail", `"queue"`)
			prepareSubmit(t, r, submitQuery, 1, true)
			first := requestSubmit(r, t.Context(), submitQuery, submitFirst)
			r.write().done(nil)
			assertGuardJSON(t, takeRuntime(t, first), http.StatusOK, `{"result":"`+tc.result+`"}`)
			passDisplayDelay(t, r)
			answer := r.send()
			if answer.Method != answerMethod {
				t.Fatalf("completed check sent %q, want answer", answer.Method)
			}
			answer.Done(runtimeShutdownResult())
			assertSubmitTicketsReturned(t, r, 8)
		})
	}
}

func TestSubmitLastCheckFinishingAtOrAfterDeadline(t *testing.T) {
	for _, tc := range []struct {
		name   string
		lateBy time.Duration
		panics bool
	}{
		{"retry_at_deadline", 0, false},
		{"retry_after_deadline", time.Millisecond, false},
		{"panic_at_deadline", 0, true},
		{"panic_after_deadline", time.Millisecond, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := newGuardTestStore(t)
			entered := make(chan struct{})
			release := make(chan struct{}, 1)
			defer close(release)
			r := newSubmitRuntime(t, func(context.Context, verifier.CheckInput) (verifier.Outcome, error) {
				close(entered)
				<-release
				if tc.panics {
					panic("injected check panic")
				}
				return verifier.Retry, nil
			})
			patchRuntimeSettings(t, r, apiChat, "max_attempts", "1")
			patchRuntimeSettings(t, r, apiChat, "on_fail", `"decline"`)
			patchRuntimeSettings(t, r, apiChat, "on_client_fail", `"decline"`)
			patchRuntimeSettings(t, r, apiChat, "on_timeout", `"queue"`)
			prepareSubmit(t, r, submitQuery, 1, true)
			deadline := r.clock.Now().Add(5 * time.Minute)
			waitTimer(t, r, deadline)
			r.clock.Advance(5*time.Minute - time.Second)
			reply := requestSubmit(r, t.Context(), submitQuery, submitFirst)
			takeRuntime(t, entered)
			fireTimer(t, r, keyOf(apiChat, apiUser), deadline)
			r.clock.Advance(tc.lateBy)
			release <- struct{}{}
			commitFlowWrite(t, db, r.write())
			assertGuardJSON(t, takeRuntime(t, reply), http.StatusOK, `{"result":"queued"}`)
			rows := readGuardSessions(t, db)
			if len(rows) != 1 || rows[0].Decision != DecisionQueue || rows[0].Reason != ReasonTimeout {
				t.Fatalf("stored sessions = %+v, want queue for timeout", rows)
			}
			assertSubmitTicketsReturned(t, r, 8)
		})
	}
}

func TestSubmitCheckDeadlineReturnsRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		elapsed := make(chan time.Duration, 1)
		r := newSubmitRuntime(t, func(ctx context.Context, _ verifier.CheckInput) (verifier.Outcome, error) {
			start := time.Now()
			<-ctx.Done()
			elapsed <- time.Since(start)
			return verifier.Retry, ctx.Err()
		})
		prepareSubmit(t, r, submitQuery, 1, true)
		first := requestSubmit(r, t.Context(), submitQuery, submitFirst)
		select {
		case got := <-elapsed:
			if got != 8*time.Second {
				t.Fatalf("check deadline elapsed after %v, want 8 seconds", got)
			}
		case <-time.After(9 * time.Second):
			t.Fatal("check did not time out")
		}
		r.write().done(nil)
		assertGuardJSON(t, takeRuntime(t, first), http.StatusOK, `{"result":"retry","attempt":2}`)
		assertSubmitTicketsReturned(t, r, 8)
	})
}

func TestSubmitPassWithNilErrorAtCheckDeadlineApproves(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		expired := make(chan struct{})
		r := newSubmitRuntime(t, func(ctx context.Context, _ verifier.CheckInput) (verifier.Outcome, error) {
			<-ctx.Done()
			close(expired)
			return verifier.Pass, nil
		})
		prepareSubmit(t, r, submitQuery, 1, true)
		first := requestSubmit(r, t.Context(), submitQuery, submitFirst)
		select {
		case <-expired:
		case <-time.After(9 * time.Second):
			t.Fatal("check did not reach its deadline")
		}
		r.write().done(nil)
		r.send().Done(sender.Result{Outcome: telegram.Outcome{Class: telegram.OK}})
		r.write().done(nil)
		assertGuardJSON(t, takeRuntime(t, first), http.StatusOK, `{"result":"approved"}`)
		assertSubmitTicketsReturned(t, r, 8)
	})
}

func TestSubmitWithoutTicketReturnsBusyForAnyLiveState(t *testing.T) {
	r := newRuntime(t, func(_ *Deps, sh *dispatch.Deps) { sh.TicketsPerShard = 1 })
	k := keyOf(apiChat, apiUser)
	var held dispatch.Ticket
	r.onShard(k, func(sh *dispatch.Shard) {
		var ok bool
		held, ok = sh.Admit()
		if !ok {
			t.Error("failed to occupy the only ticket")
		}
	})
	t.Cleanup(held.Cancel)
	for _, state := range []State{StatePresenting, StatePresented, StateVerifying, StateDeciding} {
		t.Run(string(state), func(t *testing.T) {
			s := guardAPISession(r, state)
			if state == StateDeciding {
				s.Decision = DecisionApprove
			}
			seedGuardAPISession(r, s)
			assertGuardError(t, r.guardRoundTrip("submit", apiQuery, r.clock.Now(), `{"attempt":2,"payload":{}}`),
				http.StatusServiceUnavailable, "busy")
		})
	}
	assertNoRuntimeEffects(t, r)
}

func TestSubmitReserveCanRunAfterHandlerTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var checks atomic.Int32
		r := newSubmitRuntime(t, func(context.Context, verifier.CheckInput) (verifier.Outcome, error) {
			checks.Add(1)
			return verifier.Retry, nil
		})
		prepareSubmit(t, r, submitQuery, 1, true)
		key := keyOf(apiChat, apiUser)
		r.onShard(key, func(sh *dispatch.Shard) { sh.Hold(key) })
		start := time.Now()
		first := requestSubmit(r, t.Context(), submitQuery, submitFirst)
		select {
		case reply := <-first:
			if elapsed := time.Since(start); elapsed != 13*time.Second {
				t.Fatalf("handler replied after %v, want 13 seconds", elapsed)
			}
			assertGuardError(t, reply, http.StatusServiceUnavailable, "busy")
		case <-time.After(14 * time.Second):
			t.Fatal("handler did not time out")
		}
		if got := checks.Load(); got != 0 {
			t.Fatalf("checks while Reserve was held = %d", got)
		}
		r.onShard(key, func(sh *dispatch.Shard) { sh.Release(key) })
		r.write().done(nil)
		r.flush(key)
		if got := checks.Load(); got != 1 {
			t.Fatalf("checks after handler timeout = %d, want one", got)
		}
		assertSubmitTicketsReturned(t, r, 8)
	})
}

func TestSubmitPresentingReserveFailureKeepsPresentationValid(t *testing.T) {
	for _, tc := range []struct {
		name    string
		tickets int
		commit  bool
	}{
		{"no_check_ticket", 1, false},
		{"no_write_ticket", 2, false},
		{"commit_failed", 8, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var checks atomic.Int32
				r := newRuntime(t, func(d *Deps, sh *dispatch.Deps) {
					d.Verifiers = guardVerifierRegistry(t, apiVerifier{check: func(context.Context, verifier.CheckInput) (verifier.Outcome, error) {
						checks.Add(1)
						return verifier.Retry, nil
					}})
					sh.TicketsPerShard = tc.tickets
				})
				p0 := prepareSubmit(t, r, submitQuery, 1, false)
				first := requestSubmit(r, t.Context(), submitQuery, submitFirst)
				if tc.commit {
					presentation := r.write()
					assertSubmitPending(t, first)
					presentation.done(store.ErrAborted)
				}
				assertGuardError(t, takeRuntime(t, first), http.StatusServiceUnavailable, "busy")
				if got := checks.Load(); got != 0 {
					t.Fatalf("denied Reserve made %d checks", got)
				}
				p0.Done(sender.Result{Outcome: telegram.Outcome{Class: telegram.OK}})
				r.write().done(nil)
				r.flush(keyOf(apiChat, apiUser))
				second := requestSubmit(r, t.Context(), submitQuery, submitFirst)
				r.write().done(nil)
				assertGuardJSON(t, takeRuntime(t, second), http.StatusOK, `{"result":"retry","attempt":2}`)
				if got := checks.Load(); got != 1 {
					t.Fatalf("successful Reserve made %d checks, want one", got)
				}
				assertSubmitTicketsReturned(t, r, tc.tickets)
			})
		})
	}
}

func TestSubmitPassWaitsForCommitAndAnswer(t *testing.T) {
	for _, early := range []bool{true, false} {
		name := "timer_first"
		if early {
			name = "answer_first"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := newSubmitRuntime(t, func(context.Context, verifier.CheckInput) (verifier.Outcome, error) {
					return verifier.Pass, nil
				})
				prepareSubmit(t, r, submitQuery, 1, true)
				first := requestSubmit(r, t.Context(), submitQuery, submitFirst)
				decision := r.write()
				assertSubmitPending(t, first)
				assertNoRuntimeEffects(t, r)
				decision.done(nil)
				answer := r.send()
				synctest.Wait()
				wantAt := r.clock.Now().Add(3 * time.Second)
				r.advance(3*time.Second - time.Nanosecond)
				assertSubmitPending(t, first)
				answer.Done(sender.Result{Outcome: telegram.Outcome{Class: telegram.OK}})
				closure := r.write()
				assertSubmitPending(t, first)
				if !early {
					r.advance(time.Nanosecond)
					assertGuardJSON(t, takeRuntime(t, first), http.StatusOK, `{"result":"processing"}`)
				}
				closure.done(nil)
				if early {
					assertGuardJSON(t, takeRuntime(t, first), http.StatusOK, `{"result":"approved"}`)
					r.advance(time.Nanosecond)
				}
				if got := takeRuntime(t, r.timers); !got.Equal(wantAt) {
					t.Fatalf("approval timer fired for %v, want %v", got, wantAt)
				}
				r.flush(keyOf(apiChat, apiUser))
				assertGuardJSON(t, r.guardRequest(t.Context(), "submit", submitQuery, r.clock.Now(), submitFirst),
					http.StatusOK, `{"result":"approved"}`)
				assertSubmitTicketsReturned(t, r, 8)
			})
		})
	}
}

func TestSubmitOldApprovalTimerChecksQueryAndReservationSequence(t *testing.T) {
	for _, sameQuery := range []bool{true, false} {
		name := "different_query"
		if sameQuery {
			name = "same_query_different_sequence"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := newSubmitRuntime(t, func(context.Context, verifier.CheckInput) (verifier.Outcome, error) {
					return verifier.Pass, nil
				})
				prepareSubmit(t, r, submitQuery, 1, true)
				first := requestSubmit(r, t.Context(), submitQuery, submitFirst)
				r.write().done(nil)
				oldAnswer := r.send()
				synctest.Wait()
				oldTimer := r.clock.Now().Add(3 * time.Second)
				r.advance(time.Second)
				nextQuery := "replacement"
				var p0 sender.Request
				if sameQuery {
					prepareSubmit(t, r, nextQuery, 2, false).Done(runtimeShutdownResult())
					nextQuery = submitQuery
					p0 = prepareSubmit(t, r, nextQuery, 3, false)
				} else {
					p0 = prepareSubmit(t, r, nextQuery, 2, true)
				}
				assertGuardJSON(t, takeRuntime(t, first), http.StatusOK, `{"result":"expired"}`)
				oldAnswer.Done(runtimeShutdownResult())
				second := requestSubmit(r, t.Context(), nextQuery, submitFirst)
				if sameQuery {
					r.write().done(nil)
					p0.Done(runtimeShutdownResult())
				}
				r.write().done(nil)
				answer := r.send()
				synctest.Wait()
				r.advance(2 * time.Second)
				if got := takeRuntime(t, r.timers); !got.Equal(oldTimer) {
					t.Fatalf("old timer fired for %v, want %v", got, oldTimer)
				}
				assertSubmitPending(t, second)
				answer.Done(sender.Result{Outcome: telegram.Outcome{Class: telegram.OK}})
				r.write().done(nil)
				assertGuardJSON(t, takeRuntime(t, second), http.StatusOK, `{"result":"approved"}`)
				assertSubmitTicketsReturned(t, r, 8)
			})
		})
	}
}

func TestSubmitDuringRecoveredExpiry(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"committed", nil},
		{"aborted", store.ErrAborted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var checks atomic.Int32
				trace := &recoverObservedScheduler{deadlines: make(chan time.Time, 1)}
				r := newRuntime(t, func(d *Deps, sh *dispatch.Deps) {
					d.Scheduler = trace
					sh.TicketsPerShard = 8
					d.Verifiers = guardVerifierRegistry(t, apiVerifier{check: func(context.Context, verifier.CheckInput) (verifier.Outcome, error) {
						checks.Add(1)
						return verifier.Retry, nil
					}})
				})
				trace.taskScheduler = runtimeScheduler{r.scheduler, r.timers}
				s := guardAPISession(r, StatePresented)
				s.Deadline = r.clock.Now().Add(-time.Second)
				k := keyOf(s.Chat, s.User)
				r.onShard(k, func(sh *dispatch.Shard) { r.g.restoreSession(sh, k, s) })
				at := takeRuntime(t, trace.deadlines)
				reply := requestSubmit(r, t.Context(), s.QueryID, apiSubmitBody)
				write := r.write()
				assertSubmitPending(t, reply)
				assertFlowEmpty(t, r.sends)
				write.done(tc.err)
				if checks.Load() != 0 {
					t.Fatal("overdue submission reached the verifier")
				}
				if tc.err != nil {
					assertGuardError(t, takeRuntime(t, reply), http.StatusServiceUnavailable, "busy")
					assertNoRuntimeEffects(t, r)
					assertSubmitTicketsReturned(t, r, 8)
					fireTimer(t, r, k, at)
					r.write().done(nil)
				} else {
					assertGuardJSON(t, takeRuntime(t, reply), http.StatusOK, `{"result":"declined"}`)
					fireTimer(t, r, k, at)
				}
				answer := r.send()
				if answer.Method != answerMethod {
					t.Fatalf("unexpected request %s", answer.Method)
				}
				answer.Done(flowResult(telegram.OK, telegram.ReasonNone))
				r.write().done(nil)
				synctest.Wait()
				assertNoRuntimeEffects(t, r)
				assertSubmitTicketsReturned(t, r, 8)
			})
		})
	}
}

func TestSubmitCheckReplayAcrossDeadline(t *testing.T) {
	for _, tc := range []struct {
		name        string
		maxAttempts string
		err         error
		timeout     string
		reason      Reason
		cooldown    bool
	}{
		{"attempts_exhausted", "1", nil, `"queue"`, ReasonAttemptsExhausted, true},
		{"verifier_error", "1", errors.New("check unavailable"), `"decline"`, ReasonVerifierError, false},
		{"attempts_remaining", "2", nil, `"decline"`, ReasonTimeout, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				db := newGuardTestStore(t)
				r := newSubmitRuntime(t, func(context.Context, verifier.CheckInput) (verifier.Outcome, error) {
					return verifier.Retry, tc.err
				})
				patchRuntimeSettings(t, r, apiChat, "max_attempts", tc.maxAttempts)
				patchRuntimeSettings(t, r, apiChat, "on_timeout", tc.timeout)
				prepareSubmit(t, r, submitQuery, 1, true)
				deadline := r.clock.Now().Add(5 * time.Minute)
				waitTimer(t, r, deadline)
				r.clock.Advance(5*time.Minute - time.Second)
				reply := requestSubmit(r, t.Context(), submitQuery, submitFirst)
				r.write().done(store.ErrAborted)
				assertSubmitPending(t, reply)
				r.advance(2 * time.Second)
				if at := takeRuntime(t, r.timers); !at.Equal(deadline) {
					t.Fatalf("expiry fired for %v, want %v", at, deadline)
				}
				commitFlowWrite(t, db, r.write())
				assertGuardJSON(t, takeRuntime(t, reply), http.StatusOK, `{"result":"declined"}`)
				rows := readGuardSessions(t, db)
				if len(rows) != 1 || rows[0].Decision != DecisionDecline || rows[0].Reason != tc.reason ||
					!rows[0].DecidingSince.Equal(r.clock.Now()) {
					t.Errorf("replayed decision = %+v, want decline for %s at %v", rows, tc.reason, r.clock.Now())
				}
				passDisplayDelay(t, r)
				r.send().Done(flowResult(telegram.OK, telegram.ReasonNone))
				commitFlowWrite(t, db, r.write())
				synctest.Wait()
				recent, ok := recoveredRecent(t, r, Session{Chat: apiChat, User: apiUser}, r.clock.Now())
				if !ok || recent.Result != ResultDeclined || !recent.DeclinedAt.IsZero() != tc.cooldown {
					t.Fatalf("result = %s, declined at %v, want cooldown=%t", recent.Result, recent.DeclinedAt, tc.cooldown)
				}
				assertNoRuntimeEffects(t, r)
			})
		})
	}
}

func TestSubmitCheckWriteReplayKeepsInflightUntilCommit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var checks atomic.Int32
		r := newSubmitRuntime(t, func(context.Context, verifier.CheckInput) (verifier.Outcome, error) {
			checks.Add(1)
			return verifier.Retry, nil
		})
		prepareSubmit(t, r, submitQuery, 1, true)
		first := requestSubmit(r, t.Context(), submitQuery, submitFirst)
		r.write().done(store.ErrAborted)
		key := keyOf(apiChat, apiUser)
		r.onShard(key, func(sh *dispatch.Shard) {
			s := r.g.shards.Get(sh).sessions[key]
			if !s.Inflight || s.State != StateVerifying || s.Attempts != 0 {
				t.Errorf("session changed before retry commit: state=%s inflight=%v attempts=%d", s.State, s.Inflight, s.Attempts)
			}
		})
		assertSubmitPending(t, first)
		second := requestSubmit(r, t.Context(), submitQuery, submitFirst)
		assertSubmitPending(t, second)
		r.advance(100 * time.Millisecond)
		replayed := r.write()
		assertSubmitPending(t, first)
		replayed.done(nil)
		assertGuardJSON(t, takeRuntime(t, first), http.StatusOK, `{"result":"retry","attempt":2}`)
		assertGuardError(t, takeRuntime(t, second), http.StatusConflict, "conflict")
		if got := checks.Load(); got != 1 {
			t.Fatalf("checks = %d, want one", got)
		}
		assertSubmitTicketsReturned(t, r, 8)
	})
}

func TestSubmitPassSurvivesTransientWriteFailure(t *testing.T) {
	for _, queueFull := range []bool{true, false} {
		name := "commit_aborted"
		if queueFull {
			name = "queue_full"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				db := newGuardTestStore(t)
				r := newSubmitRuntime(t, func(context.Context, verifier.CheckInput) (verifier.Outcome, error) {
					return verifier.Pass, nil
				})
				prepareSubmit(t, r, submitQuery, 1, true)
				if queueFull {
					r.store.failNext(store.ErrBusy)
				}
				submit := requestSubmit(r, t.Context(), submitQuery, submitFirst)
				if !queueFull {
					r.write().done(store.ErrAborted)
				}
				assertSubmitPending(t, submit)
				assertNoRuntimeEffects(t, r)

				r.advance(100 * time.Millisecond)
				replayed := r.write()
				// The wait for the answer starts at the commit, so an uncommitted approval never reports "processing".
				r.advance(approvalWait)
				assertSubmitPending(t, submit)
				assertFlowEmpty(t, r.sends)
				commitFlowWrite(t, db, replayed)
				answer := r.send()
				if got := readGuardSessions(t, db); len(got) != 1 || got[0].QueryID != submitQuery ||
					got[0].State != StateDeciding || got[0].Decision != DecisionApprove || got[0].Reason != ReasonVerified {
					t.Fatalf("sessions before delivery = %+v, want the saved approval", got)
				}
				assertFlowRequest(t, answer, answerMethod, sender.Decision, apiChat, time.Time{},
					map[string][]string{"chat_join_request_query_id": {submitQuery}, "result": {"approve"}})
				assertSubmitPending(t, submit)
				answer.Done(sender.Result{Outcome: telegram.Outcome{Class: telegram.OK}})
				r.write().done(nil)
				assertGuardJSON(t, takeRuntime(t, submit), http.StatusOK, `{"result":"approved"}`)
				assertSubmitTicketsReturned(t, r, 8)
			})
		})
	}
}

func TestSubmitAbandonedCheckWriteSettlesError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newSubmitRuntime(t, func(context.Context, verifier.CheckInput) (verifier.Outcome, error) {
			return verifier.Pass, nil
		})
		prepareSubmit(t, r, submitQuery, 1, true)
		first := requestSubmit(r, t.Context(), submitQuery, submitFirst)
		opErr := &store.OpError{Err: errors.New("injected check write failure")}
		for i, err := range []error{opErr, store.ErrAborted, opErr} {
			r.write().done(err)
			r.flush(keyOf(apiChat, apiUser))
			assertSubmitPending(t, first)
			r.advance(100 * time.Millisecond << i)
		}
		r.write().done(opErr)
		r.write().done(store.ErrAborted)
		assertGuardJSON(t, takeRuntime(t, first), http.StatusOK, `{"result":"error"}`)
		r.flush(keyOf(apiChat, apiUser))
		assertNoRuntimeEffects(t, r)
		assertSubmitTicketsReturned(t, r, 8)
	})
}

func TestSubmitClosingOrSupersedingSettlesWhileCheckIsStillRunning(t *testing.T) {
	for _, superseded := range []bool{true, false} {
		name := "chat_closed"
		if superseded {
			name = "superseded"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				entered, release := make(chan struct{}), make(chan struct{}, 1)
				r := newSubmitRuntime(t, func(ctx context.Context, _ verifier.CheckInput) (verifier.Outcome, error) {
					close(entered)
					select {
					case <-release:
						return verifier.Pass, nil
					case <-ctx.Done():
						return verifier.Retry, ctx.Err()
					}
				})
				defer close(release)
				prepareSubmit(t, r, submitQuery, 1, true)
				first := requestSubmit(r, t.Context(), submitQuery, submitFirst)
				takeRuntime(t, entered)
				key := keyOf(apiChat, apiUser)
				if superseded {
					prepareSubmit(t, r, "replacement", 2, false).Done(runtimeShutdownResult())
				} else {
					r.onShard(key, func(sh *dispatch.Shard) {
						r.g.deps.Chats = flowChatView(chats.Removed)
						s := r.g.shards.Get(sh).sessions[key].Session
						w := &eventWork{source: s, event: event{Kind: eventChatRemoved}}
						sh.DeferInternal(key, r.g.item(w))
					})
					r.write().done(nil)
				}
				assertGuardJSON(t, takeRuntime(t, first), http.StatusOK, `{"result":"expired"}`)
				release <- struct{}{}
				synctest.Wait()
				assertNoRuntimeEffects(t, r)
				if got := r.metrics.GetOrCreateCounter("yabot_guard_stale_event_total").Get(); got != 1 {
					t.Fatalf("late check results counted as stale = %d, want one", got)
				}
				assertSubmitTicketsReturned(t, r, 8)
			})
		})
	}
}

func TestSubmitBlacklistedDuringCheckIsDeclinedDespiteAPass(t *testing.T) {
	for _, tc := range []struct {
		name         string
		isEventFirst bool
	}{{"event before the pass", true}, {"pass before the event", false}} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				entered, release := make(chan struct{}), make(chan struct{})
				r := newSubmitRuntime(t, func(context.Context, verifier.CheckInput) (verifier.Outcome, error) {
					close(entered)
					<-release
					return verifier.Pass, nil
				})
				prepareSubmit(t, r, submitQuery, 1, true)
				first := requestSubmit(r, t.Context(), submitQuery, submitFirst)
				takeRuntime(t, entered)
				if tc.isEventFirst {
					r.g.DeclineBlacklisted(apiChat, apiUser)
				} else {
					// The check finishes before the shard gets to the event.
					r.onShard(keyOf(apiChat, apiUser), func(*dispatch.Shard) {
						r.g.deps.Blacklisted = func(chatID, userID int64) bool { return chatID == apiChat && userID == apiUser }
					})
					close(release)
				}
				r.write().done(nil)
				answer := r.send()
				// The page learns the result without waiting for Telegram to take the answer.
				assertGuardJSON(t, takeRuntime(t, first), http.StatusOK, `{"result":"declined"}`)
				if tc.isEventFirst {
					close(release)
				} else {
					r.g.DeclineBlacklisted(apiChat, apiUser)
				}
				synctest.Wait()
				answer.Done(flowResult(telegram.OK, telegram.ReasonNone))
				r.write().done(nil)
				synctest.Wait()
				assertNoRuntimeEffects(t, r)
				assertSubmitTicketsReturned(t, r, 8)
			})
		})
	}
}

func TestSubmitShutdownSettlesQueuedReserveAndReturnsTickets(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		entered, release := make(chan struct{}), make(chan struct{}, 1)
		r := newSubmitRuntime(t, func(ctx context.Context, _ verifier.CheckInput) (verifier.Outcome, error) {
			close(entered)
			select {
			case <-release:
				return verifier.Retry, nil
			case <-ctx.Done():
				return verifier.Retry, ctx.Err()
			}
		})
		defer close(release)
		prepareSubmit(t, r, submitQuery, 1, true)
		started := time.Now()
		first := requestSubmit(r, t.Context(), submitQuery, submitFirst)
		takeRuntime(t, entered)
		key := keyOf(apiChat, apiUser)
		r.onShard(key, func(sh *dispatch.Shard) { sh.Hold(key) })
		second := requestSubmit(r, t.Context(), submitQuery, submitFirst)
		open := queuedGuardRequest(r, t.Context(), "open", submitQuery, "{}")
		report := queuedGuardRequest(r, t.Context(), "report", submitQuery, apiReportBody)
		queued := []<-chan *httptest.ResponseRecorder{second, open, report}
		assertSubmitPending(t, first)
		for _, reply := range queued {
			assertSubmitPending(t, reply)
		}
		ctx, cancel := context.WithTimeout(t.Context(), runtimeWait)
		defer cancel()
		stopped := make(chan error, 1)
		go func() { stopped <- r.dispatcher.Stop(ctx) }()
		synctest.Wait()
		if err := r.dispatcher.Submit(key, func(context.Context, *dispatch.Shard) {}); !errors.Is(err, dispatch.ErrClosed) {
			t.Fatalf("stop did not close dispatcher to new requests: %v", err)
		}
		release <- struct{}{}
		if err := takeRuntime(t, stopped); err != nil {
			t.Fatal(err)
		}
		for _, reply := range queued {
			assertGuardError(t, takeRuntime(t, reply), http.StatusServiceUnavailable, "busy")
		}
		if elapsed := time.Since(started); elapsed != 0 {
			t.Fatalf("queued requests settled after %v, want immediate abort", elapsed)
		}
		assertSubmitShutdownTimeout(t, first, started)
		assertGuardError(t, r.guardRequest(t.Context(), "submit", submitQuery, r.clock.Now(), submitFirst),
			http.StatusServiceUnavailable, "busy")
		if got := r.metrics.GetOrCreateGauge(`yabot_dispatch_tickets_inuse{shard="0"}`, nil).Get(); got != 0 {
			t.Fatalf("check tickets left at shutdown: %v", got)
		}
	})
}

func TestSubmitApprovalWaiterTimesOutAfterDispatcherStops(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newSubmitRuntime(t, func(context.Context, verifier.CheckInput) (verifier.Outcome, error) {
			return verifier.Pass, nil
		})
		prepareSubmit(t, r, submitQuery, 1, true)
		started := time.Now()
		first := requestSubmit(r, t.Context(), submitQuery, submitFirst)
		r.write().done(nil)
		r.send().Done(runtimeShutdownResult())
		assertSubmitPending(t, first)
		assertSubmitTicketsReturned(t, r, 8)
		if err := r.dispatcher.Stop(t.Context()); err != nil {
			t.Fatal(err)
		}
		assertSubmitShutdownTimeout(t, first, started)
	})
}

func assertSubmitShutdownTimeout(t *testing.T, replies <-chan *httptest.ResponseRecorder, started time.Time) {
	t.Helper()
	select {
	case reply := <-replies:
		if elapsed := time.Since(started); elapsed != 13*time.Second {
			t.Fatalf("handler replied after %v, want 13 seconds", elapsed)
		}
		assertGuardError(t, reply, http.StatusServiceUnavailable, "busy")
	case <-time.After(14 * time.Second):
		t.Fatal("handler did not time out")
	}
}

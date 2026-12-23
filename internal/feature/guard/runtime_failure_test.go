package guard

import (
	"context"
	"errors"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/INKCR0W/yabot/internal/platform/dispatch"
	"github.com/INKCR0W/yabot/internal/platform/sender"
	"github.com/INKCR0W/yabot/internal/platform/store"
	"github.com/INKCR0W/yabot/internal/platform/telegram"
	"github.com/INKCR0W/yabot/internal/tenant/chats"
)

func TestRuntimeFailedApplicationCanBeRetried(t *testing.T) {
	const chat, user = -109, 70
	const privateQuery = "private-query-in-writer-error"
	op := &store.OpError{Err: errors.New(privateQuery)}
	for _, tc := range []struct {
		name      string
		err       error
		commit    bool
		permanent bool
	}{
		{"submit", store.ErrClosed, false, false},
		{"commit_busy", store.ErrBusy, true, false},
		{"commit_aborted", store.ErrAborted, true, false},
		{"commit_operation_error", op, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRuntime(t, func(d *Deps, _ *dispatch.Deps) {
				d.MaxActiveTotal, d.MaxActivePerChat = 2, 2
				d.Chats = flowChatView(chats.NoRecord)
			})
			k := keyOf(chat, user)
			old := r.accept(chat, user, 10, "original")
			r.write().done(nil)
			assertApplicationsAck(t, old)
			first := r.send()
			takeRuntime(t, r.reports)

			if !tc.commit {
				r.store.failNext(tc.err)
			}
			failed := r.accept(chat, user, 11, privateQuery)
			if tc.commit {
				r.write().done(tc.err)
			}
			got := failed.Wait(runtimeWait)
			if !errors.Is(got, tc.err) || dispatch.IsPermanent(got) != tc.permanent || strings.Contains(got.Error(), privateQuery) {
				t.Fatalf("failure receipt = %v, want classified redacted error", got)
			}
			r.flush(k)
			assertNoRuntimeEffects(t, r)
			if count := r.metrics.GetOrCreateCounter(`yabot_guard_closed_total{result="superseded"}`).Get(); count != 0 {
				t.Fatalf("failed replacement closed the active session: %d", count)
			}

			first.Done(runtimeShutdownResult())
			r.flush(k)
			retry := r.accept(chat, user, 11, privateQuery)
			r.flush(k)
			select {
			case write := <-r.writes:
				write.done(nil)
			default:
				t.Fatal("retry did not start a write after application failure")
			}
			assertApplicationsAck(t, retry)
			out := r.send()
			if report := takeRuntime(t, r.reports); report.kind != reportUnknown || report.chat != chat {
				t.Fatalf("successful retry reported %+v", report)
			}
			out.Done(runtimeShutdownResult())
			r.flush(k)
			if count := r.metrics.GetOrCreateCounter(`yabot_guard_closed_total{result="superseded"}`).Get(); count != 1 {
				t.Fatalf("replacement superseded %d sessions, want one", count)
			}
		})
	}
}

func TestRuntimeFullApplicationMailboxReturnsTransientAck(t *testing.T) {
	const chat, user = -109, 70
	r := newRuntime(t, func(_ *Deps, d *dispatch.Deps) { d.MailboxPerEntity = 1 })
	k := keyOf(chat, user)
	first := r.accept(chat, user, 10, "writing")
	write := r.write()
	second := r.accept(chat, user, 11, "queued")
	full := r.accept(chat, user, 12, "overflow")
	if err := full.Wait(runtimeWait); !errors.Is(err, dispatch.ErrBusy) || dispatch.IsPermanent(err) {
		t.Fatalf("full mailbox receipt = %v, want transient dispatcher overload", err)
	}
	assertNoRuntimeEffects(t, r)
	write.done(nil)
	assertApplicationsAck(t, first)
	r.send().Done(runtimeShutdownResult())
	r.write().done(nil)
	assertApplicationsAck(t, second)
	r.send().Done(runtimeShutdownResult())
	r.flush(k)
	retry := r.accept(chat, user, 12, "overflow")
	r.write().done(nil)
	assertApplicationsAck(t, retry)
	r.send().Done(runtimeShutdownResult())
	r.flush(k)
	assertNoDuplicateApplicationAck(t, r)
}

func TestRuntimeApplicationOverloadAdvancesWatermark(t *testing.T) {
	const chat, user = -109, 70
	for _, tc := range []struct {
		name       string
		missReason string
		tickets    int
	}{
		{"no_ticket", "admission", 1},
		{"write_queue_full", "write_busy", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRuntime(t, func(_ *Deps, d *dispatch.Deps) { d.TicketsPerShard = tc.tickets })
			k := keyOf(chat, user)
			old := r.accept(chat, user, 10, "original")
			r.write().done(nil)
			assertApplicationsAck(t, old)
			first := r.send()
			if tc.missReason == "write_busy" {
				r.store.failNext(store.ErrBusy)
			}
			assertApplicationsAck(t, r.accept(chat, user, 12, "overloaded"))
			r.flush(k)
			if tc.missReason == "write_busy" {
				r.write().done(nil) // The missed record, once the store has room again.
			}
			assertNoRuntimeEffects(t, r)
			if count := r.metrics.GetOrCreateCounter(metricLabel("yabot_guard_missed_total", "reason", tc.missReason)).Get(); count != 1 {
				t.Fatalf("misses = %d, want one", count)
			}
			first.Done(runtimeShutdownResult())
			r.flush(k)
			older := r.accept(chat, user, 11, "out-of-order")
			replay := r.accept(chat, user, 12, "overloaded")
			r.flush(k)
			assertNoRuntimeEffects(t, r)
			assertApplicationsAck(t, older, replay)
			if count := r.metrics.GetOrCreateCounter(`yabot_dispatch_stale_updates_total{route="chat_join_request"}`).Get(); count != 2 {
				t.Fatalf("stale applications = %d, want two", count)
			}
			newer := r.accept(chat, user, 13, "newer")
			r.write().done(nil)
			assertApplicationsAck(t, newer)
			r.send().Done(runtimeShutdownResult())
			r.flush(k)
			if count := r.metrics.GetOrCreateCounter(`yabot_guard_closed_total{result="superseded"}`).Get(); count != 1 {
				t.Fatalf("old session was not retained for replacement: superseded = %d", count)
			}
		})
	}
}

func TestRuntimeStaleCommitKeepsReplacementHeld(t *testing.T) {
	const chat, user = -109, 70
	for _, tc := range []struct {
		name string
		err  error
	}{{"committed", nil}, {"aborted", store.ErrAborted}} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRuntime(t, nil)
			k := keyOf(chat, user)
			removed := r.accept(chat, user, 10, "removed")
			late := r.write()
			// Simulate entity removal before the writer has returned its completion.
			r.onShard(k, func(sh *dispatch.Shard) {
				local := r.g.shards.Get(sh)
				pending := local.pending[k]
				delete(local.pending, k)
				local.unindexIfEmpty(k)
				r.g.releaseClaim(pending.work)
				pending.work.answer(nil)
				sh.Drop(k, errors.New("entity removed"))
			})
			assertApplicationsAck(t, removed)

			replacement := r.accept(chat, user, 11, "replacement")
			current := r.write()
			queued := r.accept(chat, user, 12, "queued")
			r.flush(k)
			late.done(tc.err)
			r.flush(k)
			assertNoRuntimeEffects(t, r)

			current.done(nil)
			assertApplicationsAck(t, replacement)
			first := r.send()
			r.write().done(nil)
			assertApplicationsAck(t, queued)
			second := r.send()
			first.Done(runtimeShutdownResult())
			second.Done(runtimeShutdownResult())
			r.flush(k)
			if count := r.metrics.GetOrCreateCounter(`yabot_guard_closed_total{result="superseded"}`).Get(); count != 1 {
				t.Fatalf("superseded sessions = %d, want only the committed replacement", count)
			}
		})
	}
}

func TestRuntimeQuotaIsSharedByShardsAndReturnedOnClose(t *testing.T) {
	const chat, firstUser = -109, 70
	for _, tc := range []struct {
		name           string
		total, perChat int
		writes, missed int
	}{
		{"global", 1, 2, 1, 1},
		{"per_chat", 2, 1, 2, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			entered := make(chan struct{}, 2)
			gate := make(chan struct{})
			defer func() {
				select {
				case <-gate:
				default:
					close(gate)
				}
			}()
			r := newRuntime(t, func(d *Deps, dd *dispatch.Deps) {
				dd.Shards = 2
				d.MaxActiveTotal, d.MaxActivePerChat = tc.total, tc.perChat
				d.Blacklisted = func(int64, int64) bool {
					select {
					case <-gate:
					default:
						entered <- struct{}{}
						<-gate
					}
					return false
				}
			})
			otherUser := runtimeUserOnOtherShard(t, r, chat, firstUser)
			old := r.accept(chat, firstUser, 10, "first")
			other := r.accept(chat, otherUser, 11, "other")
			takeRuntime(t, entered)
			takeRuntime(t, entered)
			close(gate)
			for range tc.writes + tc.missed {
				r.write().done(nil)
			}
			assertApplicationsAck(t, old, other)
			presents := 0
			for open := tc.writes; open > 0; {
				out := r.send()
				switch out.Method {
				case p0Method:
					presents++
					open--
					out.Done(sender.Result{Outcome: telegram.Outcome{Class: telegram.Done, Reason: telegram.RequestMissing}})
				case answerMethod:
					out.Done(sender.Result{Outcome: telegram.Outcome{Class: telegram.Done, Reason: telegram.RequestMissing}})
				case memberMethod:
					open--
					out.Done(sender.Result{Outcome: telegram.Outcome{Class: telegram.OK}})
				default:
					t.Fatalf("unexpected overflow request: %s", out.Method)
				}
			}
			if presents != 1 {
				t.Fatalf("presented %d applications, want one", presents)
			}
			for range tc.writes {
				r.write().done(nil)
			}
			r.flush(keyOf(chat, firstUser))
			r.flush(keyOf(chat, otherUser))
			assertNoRuntimeEffects(t, r)
			for i := int64(0); i < 6; i++ {
				user := []int64{firstUser, otherUser}[i%2]
				receipt := r.accept(chat, user, 20+i, time.Duration(i).String())
				r.flush(keyOf(chat, user))
				select {
				case write := <-r.writes:
					write.done(nil)
				default:
					t.Fatalf("cycle %d could not start a write after releasing quota", i)
				}
				assertApplicationsAck(t, receipt)
				out := r.send()
				if out.Method != p0Method {
					t.Fatalf("cycle %d request = %s, want presentation after releasing quota", i, out.Method)
				}
				out.Done(sender.Result{Outcome: telegram.Outcome{Class: telegram.Done, Reason: telegram.RequestMissing}})
				r.write().done(nil)
				r.flush(keyOf(chat, user))
			}
			if active := r.metrics.GetOrCreateGauge("yabot_guard_sessions_active", nil).Get(); active != 0 {
				t.Fatalf("active sessions after closure = %g", active)
			}
		})
	}
}

func runtimeUserOnOtherShard(t *testing.T, r *runtimeHarness, chat, user int64) int64 {
	t.Helper()
	var first int
	r.onShard(keyOf(chat, user), func(sh *dispatch.Shard) { first = sh.Index() })
	for candidate := user + 1; candidate <= user+128; candidate++ {
		var current int
		r.onShard(keyOf(chat, candidate), func(sh *dispatch.Shard) { current = sh.Index() })
		if current != first {
			return candidate
		}
	}
	t.Fatal("did not find a key on the other shard")
	return 0
}

func TestRuntimePanicSettlesApplicationAndReleasesHold(t *testing.T) {
	const chat, user = -109, 70
	for _, phase := range []string{"application", "write_submit", "write_commit", "send_after_ack"} {
		t.Run(phase, func(t *testing.T) {
			var injected atomic.Bool
			r := newRuntime(t, func(d *Deps, dd *dispatch.Deps) {
				dd.TicketsPerShard = 1
				d.MaxActiveTotal, d.MaxActivePerChat = 1, 1
				if phase == "application" {
					d.Blacklisted = func(int64, int64) bool {
						if injected.Swap(false) {
							panic("blacklist lookup panicked")
						}
						return false
					}
				}
				if phase == "write_commit" {
					now := d.Now
					d.Now = func() time.Time {
						if injected.Swap(false) {
							panic("commit clock panicked")
						}
						return now()
					}
				}
			})
			switch phase {
			case "application":
				injected.Store(true)
			case "write_submit":
				r.store.panicNext()
			case "send_after_ack":
				r.sender.panicNext()
			}
			k := keyOf(chat, user)
			first := r.accept(chat, user, 10, "initial")
			if phase == "write_commit" || phase == "send_after_ack" {
				write := r.write()
				if phase == "write_commit" {
					injected.Store(true)
				}
				write.done(nil)
			}
			if phase == "send_after_ack" {
				assertApplicationsAck(t, first)
				r.flush(k)
				r.onShard(k, func(sh *dispatch.Shard) {
					s := r.g.shards.Get(sh).sessions[k].Session
					w := &eventWork{source: s, event: event{Kind: eventP0Result, QueryID: s.QueryID, Seq: s.Seq,
						SendResult: sender.Result{Outcome: telegram.Outcome{Class: telegram.Done, Reason: telegram.RequestMissing}}}}
					sh.DeferInternal(k, r.g.item(w))
				})
				r.write().done(nil)
				r.flush(k)
			} else if err := first.Wait(runtimeWait); !dispatch.IsPermanent(err) {
				t.Fatalf("panicked application receipt = %v, want permanent error", err)
			}

			second := r.accept(chat, user, 11, "next")
			r.write().done(nil)
			assertApplicationsAck(t, second)
			r.send().Done(runtimeShutdownResult())
			r.flush(k)
			assertNoDuplicateApplicationAck(t, r)
			if count := r.metrics.GetOrCreateCounter("yabot_guard_panics_total").Get(); count != 1 {
				t.Fatalf("injected panics observed by guard = %d, want one", count)
			}
		})
	}
}

func TestRuntimeStopDrainsAcceptedApplicationsAndCompletions(t *testing.T) {
	const chat, user = -109, 70
	r := newRuntime(t, nil)
	k := keyOf(chat, user)
	first := r.accept(chat, user, 10, "in-flight")
	pending := r.write()
	second := r.accept(chat, user, 11, "queued")
	r.flush(k)

	ctx, cancel := context.WithTimeout(context.Background(), runtimeWait)
	defer cancel()
	stopped := make(chan error, 1)
	go func() { stopped <- r.dispatcher.Stop(ctx) }()
	for ctx.Err() == nil {
		err := r.dispatcher.Submit(k, func(context.Context, *dispatch.Shard) {})
		if errors.Is(err, dispatch.ErrClosed) {
			break
		}
		if err != nil && !errors.Is(err, dispatch.ErrBusy) {
			t.Fatalf("dispatch during shutdown: %v", err)
		}
		runtime.Gosched()
	}
	if err := ctx.Err(); err != nil {
		t.Fatal(err)
	}
	pending.done(nil)
	assertApplicationsAck(t, first)
	firstSend := r.send()
	secondWrite := r.write()
	firstSend.Done(runtimeShutdownResult())
	secondWrite.done(nil)
	assertApplicationsAck(t, second)
	r.send().Done(runtimeShutdownResult())
	if err := takeRuntime(t, stopped); err != nil {
		t.Fatalf("dispatcher stop: %v", err)
	}
	assertNoDuplicateApplicationAck(t, r)
	if count := r.metrics.GetOrCreateCounter("yabot_guard_panics_total").Get(); count != 0 {
		t.Fatalf("guard panicked during shutdown: %d", count)
	}
}

func assertApplicationsAck(t *testing.T, receipts ...dispatch.Receipt) {
	t.Helper()
	for _, receipt := range receipts {
		if err := receipt.Wait(runtimeWait); err != nil {
			t.Fatalf("application acknowledgement: %v", err)
		}
	}
}

func assertNoDuplicateApplicationAck(t *testing.T, r *runtimeHarness) {
	t.Helper()
	if count := r.metrics.GetOrCreateCounter(`yabot_dispatch_ack_duplicate_total{route="chat_join_request"}`).Get(); count != 0 {
		t.Fatalf("duplicate application acknowledgements: %d", count)
	}
}

func assertNoRuntimeEffects(t *testing.T, r *runtimeHarness) {
	t.Helper()
	select {
	case unexpected := <-r.sends:
		unexpected.Done(runtimeShutdownResult())
		t.Fatalf("unexpected outbound request: %s", unexpected.Method)
	case unexpected := <-r.writes:
		unexpected.done(store.ErrAborted)
		t.Fatal("unexpected store write")
	case unexpected := <-r.reports:
		t.Fatalf("unexpected chat report: %+v", unexpected)
	default:
	}
}

func runtimeShutdownResult() sender.Result {
	return sender.Result{Dropped: sender.Shutdown, Outcome: telegram.Outcome{Class: telegram.Retry}}
}

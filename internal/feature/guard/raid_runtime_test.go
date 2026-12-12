package guard

import (
	"fmt"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/INKCR0W/yabot/internal/platform/dispatch"
	"github.com/INKCR0W/yabot/internal/platform/sender"
	"github.com/INKCR0W/yabot/internal/platform/telegram"
	"github.com/INKCR0W/yabot/internal/tenant/notify"
)

func TestPrivateBacklogDoesNotCountTowardRaid(t *testing.T) {
	const cutoff = 6 * time.Second
	for _, tc := range []struct {
		name   string
		age    time.Duration
		active bool
	}{
		{"at_cutoff", cutoff, false},
		{"older", time.Minute, false},
		{"during_raid", cutoff, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newPrivateRuntime(t, func(d *Deps) { d.BacklogCutoff = cutoff })
			patchRuntimeSettings(t, p.runtimeHarness, apiChat, "raid_rate", "1")
			patchRuntimeSettings(t, p.runtimeHarness, apiChat, "raid_policy", `"decline"`)
			for user := int64(1); user <= 10; user++ {
				assertApplicationsAck(t, p.accept(apiChat, user, user, fmt.Sprintf("query-%d", user)))
				p.send().Done(runtimeShutdownResult())
			}
			assertFlowEmpty(t, p.notices)
			startRaid := func() {
				t.Helper()
				assertApplicationsAck(t, p.apply(11, 11, cutoff-time.Second, ""))
				out := p.send()
				out.Done(runtimeShutdownResult())
				if out.Method != declineMethod || takeRuntime(t, p.notices).Kind != noticeRaidStarted {
					t.Fatal("fresh private application did not trigger the raid policy")
				}
			}
			want := sendMessageMethod
			if tc.active {
				startRaid()
				want = declineMethod
			}
			assertApplicationsAck(t, p.apply(apiUser, 12, tc.age, ""))
			out := p.send()
			out.Done(runtimeShutdownResult())
			if out.Method != want {
				t.Fatalf("private application aged %v sent %s, want %s", tc.age, out.Method, want)
			}
			assertFlowEmpty(t, p.notices)
			if !tc.active {
				startRaid()
			}
			p.advance(10 * time.Minute)
			summary := takeRuntime(t, p.notices)
			if summary.Kind != noticeRaidSummary || !strings.Contains(summary.Text, "11 applications,") {
				t.Fatalf("summary included backlog: %s", summary.Text)
			}
		})
	}
}

func TestRuntimeRaidNoticesCountOnlyCommittedClosures(t *testing.T) {
	for _, tc := range []struct {
		name          string
		failLastClose bool
		wantQueued    int
	}{
		{"successful closures", false, 2},
		{"last closure rejected by store", true, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const chat = -109
				const title = "One < two & three"
				const escapedTitle = "<b>One &lt; two &amp; three</b>"
				db := newGuardTestStore(t)
				if tc.failLastClose {
					execGuardSQL(t, db, `CREATE TRIGGER reject_last_history BEFORE INSERT ON guard_history
WHEN NEW.user_id = 12 BEGIN SELECT RAISE(ABORT, 'test history failure'); END`)
				}
				notices := make(chan notify.Notice, 16)
				r := newRuntime(t, func(d *Deps, _ *dispatch.Deps) {
					d.Store = db
					d.Chats = guardAPITestChats{title: title}
					d.Notifier = noticeSink(func(n notify.Notice) { notices <- n })
					d.Blacklisted = func(_, user int64) bool { return user == 2 }
				})
				patchRuntimeSettings(t, r, chat, "raid_rate", "1")
				patchRuntimeSettings(t, r, chat, "raid_policy", `"queue"`)
				start := r.clock.Now()
				var approve, decline sender.Request
				for user := int64(1); user <= 12; user++ {
					query := fmt.Sprintf("query-%d", user)
					assertApplicationsAck(t, r.accept(chat, user, user, query))
					out := r.send()
					switch user {
					case 1:
						approve = out
					case 2:
						decline = out
					case 11, 12:
						if user == 11 {
							started := takeRuntime(t, notices)
							want := "Join requests for " + escapedTitle + " have surged. YaBot is sending new requests to administrators for review."
							if started.ChatID != chat || started.Kind != "raid_started" || started.Cooldown != 0 || started.Text != want {
								t.Fatalf("raid start = %+v, want %q", started, want)
							}
						}
						assertFlowRequest(t, out, answerMethod, sender.Deadline, chat, start.Add(8*time.Second),
							map[string][]string{"chat_join_request_query_id": {query}, "result": {"queue"}})
						out.Done(flowResult(telegram.OK, telegram.ReasonNone))
					default:
						out.Done(flowResult(telegram.Done, telegram.RequestMissing))
					}
					synctest.Wait()
					assertFlowEmpty(t, notices)
				}
				approve.Done(flowResult(telegram.Done, telegram.AlreadyParticipant))
				decline.Done(flowResult(telegram.OK, telegram.ReasonNone))
				synctest.Wait()
				if tc.failLastClose {
					for range 2 {
						r.advance(5 * time.Second)
						synctest.Wait()
					}
					if got := r.metrics.GetOrCreateCounter(`yabot_guard_closed_total{result="error"}`).Get(); got != 1 {
						t.Fatalf("error closures after failed retries = %d, want one", got)
					}
					if got := readGuardSessions(t, db); len(got) != 1 || got[0].User != 12 {
						t.Fatalf("sessions remaining after database failure = %+v, want the uncommitted closure", got)
					}
				}
				counts := make(map[Result]int)
				for _, row := range readGuardRecentHistory(t, db, start.Add(-time.Second)) {
					counts[row.Result]++
				}
				if counts[ResultApproved] != 1 || counts[ResultDeclined] != 1 || counts[ResultQueued] != tc.wantQueued || counts[ResultWithdrawn] != 8 {
					t.Fatalf("committed closure counts = %v", counts)
				}
				assertFlowEmpty(t, notices)
				r.advance(start.Add(10 * time.Minute).Sub(r.clock.Now()))
				synctest.Wait()
				summary := takeRuntime(t, notices)
				want := fmt.Sprintf("The join request surge for %s ended. Over 10 min: 12 applications, 1 approved, 1 declined, %d sent for manual review.",
					escapedTitle, tc.wantQueued)
				if summary.ChatID != chat || summary.Kind != "raid_summary" || summary.Cooldown != 0 || summary.Text != want {
					t.Fatalf("raid summary = %+v, want %q", summary, want)
				}
				r.advance(10 * time.Second)
				synctest.Wait()
				assertFlowEmpty(t, notices)
			})
		})
	}
}

func TestRuntimeRaidSummaryFromApplicationAndResultEntries(t *testing.T) {
	for _, entry := range []string{"application", "result"} {
		t.Run(entry, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const chat = -110
				db := newGuardTestStore(t)
				notices := make(chan notify.Notice, 16)
				r := newRuntime(t, func(d *Deps, _ *dispatch.Deps) {
					d.Store = db
					d.Chats = guardAPITestChats{title: "t"}
					d.Notifier = noticeSink(func(n notify.Notice) { notices <- n })
				})
				for range 11 {
					r.g.raid.record(chat, 1)
				}
				if entry == "result" {
					assertApplicationsAck(t, r.accept(chat, 1, 1, "query-1"))
					out := r.send()
					// Expire without a dispatcher tick, so the sweep cannot take the record.
					r.clock.Advance(10 * time.Minute)
					out.Done(flowResult(telegram.Done, telegram.RequestMissing))
				} else {
					r.clock.Advance(10 * time.Minute)
					assertApplicationsAck(t, r.accept(chat, 1, 1, "query-1"))
					r.send().Done(flowResult(telegram.Done, telegram.RequestMissing))
				}
				synctest.Wait()
				if n := takeRuntime(t, notices); n.Kind != noticeRaidSummary {
					t.Fatalf("notice = %+v, want raid summary", n)
				}
				assertFlowEmpty(t, notices)
			})
		})
	}
}

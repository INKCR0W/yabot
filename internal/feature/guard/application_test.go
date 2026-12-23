package guard

import (
	"log/slog"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/INKCR0W/yabot/internal/platform/dispatch"
	"github.com/INKCR0W/yabot/internal/platform/sender"
	"github.com/INKCR0W/yabot/internal/tenant/chats"
	"github.com/INKCR0W/yabot/internal/tenant/settings"
)

type applicationTestFacts struct {
	chat                                                           chats.ChatState
	age                                                            time.Duration
	raiding, enabled, blacklisted, chatFull, globalFull, wouldMiss bool
	raidPolicy                                                     string
	retryCooldown                                                  settings.Seconds
}

func applicationFixture() (application, applicationTestFacts) {
	recv := time.Unix(1_800_000_000, 0).UTC()
	active := Session{Chat: -88, User: 21, QueryID: "old", State: StateVerifying, Inflight: true,
		ReqDate: recv.Unix() - 2, UpdateID: 7, Deadline: recv.Add(time.Minute), Seq: 13}
	return application{
		chat: active.Chat, user: active.User, queryID: "new",
		order:  dispatch.Order{Date: recv.Unix(), ID: 9},
		recvAt: recv, now: recv.Add(time.Second),
		presentBudget: 8 * time.Second, backlogCutoff: 9 * time.Second, active: &active,
	}, applicationTestFacts{
		chat: chats.Active, age: time.Second, enabled: true, raidPolicy: "challenge", retryCooldown: 600,
	}
}

func (f applicationTestFacts) decide(in application) (applicationResult, []string, time.Time) {
	var calls []string
	var deadline time.Time
	record := func(name string, result bool) bool {
		calls = append(calls, name)
		return result
	}
	got := decideApplication(in, applicationQueries{
		chatState: func() chats.ChatState {
			calls = append(calls, "chat")
			return f.chat
		},
		age: func() time.Duration {
			calls = append(calls, "age")
			return f.age
		},
		recordRaid: func(int) bool { return record("raid", f.raiding) },
		raidActive: func(int) bool { return record("raid_active", f.raiding) },
		settings: func() Settings {
			calls = append(calls, "settings")
			return Settings{Enabled: f.enabled, RaidPolicy: f.raidPolicy, RetryCooldown: f.retryCooldown}
		},
		isBlacklisted: func() bool { return record("blacklist", f.blacklisted) },
		reserveChat:   func() bool { return record("reserve_chat", !f.chatFull) },
		reserveGlobal: func() bool { return record("global_limit", !f.globalFull) },
		wouldMiss: func(presentBy time.Time) bool {
			deadline = presentBy
			return record("would_miss", f.wouldMiss)
		},
	})
	return got, calls, deadline
}

func TestApplicationDecisionPriority(t *testing.T) {
	checks := strings.Fields("chat age settings raid blacklist reserve_chat global_limit would_miss")
	through := func(last string) []string { return checks[:slices.Index(checks, last)+1] }
	capacityChecks := checks[len(through("reserve_chat")):]
	for _, tc := range []struct {
		name     string
		set      func(*application, *applicationTestFacts)
		checks   []string
		outcome  applicationOutcome
		missed   string
		decision Decision
		reason   Reason
		report   bool
	}{
		{"missing_query_before_watermark", func(r *application, f *applicationTestFacts) {
			r.queryID, r.recentOrder, f.chat, f.age = "", new(r.order), chats.Removed, 9*time.Second
		}, nil, applicationUnassigned, "", "", "", false},
		{"active_watermark_before_unknown_chat", func(r *application, f *applicationTestFacts) {
			r.order, f.chat = r.active.Order(), chats.NoRecord
		}, nil, applicationStale, "", "", "", false},
		{"recent_watermark_before_removed_chat", func(r *application, f *applicationTestFacts) {
			r.recentOrder, f.chat = new(r.order), chats.Removed
		}, nil, applicationStale, "", "", "", false},
		{"replayed_query_at_active_watermark", func(r *application, _ *applicationTestFacts) {
			r.queryID, r.order = r.active.QueryID, r.active.Order()
		}, nil, applicationStale, "", "", "", false},
		{"active_query_with_later_order", func(r *application, _ *applicationTestFacts) {
			r.queryID = r.active.QueryID
		}, nil, applicationStale, "", "", "", false},
		{"removed_chat_at_backlog_cutoff", func(r *application, f *applicationTestFacts) {
			f.chat, f.age = chats.Removed, r.backlogCutoff
			r.now = r.now.Add(time.Second)
		}, through("age"), applicationMissed, "backlog", "", "", true},
		{"unknown_chat_past_present_by", func(r *application, f *applicationTestFacts) {
			f.chat = chats.NoRecord
			r.now = r.recvAt.Add(r.presentBudget + time.Nanosecond)
		}, through("age"), applicationMissed, "present_by", "", "", true},
		{"removed_chat_in_window_skips_raid_limits_and_admission", func(_ *application, f *applicationTestFacts) {
			f.chat, f.raiding, f.globalFull, f.wouldMiss = chats.Removed, true, true, true
		}, through("age"), applicationDirectQueue, "", "", "", true},
		{"degraded_precedes_blacklisted", func(_ *application, f *applicationTestFacts) {
			f.chat, f.blacklisted = chats.Degraded, true
		}, slices.Concat(through("raid"), capacityChecks), applicationCreate, "", DecisionQueue, ReasonDegraded, false},
		{"blacklisted_precedes_disabled", func(_ *application, f *applicationTestFacts) {
			f.blacklisted, f.enabled = true, false
		}, slices.Concat(through("blacklist"), capacityChecks), applicationCreate, "", DecisionDecline, ReasonBlacklisted, false},
		{"disabled_precedes_cooldown", func(r *application, f *applicationTestFacts) {
			f.enabled, r.declinedAt = false, r.now.Add(-time.Minute)
		}, slices.Concat(through("blacklist"), capacityChecks), applicationCreate, "", DecisionQueue, ReasonDisabled, false},
		{"cooldown_precedes_raid_ignore", func(r *application, f *applicationTestFacts) {
			r.declinedAt, f.raiding, f.raidPolicy = r.now.Add(-time.Minute), true, "ignore"
			r.cooldownNotified = true
		}, slices.Concat(through("blacklist"), capacityChecks), applicationCreate, "", DecisionDecline, ReasonCooldown, false},
		{"raid_queue_precedes_chat_limit", func(_ *application, f *applicationTestFacts) {
			f.raiding, f.raidPolicy, f.chatFull = true, "queue", true
		}, slices.Concat(through("blacklist"), capacityChecks), applicationCreate, "", DecisionQueue, ReasonRaid, false},
		{"raid_decline_precedes_chat_limit", func(_ *application, f *applicationTestFacts) {
			f.raiding, f.raidPolicy, f.chatFull = true, "decline", true
		}, slices.Concat(through("blacklist"), capacityChecks), applicationCreate, "", DecisionDecline, ReasonRaid, false},
		{"raid_ignore_precedes_chat_and_global_limit", func(_ *application, f *applicationTestFacts) {
			f.raiding, f.raidPolicy, f.chatFull, f.globalFull = true, "ignore", true, true
		}, through("blacklist"), applicationMissed, "raid", "", "", false},
		{"raid_challenge_still_presents", func(_ *application, f *applicationTestFacts) {
			f.raiding = true
		}, checks, applicationCreate, "", "", "", false},
		{"chat_limit_ignore_precedes_global_limit", func(_ *application, f *applicationTestFacts) {
			f.raidPolicy, f.chatFull, f.globalFull = "ignore", true, true
		}, through("reserve_chat"), applicationMissed, "chat_limit", "", "", false},
		{"chat_limit_queues_when_challenging", func(_ *application, f *applicationTestFacts) {
			f.chatFull = true
		}, checks, applicationCreate, "", DecisionQueue, ReasonChatLimit, false},
		{"chat_limit_queues_when_queue_policy", func(_ *application, f *applicationTestFacts) {
			f.raidPolicy, f.chatFull = "queue", true
		}, checks, applicationCreate, "", DecisionQueue, ReasonChatLimit, false},
		{"chat_limit_declines_when_decline_policy", func(_ *application, f *applicationTestFacts) {
			f.raidPolicy, f.chatFull = "decline", true
		}, checks, applicationCreate, "", DecisionDecline, ReasonChatLimit, false},
		{"global_limit_precedes_would_miss", func(_ *application, f *applicationTestFacts) {
			f.globalFull, f.wouldMiss = true, true
		}, through("global_limit"), applicationMissed, "global_limit", "", "", false},
		{"global_limit_includes_pre_decision", func(_ *application, f *applicationTestFacts) {
			f.enabled, f.globalFull = false, true
		}, slices.Concat(through("blacklist"), capacityChecks[:1]), applicationMissed, "global_limit", "", "", false},
		{"would_miss_rejects_verification", func(_ *application, f *applicationTestFacts) {
			f.wouldMiss = true
		}, through("would_miss"), applicationMissed, "would_miss", "", "", false},
		{"would_miss_includes_pre_decision", func(_ *application, f *applicationTestFacts) {
			f.blacklisted, f.wouldMiss = true, true
		}, slices.Concat(through("blacklist"), capacityChecks[:2]), applicationMissed, "would_miss", "", "", false},
		{"unknown_chat_uses_supplied_default_settings", func(r *application, f *applicationTestFacts) {
			f.chat, r.active = chats.NoRecord, nil
		}, checks, applicationCreate, "", "", "", true},
		{"onboarding_is_eligible", func(_ *application, f *applicationTestFacts) {
			f.chat = chats.Onboarding
		}, checks, applicationCreate, "", "", "", false},
		{"eligible_application_supersedes_active_session", func(_ *application, _ *applicationTestFacts) {},
			checks, applicationCreate, "", "", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, facts := applicationFixture()
			tc.set(&req, &facts)
			var activeBefore Session
			if req.active != nil {
				activeBefore = *req.active
			}
			got, scanned, deadline := facts.decide(req)
			if got.outcome != tc.outcome || !slices.Equal(scanned, tc.checks) {
				t.Fatalf("outcome %v checks %v, want %v %v", got.outcome, scanned, tc.outcome, tc.checks)
			}
			requireApplicationMissedMetric(t, got.effects, tc.missed)
			var wantNotice string
			switch tc.outcome {
			case applicationUnassigned:
				wantNotice = "guard_unassigned"
			case applicationMissed:
				if tc.missed != "raid" && tc.missed != "chat_limit" {
					wantNotice = "guard_missed"
				}
			}
			requireApplicationNotice(t, got.effects, wantNotice)
			recorded := slices.ContainsFunc(got.effects, func(e effect) bool { return e.RecordMissed })
			if want := wantNotice == "guard_missed"; recorded != want {
				t.Fatalf("missed application recorded = %t, want %t", recorded, want)
			}
			if req.active != nil && *req.active != activeBefore {
				t.Fatalf("decision mutated the active session: %+v, was %+v", req.active, activeBefore)
			}
			wantDeadline := req.recvAt.Add(8 * time.Second)
			if slices.Contains(scanned, "would_miss") && !deadline.Equal(wantDeadline) {
				t.Fatalf("WouldMiss deadline = %s, want %s", deadline, wantDeadline)
			}
			var writes, sends, reports, closes int
			var stored Session
			for i, e := range got.effects {
				switch {
				case e.Persist != nil:
					writes++
					if i != 0 {
						t.Fatalf("invalid first write: %+v", e.Persist)
					}
					stored = e.Persist.Session
					if req.active != nil {
						old := activeBefore
						old.State, old.Inflight, old.Result, old.Seq = StateClosed, false, ResultSuperseded, old.Seq+1
						if e.Persist.Superseded != old || !e.Persist.At.Equal(req.now) {
							t.Fatalf("superseded session = %+v, want %+v", e.Persist.Superseded, old)
						}
					} else if e.Persist.Superseded != (Session{}) {
						t.Fatalf("unexpected supersession %+v", e.Persist.Superseded)
					}
				case e.Report != nil:
					reports++
					if *e.Report != (reportEffect{Kind: reportUnknown, Chat: req.chat}) {
						t.Fatalf("unexpected report: %+v", e.Report)
					}
				case e.Send != nil:
					sends++
					method, decision := "sendChatJoinRequestWebApp", tc.decision
					seq := uint32(1)
					if tc.outcome == applicationDirectQueue {
						decision, seq = DecisionQueue, 0
					}
					if decision != "" {
						method = "answerChatJoinRequestQuery"
					}
					want := sendEffect{Method: method, Class: sender.Deadline, Deadline: wantDeadline,
						Chat: req.chat, User: req.user, QueryID: req.queryID, Decision: decision, Seq: seq}
					if *e.Send != want {
						t.Fatalf("send %+v, want %+v", e.Send, want)
					}
				case e.Reply != nil:
					t.Fatalf("unexpected reply: %+v", e.Reply)
				case e.Metric != nil && e.Metric.Name == "yabot_guard_closed_total":
					closes++
				}
			}
			if (reports == 1) != tc.report || reports > 1 {
				t.Fatalf("reports = %d, expected one = %v", reports, tc.report)
			}
			if tc.outcome == applicationCreate {
				wantState := StatePresenting
				var wantDecidingSince time.Time
				if tc.decision != "" {
					wantState, wantDecidingSince = StateDeciding, req.now.Round(0)
				}
				wantCloses := 0
				if req.active != nil {
					wantCloses = 1
				}
				if writes != 1 || sends != 1 || closes != wantCloses || stored.Seq != 1 ||
					stored.State != wantState || !stored.Deadline.IsZero() || stored.Order() != req.order ||
					stored.Decision != tc.decision || stored.Reason != tc.reason {
					t.Fatalf("stored %+v (writes=%d sends=%d closes=%d), want state %q decision %q reason %q",
						stored, writes, sends, closes, wantState, tc.decision, tc.reason)
				}
				if stored.RecvAt != req.recvAt || stored.PresentBy != wantDeadline || stored.DecidingSince != wantDecidingSince {
					t.Fatalf("stored RecvAt %s PresentBy %s DecidingSince %s, want %s %s %s",
						stored.RecvAt, stored.PresentBy, stored.DecidingSince, req.recvAt, wantDeadline, wantDecidingSince)
				}
			} else {
				if writes != 0 {
					t.Fatalf("outcome %v unexpectedly wrote or superseded a session", got.outcome)
				}
				if (sends == 1) != (tc.outcome == applicationDirectQueue) || sends > 1 ||
					(closes == 1) != (tc.outcome == applicationMissed) || closes > 1 {
					t.Fatalf("outcome %v: sends=%d closes=%d", got.outcome, sends, closes)
				}
			}
		})
	}
}

func TestApplicationPresentByBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name                    string
		age, elapsed, presentBy time.Duration
		outcome                 applicationOutcome
		reason                  string
	}{
		{"configured_budget_wins", 0, 8 * time.Second, 8 * time.Second, applicationCreate, ""},
		{"telegram_window_wins", 3 * time.Second, 6 * time.Second, 6 * time.Second, applicationCreate, ""},
		{"just_after_present_by", 3 * time.Second, 6*time.Second + time.Nanosecond, 0, applicationMissed, "present_by"},
		{"just_below_backlog_cutoff", 9*time.Second - time.Nanosecond, 0, time.Nanosecond, applicationCreate, ""},
		{"at_backlog_cutoff", 9 * time.Second, 0, 0, applicationMissed, "backlog"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, facts := applicationFixture()
			req.now, facts.age = req.recvAt.Add(tc.elapsed), tc.age
			got, _, deadline := facts.decide(req)
			if got.outcome != tc.outcome {
				t.Fatalf("outcome %v, want %v", got.outcome, tc.outcome)
			}
			requireApplicationMissedMetric(t, got.effects, tc.reason)
			if tc.outcome == applicationCreate {
				want := req.recvAt.Add(tc.presentBy)
				stored := applicationPersistedSession(t, got)
				if stored.PresentBy != want || deadline != want {
					t.Fatalf("session PresentBy = %s, WouldMiss deadline = %s, want %s", stored.PresentBy, deadline, want)
				}
			} else if !deadline.IsZero() {
				t.Fatalf("expired application checked WouldMiss at %s", deadline)
			}
		})
	}
}

func TestApplicationCooldownBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name     string
		cooldown settings.Seconds
		since    time.Duration
		decision Decision
		reason   Reason
	}{
		{"just_before_expiry", 600, 10*time.Minute - time.Nanosecond, DecisionDecline, ReasonCooldown},
		{"at_expiry", 600, 10 * time.Minute, "", ""},
		{"just_after_expiry", 600, 10*time.Minute + time.Nanosecond, "", ""},
		{"cooldown_disabled", 0, -time.Second, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, facts := applicationFixture()
			req.declinedAt, facts.retryCooldown = req.now.Add(-tc.since), tc.cooldown
			got, _, _ := facts.decide(req)
			stored := applicationPersistedSession(t, got)
			if stored.Decision != tc.decision || stored.Reason != tc.reason {
				t.Fatalf("decision %q reason %q, want %q %q", stored.Decision, stored.Reason, tc.decision, tc.reason)
			}
		})
	}
}

func applicationPersistedSession(t *testing.T, result applicationResult) Session {
	t.Helper()
	if result.outcome != applicationCreate || len(result.effects) == 0 || result.effects[0].Persist == nil {
		t.Fatalf("expected a creation with a persist effect, got %+v", result)
	}
	return result.effects[0].Persist.Session
}

func requireApplicationMissedMetric(t *testing.T, effects []effect, reason string) {
	t.Helper()
	var got, want []string
	for _, e := range effects {
		if e.Metric != nil && e.Metric.Name == "yabot_guard_missed_total" {
			got = append(got, e.Metric.Reason)
		}
	}
	if reason != "" {
		want = []string{reason}
	}
	if !slices.Equal(got, want) {
		t.Fatalf("missed metric reasons = %q, want %q", got, want)
	}
}

func TestApplicationWatermarkKeepsMissedApplicationAheadOfActive(t *testing.T) {
	req, facts := applicationFixture()
	facts.wouldMiss = true
	req.recentOrder = new(req.order)
	for _, tc := range []struct {
		name  string
		order dispatch.Order
		want  applicationOutcome
	}{
		{"newer_than_active_but_older_than_missed", dispatch.Order{Date: req.order.Date, ID: 8}, applicationStale},
		{"same_order_as_missed", req.order, applicationStale},
		{"newer_than_both", dispatch.Order{Date: req.order.Date, ID: 10}, applicationMissed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req.order = tc.order
			got, _, _ := facts.decide(req)
			if got.outcome != tc.want {
				t.Fatalf("got outcome %v, want %v", got.outcome, tc.want)
			}
		})
	}
}

func TestApplicationWatermarkWorksWithHistoryOnlyAndAfterUpdateIDReset(t *testing.T) {
	for _, tc := range []struct {
		name          string
		active        bool
		dateDelta, id int64
		want          applicationOutcome
	}{
		{"replayed_history_order", false, 0, 7, applicationStale},
		{"replayed_order_with_recent_older_than_active", true, 0, 7, applicationStale},
		{"update_id_resets_after_long_gap", false, -8 * 86400, 12345, applicationCreate},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, facts := applicationFixture()
			req.recentOrder = &dispatch.Order{Date: req.order.Date + tc.dateDelta, ID: tc.id}
			if tc.name == "update_id_resets_after_long_gap" {
				req.order.ID = 1
			} else {
				req.order.ID = 7
			}
			if tc.active {
				req.recentOrder.ID--
			} else {
				req.active = nil
			}
			got, _, _ := facts.decide(req)
			if got.outcome != tc.want {
				t.Fatalf("got outcome %v, want %v", got.outcome, tc.want)
			}
		})
	}
}

func requireApplicationNotice(t *testing.T, effects []effect, kind string) {
	t.Helper()
	for i, e := range effects {
		if e.Notice != nil && (kind == "" || e.Notice.Kind != kind || i != len(effects)-1 || i == 0) {
			t.Fatalf("unexpected notice at effect %d: %+v, want %q after other effects", i, e.Notice, kind)
		}
	}
	if kind != "" && (len(effects) == 0 || effects[len(effects)-1].Notice == nil) {
		t.Fatalf("missing final notice %q", kind)
	}
}

func TestApplicationOverloadPreservesOldSession(t *testing.T) {
	for _, tc := range []struct {
		name   string
		reason string
		chat   chats.ChatState
		report bool
	}{
		{"admission", "admission", chats.Active, false},
		{"known_chat", "write_busy", chats.Active, false},
		{"unknown_chat", "write_busy", chats.NoRecord, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, facts := applicationFixture()
			facts.chat = tc.chat
			active := *req.active
			proposal, _, _ := facts.decide(req)
			if proposal.outcome != applicationCreate || len(proposal.effects) == 0 ||
				proposal.effects[0].Persist == nil || proposal.effects[0].Persist.Superseded.Result != ResultSuperseded {
				t.Fatalf("expected creation with supersession: %+v", proposal)
			}

			got := missedApplication(req.chat, ModeQuery, tc.chat, tc.reason)
			if got.outcome != applicationMissed || *req.active != active {
				t.Fatalf("unexpected busy outcome: %+v", got)
			}
			want := []effect{
				{Metric: &metricEffect{Name: "yabot_guard_closed_total", Result: ResultMissed}},
				{Metric: &metricEffect{Name: "yabot_guard_missed_total", Reason: tc.reason, Level: slog.LevelInfo}},
			}
			if tc.report {
				want = append(want, effect{Report: &reportEffect{Kind: reportUnknown, Chat: req.chat}})
			}
			want = append(want, effect{RecordMissed: true}, effect{Notice: &noticeEffect{Kind: "guard_missed"}})
			if !reflect.DeepEqual(got.effects, want) {
				t.Fatalf("unexpected busy effects: %+v", got.effects)
			}
		})
	}
}

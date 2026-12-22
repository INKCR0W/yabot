package guard

import (
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/INKCR0W/yabot/internal/platform/sender"
	"github.com/INKCR0W/yabot/internal/platform/telegram"
	"github.com/INKCR0W/yabot/internal/verifier"
)

func stepTestSession(state State) (Session, time.Time, policy) {
	now := time.Unix(1_800_000_000, 0).UTC()
	s := Session{
		Chat: -123, User: 456, QueryID: "join", Seq: 6, State: state,
		ReqDate: now.Unix() - 2, UpdateID: 80, RecvAt: now.Add(-time.Second),
		PresentBy: now.Add(7 * time.Second),
	}
	switch state {
	case StatePresented, StateVerifying:
		s.Deadline = now
		s.Inflight = state == StateVerifying
	case StateDeciding:
		s.Deadline = now.Add(-time.Minute)
		s.Decision, s.Reason = DecisionApprove, ReasonVerified
		s.DecidingSince = now.Add(-time.Minute)
	case StateClosed:
		s.Result = ResultWithdrawn
	}
	p := policy{
		Timeout: 5 * time.Minute, MaxAttempts: 3, OnFail: DecisionDecline,
		OnTimeout: DecisionQueue, OnClientFail: DecisionQueue,
	}
	return s, now, p
}

func stepTestEvent(kind eventKind, s Session) event {
	ev := event{Kind: kind, QueryID: s.QueryID, Seq: s.Seq, For: s.Deadline, Attempt: int(s.Attempts) + 1}
	if kind == eventReport {
		ev.ClientError = stepClientError
	}
	return ev
}

const stepClientError = "600010"

type stepEffects struct {
	persist  *persistEffect
	send     *sendEffect
	schedule *scheduleAtEffect
	reply    *replyEffect
	report   *reportEffect
	metrics  []*metricEffect
	notice   *noticeEffect
}

func inspectStepEffects(t *testing.T, effects []effect) stepEffects {
	t.Helper()
	var found stepEffects
	for i, effect := range effects {
		slots := []bool{
			effect.Persist != nil, effect.Send != nil, effect.ScheduleAt != nil,
			effect.Reply != nil, effect.Report != nil, effect.Metric != nil, effect.Notice != nil,
		}
		count := 0
		for _, set := range slots {
			if set {
				count++
			}
		}
		if count != 1 {
			t.Fatalf("effect %d has %d payloads: %+v", i, count, effect)
		}
		switch {
		case effect.Persist != nil:
			if i != 0 {
				t.Fatalf("persist follows another effect at index %d", i)
			}
			found.persist = effect.Persist
		case effect.Send != nil:
			if found.send != nil {
				t.Fatal("multiple send effects")
			}
			found.send = effect.Send
		case effect.ScheduleAt != nil:
			if found.schedule != nil {
				t.Fatal("multiple schedule effects")
			}
			found.schedule = effect.ScheduleAt
		case effect.Reply != nil:
			if found.reply != nil {
				t.Fatal("multiple reply effects")
			}
			found.reply = effect.Reply
		case effect.Report != nil:
			if found.report != nil {
				t.Fatal("multiple report effects")
			}
			found.report = effect.Report
		case effect.Metric != nil:
			found.metrics = append(found.metrics, effect.Metric)
		case effect.Notice != nil:
			if found.notice != nil || found.persist == nil {
				t.Fatal("notice repeated or emitted before persistence")
			}
			found.notice = effect.Notice
		}
	}
	return found
}

func requireStepIgnored(t *testing.T, before, after Session, effects stepEffects) {
	t.Helper()
	if before != after || effects.persist != nil || effects.send != nil || effects.schedule != nil ||
		effects.reply != nil || effects.report != nil || effects.notice != nil || len(effects.metrics) != 1 {
		t.Fatalf("ignored event changed session or emitted effects beyond its metric: %+v, %+v", after, effects)
	}
}

func requireStepClosed(t *testing.T, before, after Session, now time.Time, effects stepEffects, result Result) {
	t.Helper()
	if after.State != StateClosed || after.Result != result || after.Inflight || after.Seq != before.Seq+1 {
		t.Fatalf("close produced %+v, want result %q with no inflight check and sequence %d", after, result, before.Seq+1)
	}
	if effects.persist == nil || effects.persist.Session != after || !effects.persist.At.Equal(now) {
		t.Fatalf("close persistence = %+v, want closed session at %v", effects.persist, now)
	}
	if effects.reply != nil || effects.send != nil || effects.schedule != nil {
		t.Fatalf("close effects = %+v, want no reply or future requests", effects)
	}
	if result == ResultMissed {
		if effects.notice == nil || effects.notice.Kind != "guard_missed" {
			t.Fatalf("missed closure notice = %+v, want guard_missed", effects.notice)
		}
	} else if effects.notice != nil {
		t.Fatalf("unexpected notice for %q: %+v", result, effects.notice)
	}
	for _, metric := range effects.metrics {
		if metric.Result == result {
			return
		}
	}
	t.Fatalf("missing metric for closed result %q", result)
}

func requireStepSend(t *testing.T, effect *sendEffect, s Session, method string, class sender.Class, deadline time.Time) {
	t.Helper()
	want := sendEffect{Method: method, Class: class, Deadline: deadline, Chat: s.Chat, User: s.User, QueryID: s.QueryID, Seq: s.Seq}
	if method != "sendChatJoinRequestWebApp" {
		want.Decision = s.Decision
	}
	if effect == nil || *effect != want {
		t.Fatalf("send = %+v, want %+v", effect, want)
	}
}

func requireStepMemberCheck(t *testing.T, before, after Session, effects stepEffects) {
	t.Helper()
	want := before
	want.Seq++
	if after != want || effects.persist != nil || effects.schedule != nil || effects.reply != nil || effects.notice != nil {
		t.Fatalf("member check produced %+v, %+v; want the session kept deciding with only a new sequence", after, effects)
	}
	wantSend := sendEffect{Method: "getChatMember", Class: sender.Background, Chat: before.Chat, User: before.User, QueryID: before.QueryID, Seq: want.Seq}
	if effects.send == nil || *effects.send != wantSend {
		t.Fatalf("member check send = %+v, want %+v", effects.send, wantSend)
	}
}

func requireStepExpiry(t *testing.T, effect *scheduleAtEffect, s Session) {
	t.Helper()
	if effect == nil || effect.Kind != eventExpire || effect.QueryID != s.QueryID || !effect.At.Equal(s.Deadline) {
		t.Fatalf("expiry timer = %+v, want query %q at %v", effect, s.QueryID, s.Deadline)
	}
}

func TestStepStateEventMatrix(t *testing.T) {
	states := []State{StatePresenting, StatePresented, StateVerifying, StateDeciding, StateClosed}
	events := []struct {
		name string
		kind eventKind
		want [5]State
	}{
		{"p0_success", eventP0Result, [5]State{StatePresented}},
		{"answer_success", eventAnswerResult, [5]State{3: StateClosed}},
		{"fallback_success", eventFallbackResult, [5]State{3: StateClosed}},
		{"member_success", eventMemberResult, [5]State{3: StateClosed}},
		{"open", eventOpen, [5]State{StatePresented, StatePresented, StateVerifying, StateDeciding, StateClosed}},
		{"submit", eventSubmit, [5]State{StateVerifying, StateVerifying, StateVerifying, StateDeciding, StateClosed}},
		{"report", eventReport, [5]State{StateDeciding, StateDeciding, StateVerifying, StateDeciding, StateClosed}},
		{"check_pass", eventCheckResult, [5]State{2: StateDeciding}},
		{"expire", eventExpire, [5]State{1: StateDeciding}},
		{"resend", eventResend, [5]State{3: StateDeciding}},
		{"chat_removed", eventChatRemoved, [5]State{StateClosed, StateClosed, StateClosed, StateClosed}},
		{"blacklisted", eventBlacklisted, [5]State{StateDeciding, StateDeciding, StateDeciding, StateDeciding}},
		{"recover", eventRecover, [5]State{StatePresenting, StatePresented, StatePresented, StateDeciding}},
		{"abandon", eventAbandon, [5]State{StateClosed, StateClosed, StateClosed, StateClosed}},
	}
	for i, state := range states {
		for _, event := range events {
			t.Run(string(state)+"/"+event.name, func(t *testing.T) {
				s, now, p := stepTestSession(state)
				if state == StatePresented && event.kind != eventExpire {
					s.Deadline = now.Add(time.Minute)
				}
				ev := stepTestEvent(event.kind, s)
				ev.CheckOutcome = verifier.Pass
				ev.SendResult.Outcome.Class = telegram.OK
				got, effects := step(s, ev, now, p)
				observed := inspectStepEffects(t, effects)
				want := event.want[i]
				if want == "" {
					requireStepIgnored(t, s, got, observed)
					return
				}
				if got.State != want || got.Inflight != (want == StateVerifying) {
					t.Fatalf("state = %s (inflight %t), want %s", got.State, got.Inflight, want)
				}
			})
		}
	}
}

func TestStepBlacklistedDeclinesOnlyUndecidedSessions(t *testing.T) {
	for _, state := range []State{StatePresenting, StatePresented, StateVerifying} {
		t.Run(string(state), func(t *testing.T) {
			s, now, p := stepTestSession(state)
			got, effects := step(s, stepTestEvent(eventBlacklisted, s), now, p)
			observed := inspectStepEffects(t, effects)
			if got.Decision != DecisionDecline || got.Reason != ReasonBlacklisted || got.Seq == s.Seq {
				t.Fatalf("session = %+v, want a blacklist decline with a new sequence", got)
			}
			if observed.persist == nil || observed.send == nil || observed.send.Method != answerMethod || observed.send.Decision != DecisionDecline {
				t.Fatalf("effects = %+v, want the decline stored and sent at once", effects)
			}
			late := stepTestEvent(eventCheckResult, s)
			late.CheckOutcome = verifier.Pass
			if after, _ := step(got, late, now, p); after != got {
				t.Errorf("a pass checked before the ban changed the session to %+v", after)
			}
		})
	}
	s, now, p := stepTestSession(StateDeciding)
	if got, effects := step(s, stepTestEvent(eventBlacklisted, s), now, p); got != s || len(effects) != 0 {
		t.Errorf("decided session = %+v with effects %+v, want it unchanged", got, effects)
	}
}

func TestStepRecoveryDeclinesBlacklistedUndecidedSessions(t *testing.T) {
	for _, state := range []State{StatePresenting, StatePresented, StateDeciding} {
		for _, mode := range []Mode{ModeQuery, ModePrivate} {
			t.Run(string(state)+"/"+mode.String(), func(t *testing.T) {
				s, now, p := stepTestSession(state)
				s.Mode, p.Blacklisted = mode, true
				if state == StateDeciding {
					s.Decision = DecisionApprove
				}
				got, effects := step(s, stepTestEvent(eventRecover, s), now, p)
				want := DecisionDecline
				if state == StateDeciding {
					want = DecisionApprove
				}
				if observed := inspectStepEffects(t, effects); got.State != StateDeciding || got.Decision != want ||
					observed.send == nil || observed.send.Decision != want {
					t.Errorf("recovered session = %+v with effects %+v, want %s sent", got, effects, want)
				}
			})
		}
	}
}

func TestStepBlacklistOverridesTheChatPolicy(t *testing.T) {
	for _, mode := range []Mode{ModeQuery, ModePrivate} {
		for _, tc := range []struct {
			name  string
			state State
			kind  eventKind
			set   func(*event)
		}{
			{"failed check", StateVerifying, eventCheckResult, func(e *event) { e.CheckOutcome = verifier.Fail }},
			{"retryable check", StateVerifying, eventCheckResult, func(e *event) { e.CheckOutcome = verifier.Retry }},
			{"timeout", StatePresented, eventExpire, nil},
			{"client failure", StatePresented, eventReport, nil},
			{"new check", StatePresented, eventSubmit, nil},
			{"open", StatePresenting, eventOpen, nil},
			{"shown page", StatePresenting, eventP0Result, func(e *event) { e.SendResult = flowResult(telegram.OK, telegram.ReasonNone) }},
			{"page not shown", StatePresenting, eventP0Result, func(e *event) { e.SendResult = flowResult(telegram.Retry, telegram.ReasonNone) }},
			{"applicant unreachable", StatePresenting, eventP0Result, func(e *event) { e.SendResult = flowResult(telegram.Forbidden, telegram.ReasonNone) }},
		} {
			t.Run(tc.name+"/"+mode.String(), func(t *testing.T) {
				s, now, p := stepTestSession(tc.state)
				s.Mode, p.Blacklisted = mode, true
				p.OnFail, p.OnTimeout, p.OnClientFail = DecisionQueue, DecisionQueue, DecisionQueue
				ev := stepTestEvent(tc.kind, s)
				if tc.set != nil {
					tc.set(&ev)
				}
				got, effects := step(s, ev, now, p)
				if got.State != StateDeciding || got.Decision != DecisionDecline || got.Reason != ReasonBlacklisted {
					t.Fatalf("session = %+v, want a blacklist decline", got)
				}
				if observed := inspectStepEffects(t, effects); observed.send == nil || observed.send.Decision != DecisionDecline {
					t.Errorf("effects = %+v, want the decline sent", effects)
				}
			})
		}
	}
}

type stepSendCase struct {
	name          string
	class         telegram.Class
	reason        telegram.Reason
	drop          sender.DropReason
	p0            Result
	pre           Result
	decision      Result
	ambiguousWait bool
	report        reportKind
	memberCheck   bool // A decision result checks membership before closing.
}

func stepSendCases() []stepSendCase {
	return []stepSendCase{
		{name: "ok", class: telegram.OK},
		{name: "shutdown", class: telegram.Retry, drop: sender.Shutdown},
		{name: "expired", class: telegram.Retry, drop: sender.Expired, p0: ResultMissed, pre: ResultMissed, decision: ResultError, ambiguousWait: true},
		{name: "busy", class: telegram.Retry, drop: sender.Busy, p0: ResultMissed, pre: ResultMissed, ambiguousWait: true},
		{name: "retry_exhausted", class: telegram.Retry, p0: ResultMissed, pre: ResultMissed, ambiguousWait: true},
		{name: "request_missing", class: telegram.Done, reason: telegram.RequestMissing, p0: ResultWithdrawn, memberCheck: true},
		{name: "already_participant", class: telegram.Done, reason: telegram.AlreadyParticipant, p0: ResultApproved, pre: ResultApproved, decision: ResultApproved},
		{name: "query_expired", class: telegram.Done, reason: telegram.QueryExpired, p0: ResultMissed, pre: ResultMissed, decision: ResultExpired, ambiguousWait: true},
		{name: "chat_gone", class: telegram.Done, reason: telegram.ChatGone, p0: ResultChatClosed, pre: ResultChatClosed, decision: ResultChatClosed, report: reportPermissionLost},
		{name: "other_done", class: telegram.Done, reason: telegram.BotBlocked, p0: ResultMissed, pre: ResultError, decision: ResultError, ambiguousWait: true},
		{name: "permission", class: telegram.Permission, p0: ResultBotLostRights, pre: ResultBotLostRights, decision: ResultBotLostRights, report: reportPermissionLost},
		{name: "migrated", class: telegram.Migrated, p0: ResultChatClosed, pre: ResultChatClosed, decision: ResultChatClosed, report: reportMigrated},
		{name: "forbidden", class: telegram.Forbidden, p0: ResultError, pre: ResultError, decision: ResultError},
		{name: "fatal", class: telegram.Fatal, p0: ResultMissed, pre: ResultError, decision: ResultError, ambiguousWait: true},
		{name: "unknown", class: telegram.Unknown, p0: ResultMissed, pre: ResultError, decision: ResultError, ambiguousWait: true},
		{name: "conflict", class: telegram.Conflict, p0: ResultMissed, pre: ResultError, decision: ResultError, ambiguousWait: true},
		{name: "unauthorized", class: telegram.Unauthorized, p0: ResultMissed, pre: ResultError, decision: ResultError, ambiguousWait: true},
	}
}

func (tc stepSendCase) result() sender.Result {
	outcome := telegram.Outcome{Class: tc.class, Reason: tc.reason}
	if tc.class == telegram.Migrated {
		outcome.MigrateTo = -700
	}
	return sender.Result{Outcome: outcome, Dropped: tc.drop}
}

func requireStepReport(t *testing.T, got *reportEffect, s Session, result sender.Result, kind reportKind) {
	t.Helper()
	if kind == 0 {
		if got != nil {
			t.Fatalf("unexpected report %+v", got)
		}
		return
	}
	want := reportEffect{Kind: kind, Chat: s.Chat, MigrateTo: result.Outcome.MigrateTo}
	if got == nil || *got != want {
		t.Fatalf("report = %+v, want %+v", got, want)
	}
}

func TestStepP0ResultsWithAndWithoutAmbiguity(t *testing.T) {
	for _, tc := range stepSendCases() {
		for _, ambiguity := range []struct {
			name           string
			stored, result bool
		}{
			{"certain", false, false},
			{"stored_ambiguity", true, false},
			{"sender_ambiguity", false, true},
			{"both_ambiguous", true, true},
		} {
			t.Run(tc.name+"/"+ambiguity.name, func(t *testing.T) {
				s, now, p := stepTestSession(StatePresenting)
				s.P0Ambiguous = ambiguity.stored
				ev := stepTestEvent(eventP0Result, s)
				ev.SendResult = tc.result()
				ev.SendResult.Ambiguous = ambiguity.result
				got, effects := step(s, ev, now, p)
				observed := inspectStepEffects(t, effects)
				requireStepReport(t, observed.report, s, ev.SendResult, tc.report)
				wantAmbiguous := ambiguity.stored || tc.drop != sender.Shutdown && ambiguity.result
				if got.P0Ambiguous != wantAmbiguous {
					t.Fatalf("P0 ambiguity = %t, want %t", got.P0Ambiguous, wantAmbiguous)
				}
				ambiguousWait := tc.ambiguousWait && wantAmbiguous
				switch {
				case tc.drop == sender.Shutdown:
					s.P0Ambiguous = wantAmbiguous
					requireStepIgnored(t, s, got, observed)
				case tc.class == telegram.OK || ambiguousWait:
					if got.State != StatePresented || got.Result != "" || got.Seq != s.Seq+1 || got.Opened ||
						!got.Deadline.Equal(now.Add(p.Timeout)) {
						t.Fatalf("presented session = %+v", got)
					}
					if observed.persist == nil || observed.persist.Session != got || observed.send != nil || observed.reply != nil {
						t.Fatalf("presentation effects = %+v", observed)
					}
					requireStepExpiry(t, observed.schedule, got)
				default:
					requireStepClosed(t, s, got, now, observed, tc.p0)
				}
			})
		}
	}
}

func TestStepAnswerAndFallbackResults(t *testing.T) {
	for _, tc := range stepSendCases() {
		for _, decision := range []struct {
			value    Decision
			result   Result
			fallback string
		}{
			{DecisionApprove, ResultApproved, "approveChatJoinRequest"},
			{DecisionDecline, ResultDeclined, "declineChatJoinRequest"},
			{DecisionQueue, ResultQueued, ""},
		} {
			for _, origin := range []struct {
				name string
				kind eventKind
			}{
				{"answer", eventAnswerResult},
				{"fallback", eventFallbackResult},
			} {
				for _, window := range []struct {
					name string
					pre  bool
				}{
					{"pre", true},
					{"after_presentation", false},
				} {
					t.Run(tc.name+"/"+string(decision.value)+"/"+origin.name+"/"+window.name, func(t *testing.T) {
						s, now, p := stepTestSession(StateDeciding)
						s.Decision = decision.value
						if window.pre {
							s.Deadline = time.Time{}
						}
						ev := stepTestEvent(origin.kind, s)
						ev.SendResult = tc.result()
						got, effects := step(s, ev, now, p)
						observed := inspectStepEffects(t, effects)
						requireStepReport(t, observed.report, s, ev.SendResult, tc.report)
						switch {
						case tc.drop == sender.Shutdown:
							requireStepIgnored(t, s, got, observed)
						case tc.class == telegram.OK:
							requireStepClosed(t, s, got, now, observed, decision.result)
						case tc.memberCheck:
							requireStepMemberCheck(t, s, got, observed)
						case window.pre:
							requireStepClosed(t, s, got, now, observed, tc.pre)
						case tc.reason == telegram.QueryExpired && origin.kind == eventAnswerResult && decision.fallback != "":
							want := s
							want.Seq++
							if got != want || observed.persist != nil || observed.schedule != nil || len(observed.metrics) == 0 {
								t.Fatalf("query fallback produced %+v, %+v", got, observed)
							}
							requireStepSend(t, observed.send, got, decision.fallback, sender.Decision, time.Time{})
						case tc.decision == "":
							want := scheduleAtEffect{Kind: eventResend, At: now.Add(30 * time.Second), QueryID: s.QueryID, Seq: s.Seq}
							if got != s || observed.schedule == nil || *observed.schedule != want ||
								observed.persist != nil || observed.send != nil || observed.reply != nil {
								t.Fatalf("retry produced %+v, %+v, want one resend at %+v", got, observed, want)
							}
						default:
							requireStepClosed(t, s, got, now, observed, tc.decision)
						}
					})
				}
			}
		}
	}
}

func TestStepMemberResultClosesTheDecision(t *testing.T) {
	ok := sender.Result{Outcome: telegram.Outcome{Class: telegram.OK}}
	for _, tc := range []struct {
		name    string
		result  sender.Result
		joined  bool
		want    Result
		reason  Reason
		observe string
		report  reportKind
		isError bool
	}{
		{name: "joined", result: ok, joined: true, want: ResultApproved, reason: ReasonAdminHandled},
		{name: "not_joined", result: ok, want: ResultWithdrawn, reason: ReasonVerified},
		{name: "busy", result: sender.Result{Dropped: sender.Busy, Outcome: telegram.Outcome{Class: telegram.Retry}}, joined: true,
			want: ResultWithdrawn, reason: ReasonVerified, observe: "busy"},
		{name: "permission", result: sender.Result{Outcome: telegram.Outcome{Class: telegram.Permission}},
			want: ResultWithdrawn, reason: ReasonVerified, observe: "permission", report: reportPermissionLost},
		{name: "chat_gone", result: sender.Result{Outcome: telegram.Outcome{Class: telegram.Done, Reason: telegram.ChatGone}},
			want: ResultWithdrawn, reason: ReasonVerified, observe: "done", report: reportPermissionLost},
		{name: "migrated", result: sender.Result{Outcome: telegram.Outcome{Class: telegram.Migrated, MigrateTo: -700}},
			want: ResultWithdrawn, reason: ReasonVerified, observe: "migrated", report: reportMigrated},
		{name: "fatal", result: sender.Result{Outcome: telegram.Outcome{Class: telegram.Fatal}},
			want: ResultWithdrawn, reason: ReasonVerified, observe: "fatal", isError: true},
		{name: "unauthorized", result: sender.Result{Outcome: telegram.Outcome{Class: telegram.Unauthorized}},
			want: ResultWithdrawn, reason: ReasonVerified, observe: "unauthorized", isError: true},
	} {
		for _, decision := range []Decision{DecisionApprove, DecisionDecline} {
			t.Run(tc.name+"/"+string(decision), func(t *testing.T) {
				s, now, p := stepTestSession(StateDeciding)
				s.Decision = decision
				ev := stepTestEvent(eventMemberResult, s)
				ev.SendResult, ev.Joined = tc.result, tc.joined
				got, effects := step(s, ev, now, p)
				observed := inspectStepEffects(t, effects)
				requireStepClosed(t, s, got, now, observed, tc.want)
				requireStepReport(t, observed.report, s, ev.SendResult, tc.report)
				if got.Reason != tc.reason || got.Decision != decision {
					t.Fatalf("closed %+v, want reason %q and decision %q kept", got, tc.reason, decision)
				}
				var reasons []string
				for _, metric := range observed.metrics {
					if metric.Name == "yabot_guard_member_check_total" {
						reasons = append(reasons, metric.Reason)
						if (metric.Level == slog.LevelError) != tc.isError {
							t.Fatalf("member check level = %v, want error %t", metric.Level, tc.isError)
						}
					}
				}
				var want []string
				if tc.observe != "" {
					want = []string{tc.observe}
				}
				if !slices.Equal(reasons, want) {
					t.Fatalf("member check observations = %q, want %q", reasons, want)
				}
			})
		}
	}
}

func TestStepMemberResultWaitsOutShutdown(t *testing.T) {
	s, now, p := stepTestSession(StateDeciding)
	ev := stepTestEvent(eventMemberResult, s)
	ev.SendResult, ev.Joined = runtimeShutdownResult(), true
	got, effects := step(s, ev, now, p)
	requireStepIgnored(t, s, got, inspectStepEffects(t, effects))
}

func TestStepDecidingResendWindow(t *testing.T) {
	for _, tc := range []struct {
		name   string
		offset time.Duration
		drop   sender.DropReason
		closes bool
	}{
		{name: "just_before_last_retry", offset: -time.Nanosecond},
		{name: "next_retry_exactly_at_one_hour", closes: true},
		{name: "next_retry_after_one_hour", offset: time.Nanosecond, closes: true},
		{name: "busy_after_one_hour", offset: time.Minute, drop: sender.Busy},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, now, p := stepTestSession(StateDeciding)
			s.DecidingSince = now.Add(-time.Hour + 30*time.Second - tc.offset)
			s.RecvAt, s.Deadline = now.Add(-3*time.Hour), now.Add(-2*time.Hour)
			ev := stepTestEvent(eventAnswerResult, s)
			ev.SendResult.Outcome.Class = telegram.Retry
			ev.SendResult.Dropped = tc.drop
			got, effects := step(s, ev, now, p)
			observed := inspectStepEffects(t, effects)
			if !tc.closes {
				if got != s || observed.schedule == nil || !observed.schedule.At.Equal(now.Add(30*time.Second)) {
					t.Fatalf("expected resend in 30 seconds: %+v, %+v", got, observed)
				}
				return
			}
			requireStepClosed(t, s, got, now, observed, ResultError)
			for _, metric := range observed.metrics {
				if metric.Level == slog.LevelError {
					return
				}
			}
			t.Fatal("exhausted decision window was not reported as an error")
		})
	}
}

func TestStepResendAfterFallbackStartsAtAnswer(t *testing.T) {
	s, now, p := stepTestSession(StateDeciding)
	ev := stepTestEvent(eventFallbackResult, s)
	ev.SendResult.Outcome.Class = telegram.Retry
	wait, effects := step(s, ev, now, p)
	scheduled := inspectStepEffects(t, effects).schedule
	if scheduled == nil || scheduled.Kind != eventResend {
		t.Fatalf("fallback retry schedule = %+v", scheduled)
	}
	ev = event{Kind: scheduled.Kind, QueryID: scheduled.QueryID, Seq: scheduled.Seq}
	got, effects := step(wait, ev, scheduled.At, p)
	observed := inspectStepEffects(t, effects)
	want := s
	want.Seq++
	if got != want || observed.persist != nil || observed.schedule != nil {
		t.Fatalf("resend produced %+v, %+v, want preserved decision with an incremented sequence", got, observed)
	}
	requireStepSend(t, observed.send, got, "answerChatJoinRequestQuery", sender.Decision, time.Time{})
}

func TestStepOverdueAPIExpiresBeforeReply(t *testing.T) {
	for _, tc := range []struct {
		name      string
		kind      eventKind
		reply     replyKind
		mode      Mode
		ambiguous bool
		closed    Result
		result    string
	}{
		{"open", eventOpen, replyOpen, ModeQuery, false, "", "queued"},
		{"submit", eventSubmit, replySubmit, ModeQuery, false, "", "queued"},
		{"report", eventReport, replyReport, ModeQuery, false, "", "queued"},
		{"unopened", eventOpen, replyOpen, ModeQuery, true, ResultMissed, "expired"},
		{"private", eventSubmit, replySubmit, ModePrivate, false, ResultQueued, "queued"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, now, p := stepTestSession(StatePresented)
			s.Mode, s.P0Ambiguous = tc.mode, tc.ambiguous
			p.OnClientFail = DecisionDecline
			next, effects := step(s, stepTestEvent(tc.kind, s), now, p)
			got := inspectStepEffects(t, effects)
			if got.reply == nil || got.reply.Kind != tc.reply || got.reply.Status != http.StatusOK || got.reply.Result != tc.result {
				t.Fatalf("reply at deadline = %+v, want %s", got.reply, tc.result)
			}
			if tc.kind == eventOpen && got.reply.State != next.State || next.Opened || next.Inflight || next.Attempts != s.Attempts {
				t.Fatalf("session after request = %+v, reply = %+v", next, got.reply)
			}
			if tc.closed != "" {
				got.reply = nil
				requireStepClosed(t, s, next, now, got, tc.closed)
			} else {
				requireStepDecision(t, s, next, now, DecisionQueue, ReasonTimeout, got)
			}
			after, effects := step(next, stepTestEvent(eventExpire, s), now.Add(time.Second), p)
			requireStepIgnored(t, next, after, inspectStepEffects(t, effects))
		})
	}
}

func TestStepExpiryRequiresMatchingTimerAndProtectsUnopenedAmbiguousSessions(t *testing.T) {
	for _, tc := range []struct {
		name    string
		opened  bool
		ambig   bool
		forDiff time.Duration
		closed  bool
	}{
		{name: "ambiguous_without_open", ambig: true, closed: true},
		{name: "ambiguous_with_open", ambig: true, opened: true},
		{name: "certain_without_open"},
		{name: "prior_timer", ambig: true, forDiff: -time.Nanosecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, now, p := stepTestSession(StatePresented)
			s.P0Ambiguous, s.Opened = tc.ambig, tc.opened
			ev := stepTestEvent(eventExpire, s)
			ev.For = ev.For.Add(tc.forDiff)
			got, effects := step(s, ev, now, p)
			observed := inspectStepEffects(t, effects)
			switch {
			case tc.forDiff != 0:
				requireStepIgnored(t, s, got, observed)
			case tc.closed:
				requireStepClosed(t, s, got, now, observed, ResultMissed)
			default:
				requireStepDecision(t, s, got, now, p.OnTimeout, ReasonTimeout, observed)
			}
		})
	}
}

func TestStepExpiryAfterSuccessfulP0Retry(t *testing.T) {
	for _, tc := range []struct {
		name string
		open bool
	}{
		{"never_opened", false},
		{"opened", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, now, p := stepTestSession(StatePresenting)
			p0 := stepTestEvent(eventP0Result, s)
			p0.SendResult = sender.Result{Outcome: telegram.Outcome{Class: telegram.OK}, Attempts: 2, Ambiguous: true}
			presented, effects := step(s, p0, now, p)
			observed := inspectStepEffects(t, effects)
			requireStepExpiry(t, observed.schedule, presented)
			timer := observed.schedule
			if tc.open {
				presented, effects = step(presented, stepTestEvent(eventOpen, presented), now, p)
				observed = inspectStepEffects(t, effects)
				if observed.reply == nil || observed.reply.Status != http.StatusOK || !presented.Opened {
					t.Fatalf("open did not succeed: %+v, %+v", presented, observed.reply)
				}
			}
			expiry := event{Kind: timer.Kind, QueryID: timer.QueryID, For: timer.At}
			got, effects := step(presented, expiry, timer.At, p)
			observed = inspectStepEffects(t, effects)
			if tc.open {
				requireStepDecision(t, presented, got, timer.At, p.OnTimeout, ReasonTimeout, observed)
			} else {
				requireStepClosed(t, presented, got, timer.At, observed, ResultMissed)
			}
		})
	}
}

func requireStepDecision(t *testing.T, before, after Session, now time.Time, decision Decision, reason Reason, effects stepEffects) {
	t.Helper()
	requireStepDeciding(t, before, after, now, decision, reason, effects)
	if effects.schedule != nil {
		t.Fatalf("decision effects = %+v, want recorded decision without another timer", effects)
	}
	requireStepSend(t, effects.send, after, "answerChatJoinRequestQuery", sender.Decision, time.Time{})
}

// requireStepShownDecision expects the answer to wait for the display delay, then go out for the same round.
func requireStepShownDecision(t *testing.T, before, after Session, now time.Time, p policy, decision Decision, reason Reason, effects stepEffects) {
	t.Helper()
	requireStepDeciding(t, before, after, now, decision, reason, effects)
	timer := effects.schedule
	if effects.send != nil || timer == nil || timer.QueryID != after.QueryID || timer.Seq != after.Seq ||
		!timer.At.Equal(now.Add(3*time.Second)) {
		t.Fatalf("decision effects = %+v, want no send and a timer 3s later", effects)
	}
	due := event{Kind: timer.Kind, QueryID: timer.QueryID, Seq: timer.Seq, For: timer.At}
	sent, out := step(after, due, timer.At, p)
	observed := inspectStepEffects(t, out)
	if sent.State != StateDeciding || sent.Decision != decision || observed.persist != nil || observed.schedule != nil {
		t.Fatalf("display timer produced %+v, %+v, want the stored decision sent", sent, observed)
	}
	requireStepSend(t, observed.send, sent, "answerChatJoinRequestQuery", sender.Decision, time.Time{})
}

func requireStepDeciding(t *testing.T, before, after Session, now time.Time, decision Decision, reason Reason, effects stepEffects) {
	t.Helper()
	if after.State != StateDeciding || after.Decision != decision || after.Reason != reason || after.Seq != before.Seq+1 ||
		after.Inflight || !after.DecidingSince.Equal(now) {
		t.Fatalf("deciding session = %+v, want %q for %q at %v", after, decision, reason, now)
	}
	wantError := ""
	if reason == ReasonClientFailed {
		wantError = stepClientError
	}
	if after.ClientError != wantError {
		t.Fatalf("client error after a decision for %q = %q, want %q", reason, after.ClientError, wantError)
	}
	if effects.persist == nil || effects.persist.Session != after {
		t.Fatalf("decision effects = %+v, want the decision recorded", effects)
	}
}

func TestStepDisplayTimerDoesNotSendAfterTheSessionMoves(t *testing.T) {
	for _, tc := range []struct {
		name string
		kind eventKind
	}{
		{"chat_removed", eventChatRemoved},
		{"abandoned", eventAbandon},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, now, p := stepTestSession(StatePresented)
			s.Deadline = now.Add(time.Minute)
			decided, effects := step(s, stepTestEvent(eventReport, s), now, p)
			timer := inspectStepEffects(t, effects).schedule
			if decided.State != StateDeciding || timer == nil {
				t.Fatalf("report produced %+v, %+v, want a decision waiting on a timer", decided, effects)
			}
			closed, _ := step(decided, event{Kind: tc.kind}, now.Add(time.Second), p)
			if closed.State != StateClosed {
				t.Fatalf("%s left session %+v open", tc.name, closed)
			}
			due := event{Kind: timer.Kind, QueryID: timer.QueryID, Seq: timer.Seq, For: timer.At}
			got, effects := step(closed, due, timer.At, p)
			requireStepIgnored(t, closed, got, inspectStepEffects(t, effects))
		})
	}
}

func TestStepRecoverySendsAUserCausedDecisionAtOnce(t *testing.T) {
	s, now, p := stepTestSession(StatePresented)
	s.Deadline = now.Add(time.Minute)
	decided, _ := step(s, stepTestEvent(eventReport, s), now, p)
	got, effects := step(decided, event{Kind: eventRecover}, now.Add(time.Second), p)
	observed := inspectStepEffects(t, effects)
	if got.State != StateDeciding || observed.persist != nil || observed.schedule != nil {
		t.Fatalf("recovery produced %+v, %+v, want the stored decision sent", got, observed)
	}
	requireStepSend(t, observed.send, got, "answerChatJoinRequestQuery", sender.Decision, time.Time{})
}

func TestStepInflightExpiryWaitsForCurrentCheck(t *testing.T) {
	for _, tc := range []struct {
		name    string
		outcome verifier.Outcome
		reason  Reason
		decide  Decision
		reply   replyKind
		result  string
		shown   bool
	}{
		{"pass_after_deadline", verifier.Pass, ReasonVerified, DecisionApprove, replyAwaitApproval, "", false},
		{"fail_after_deadline", verifier.Fail, ReasonVerifyFailed, DecisionDecline, replyCheck, "declined", true},
		{"retry_checks_deadline_before_attempt_limit", verifier.Retry, ReasonTimeout, DecisionQueue, replyCheck, "queued", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, now, p := stepTestSession(StateVerifying)
			s.Attempts = 2
			got, effects := step(s, stepTestEvent(eventExpire, s), now, p)
			if got != s {
				t.Fatalf("expiry while check is inflight changed session: %+v", got)
			}
			observed := inspectStepEffects(t, effects)
			if observed.persist != nil || observed.send != nil || observed.schedule != nil || observed.reply != nil || observed.report != nil {
				t.Fatalf("expiry while check is inflight produced effects: %+v", observed)
			}
			ev := stepTestEvent(eventCheckResult, got)
			ev.CheckOutcome, ev.CheckedAt = tc.outcome, now
			next, effects := step(got, ev, now, p)
			observed = inspectStepEffects(t, effects)
			if tc.shown {
				requireStepShownDecision(t, got, next, now, p, tc.decide, tc.reason, observed)
			} else {
				requireStepDecision(t, got, next, now, tc.decide, tc.reason, observed)
			}
			if next.Deadline != s.Deadline {
				t.Fatalf("check changed deadline: %v", next.Deadline)
			}
			if observed.reply == nil || observed.reply.Kind != tc.reply || observed.reply.Seq != s.Seq ||
				(tc.result != "" && observed.reply.Result != tc.result) {
				t.Fatalf("check reply = %+v, want kind %v for reservation %d", observed.reply, tc.reply, s.Seq)
			}
			if tc.outcome == verifier.Retry && next.Attempts != s.Attempts+1 {
				t.Fatalf("retry did not consume an attempt: %+v", next)
			}
		})
	}
}

func TestStepRetryAfterInflightExpiry(t *testing.T) {
	for _, tc := range []struct {
		name      string
		delay     time.Duration
		ambiguous bool
	}{
		{"at_deadline", 0, false},
		{"after_deadline", time.Millisecond, false},
		{"unopened", time.Millisecond, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, deadline, p := stepTestSession(StateVerifying)
			s.P0Ambiguous = tc.ambiguous
			check := stepTestEvent(eventCheckResult, s)
			check.CheckOutcome, check.CheckedAt = verifier.Retry, deadline.Add(-time.Millisecond)
			waiting, effects := step(s, stepTestEvent(eventExpire, s), deadline, p)
			requireStepIgnored(t, s, waiting, inspectStepEffects(t, effects))

			now := deadline.Add(tc.delay)
			next, effects := step(waiting, check, now, p)
			got := inspectStepEffects(t, effects)
			if tc.ambiguous {
				requireStepClosed(t, waiting, next, now, got, ResultMissed)
				return
			}
			if got.reply == nil || got.reply.Kind != replyCheck || got.reply.Result != "queued" || got.reply.Attempt != 0 {
				t.Fatalf("state = %s, reply = %+v, want timeout queue", next.State, got.reply)
			}
			requireStepShownDecision(t, waiting, next, now, p, DecisionQueue, ReasonTimeout, got)
		})
	}
}

func TestStepAttemptLimitUsesCurrentFailurePolicy(t *testing.T) {
	for _, serviceError := range []bool{false, true} {
		for _, onFail := range []Decision{DecisionDecline, DecisionQueue} {
			for _, onClientFail := range []Decision{DecisionDecline, DecisionQueue} {
				t.Run(fmt.Sprintf("service_error=%t/on_fail=%s/on_client_fail=%s", serviceError, onFail, onClientFail), func(t *testing.T) {
					s, now, p := stepTestSession(StateVerifying)
					s.Deadline = now.Add(time.Nanosecond)
					s.Attempts = 1
					p.MaxAttempts, p.OnFail, p.OnClientFail = 2, onFail, onClientFail
					ev := stepTestEvent(eventCheckResult, s)
					ev.CheckOutcome, ev.VerifierError, ev.CheckedAt = verifier.Retry, serviceError, now
					got, effects := step(s, ev, now, p)
					observed := inspectStepEffects(t, effects)
					decision, reason := onFail, ReasonAttemptsExhausted
					if serviceError {
						decision, reason = onClientFail, ReasonVerifierError
					}
					requireStepShownDecision(t, s, got, now, p, decision, reason, observed)
					wantReply := map[Decision]string{DecisionDecline: "declined", DecisionQueue: "queued"}[decision]
					if observed.reply == nil || observed.reply.Kind != replyCheck || observed.reply.Result != wantReply || got.Attempts != 2 {
						t.Fatalf("exhausted check = %+v, reply = %+v, want %s", got, observed.reply, wantReply)
					}
				})
			}
		}
	}
}

func TestStepCheckRetryPreservesDeadlineAndRepliesWithNextAttempt(t *testing.T) {
	s, now, p := stepTestSession(StateVerifying)
	s.Deadline = now.Add(time.Nanosecond)
	ev := stepTestEvent(eventCheckResult, s)
	ev.CheckOutcome, ev.VerifierError, ev.CheckedAt = verifier.Retry, true, now
	got, effects := step(s, ev, now, p)
	observed := inspectStepEffects(t, effects)
	want := s
	want.State, want.Inflight = StatePresented, false
	want.Attempts++
	want.Seq++
	if got != want || observed.persist == nil || observed.persist.Session != want ||
		observed.send != nil || observed.schedule != nil {
		t.Fatalf("retry produced %+v, %+v, want %+v without timer or send", got, observed, want)
	}
	if observed.reply == nil || observed.reply.Kind != replyCheck || observed.reply.Result != "retry" || observed.reply.Attempt != 2 ||
		observed.reply.Seq != s.Seq {
		t.Fatalf("retry reply = %+v, want next attempt 2 for the existing waiter", observed.reply)
	}
}

func TestStepLateRetryUsesAmbiguousPresentationExpiry(t *testing.T) {
	s, now, p := stepTestSession(StateVerifying)
	s.P0Ambiguous = true
	ev := stepTestEvent(eventCheckResult, s)
	ev.CheckOutcome, ev.CheckedAt = verifier.Retry, now
	got, effects := step(s, ev, now, p)
	requireStepClosed(t, s, got, now, inspectStepEffects(t, effects), ResultMissed)
	if got.Attempts != s.Attempts+1 || got.Deadline != s.Deadline {
		t.Fatalf("late retry closure did not preserve the deadline and account for the attempt: %+v", got)
	}
}

func TestStepPresentingAPIRequestsProvePresentationOnlyAfterIdentityAndAttemptChecks(t *testing.T) {
	for _, tc := range []struct {
		name     string
		kind     eventKind
		attempt  int
		wrongID  bool
		onClient Decision
		status   int
		state    State
		result   string
	}{
		{name: "open", kind: eventOpen, status: http.StatusOK, state: StatePresented},
		{name: "open_wrong_query", kind: eventOpen, wrongID: true, status: http.StatusNotFound},
		{name: "submit", kind: eventSubmit, attempt: 1, state: StateVerifying},
		{name: "submit_wrong_attempt", kind: eventSubmit, attempt: 2, status: http.StatusConflict},
		{name: "submit_wrong_query", kind: eventSubmit, attempt: 1, wrongID: true, status: http.StatusNotFound},
		{name: "report_decline", kind: eventReport, attempt: 1, onClient: DecisionDecline, status: http.StatusOK, state: StateDeciding, result: "declined"},
		{name: "report_queue", kind: eventReport, attempt: 1, onClient: DecisionQueue, status: http.StatusOK, state: StateDeciding, result: "queued"},
		{name: "report_wrong_attempt", kind: eventReport, attempt: 2, status: http.StatusConflict},
		{name: "report_wrong_query", kind: eventReport, attempt: 1, wrongID: true, status: http.StatusNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, now, p := stepTestSession(StatePresenting)
			p.OnClientFail = tc.onClient
			ev := stepTestEvent(tc.kind, s)
			ev.Attempt = tc.attempt
			if tc.wrongID {
				ev.QueryID = "other"
			}
			got, effects := step(s, ev, now, p)
			observed := inspectStepEffects(t, effects)
			if tc.state == "" {
				if got != s || observed.persist != nil || observed.send != nil || observed.schedule != nil ||
					observed.reply == nil || observed.reply.Status != tc.status || len(observed.metrics) == 0 {
					t.Fatalf("rejected API request produced %+v, %+v", got, observed)
				}
				return
			}
			if got.State != tc.state || got.Seq != s.Seq+1 || !got.Deadline.Equal(now.Add(p.Timeout)) ||
				got.Opened != (tc.kind == eventOpen) || observed.persist == nil ||
				observed.reply == nil || observed.reply.Status != tc.status {
				t.Fatalf("accepted API request produced %+v, %+v", got, observed)
			}
			switch tc.kind {
			case eventOpen:
				requireStepExpiry(t, observed.schedule, got)
				if observed.persist.Session != got || observed.reply.Kind != replyOpen || observed.reply.State != StatePresented ||
					observed.reply.Attempt != 1 || observed.reply.Deadline != got.Deadline {
					t.Fatalf("open persist or reply = %+v, %+v", observed.persist, observed.reply)
				}
			case eventSubmit:
				requireStepExpiry(t, observed.schedule, got)
				want := got
				want.State, want.Inflight = StatePresented, false
				if !got.Inflight || observed.persist.Session != want {
					t.Fatalf("verifying session = %+v, stored session = %+v, want %+v", got, observed.persist.Session, want)
				}
				requireStepGrant(t, observed.reply, got)
			case eventReport:
				requireStepShownDecision(t, s, got, now, p, tc.onClient, ReasonClientFailed, observed)
				if observed.reply.Kind != replyReport || observed.reply.Result != tc.result {
					t.Fatalf("report reply = %+v, want %q", observed.reply, tc.result)
				}
			}
			late := stepTestEvent(eventP0Result, s)
			late.SendResult.Outcome.Class = telegram.OK
			next, effects := step(got, late, now, p)
			requireStepIgnored(t, got, next, inspectStepEffects(t, effects))
		})
	}
}

func requireStepGrant(t *testing.T, reply *replyEffect, s Session) {
	t.Helper()
	if reply == nil || reply.Kind != replyGrant || reply.Check.ChatID != s.Chat || reply.Check.UserID != s.User ||
		reply.Check.QueryID != s.QueryID || reply.Check.Seq != s.Seq || reply.Check.ReceivedAt != s.RecvAt ||
		reply.Check.Payload != nil {
		t.Fatalf("grant reply = %+v, want identity and receipt time from %+v", reply, s)
	}
}

func TestStepSubmitAcceptsOnlyCurrentAvailableAttempt(t *testing.T) {
	for _, tc := range []struct {
		name    string
		state   State
		grant   bool
		attempt int
	}{
		{"current", StatePresented, true, 2},
		{"previous", StatePresented, false, 1},
		{"future", StatePresented, false, 3},
		{"occupied", StateVerifying, false, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, now, p := stepTestSession(tc.state)
			s.Deadline = now.Add(time.Minute)
			s.Attempts = 1
			ev := stepTestEvent(eventSubmit, s)
			ev.Attempt = tc.attempt
			got, effects := step(s, ev, now, p)
			observed := inspectStepEffects(t, effects)
			if observed.persist != nil || observed.schedule != nil || observed.send != nil {
				t.Fatalf("reservation introduced a durable write or outbound request: %+v", observed)
			}
			if !tc.grant {
				if got != s || observed.reply == nil || observed.reply.Kind != replySubmit ||
					observed.reply.Status != http.StatusConflict || len(observed.metrics) == 0 {
					t.Fatalf("conflicting submit produced %+v, %+v", got, observed)
				}
				return
			}
			want := s
			want.State, want.Inflight, want.Seq = StateVerifying, true, s.Seq+1
			if got != want {
				t.Fatalf("reserved session = %+v, want %+v", got, want)
			}
			requireStepGrant(t, observed.reply, got)
		})
	}
}

func TestStepOpenWritesOnceWithoutInvalidatingReservation(t *testing.T) {
	for _, state := range []State{StatePresented, StateVerifying} {
		t.Run(string(state), func(t *testing.T) {
			s, now, p := stepTestSession(state)
			s.Deadline = now.Add(time.Minute)
			s.P0Ambiguous = true
			ev := stepTestEvent(eventOpen, s)
			got, effects := step(s, ev, now, p)
			observed := inspectStepEffects(t, effects)
			want := s
			want.Opened = true
			if got != want || observed.persist == nil || observed.reply == nil || observed.reply.State != state ||
				observed.reply.Status != http.StatusOK || observed.schedule != nil || observed.send != nil {
				t.Fatalf("first open produced %+v, %+v, want %+v with a persistence and reply", got, observed, want)
			}
			stored := observed.persist.Session
			if !stored.Opened || stored.Inflight || stored.Seq != s.Seq {
				t.Fatalf("durable open snapshot = %+v", stored)
			}
			afterRepeat, effects := step(got, ev, now, p)
			observed = inspectStepEffects(t, effects)
			if afterRepeat != got || observed.persist != nil || observed.reply == nil || observed.reply.Status != http.StatusOK {
				t.Fatalf("repeated open produced %+v, %+v", afterRepeat, observed)
			}
			if state == StateVerifying {
				check := stepTestEvent(eventCheckResult, s)
				check.CheckOutcome = verifier.Pass
				next, effects := step(afterRepeat, check, now, p)
				requireStepDecision(t, s, next, now, DecisionApprove, ReasonVerified, inspectStepEffects(t, effects))
			}
		})
	}
}

func TestStepReportDuringCheckReturnsConflict(t *testing.T) {
	s, now, p := stepTestSession(StateVerifying)
	got, effects := step(s, stepTestEvent(eventReport, s), now, p)
	observed := inspectStepEffects(t, effects)
	if got != s || observed.persist != nil || observed.send != nil || observed.reply == nil ||
		observed.reply.Kind != replyReport || observed.reply.Status != http.StatusConflict || len(observed.metrics) == 0 {
		t.Fatalf("inflight report produced %+v, %+v", got, observed)
	}
}

func TestStepDecidingAndClosedAPIRepliesIgnoreAttempt(t *testing.T) {
	for _, tc := range []struct {
		kind               eventKind
		reply              replyKind
		approvalInProgress string
	}{
		{eventOpen, replyOpen, "approved"},
		{eventSubmit, replySubmit, "processing"},
		{eventReport, replyReport, "processing"},
	} {
		for _, terminal := range []struct {
			name     string
			state    State
			decision Decision
			result   Result
			reply    string
		}{
			{"deciding_approve", StateDeciding, DecisionApprove, "", tc.approvalInProgress},
			{"deciding_decline", StateDeciding, DecisionDecline, "", "declined"},
			{"deciding_queue", StateDeciding, DecisionQueue, "", "queued"},
			{"closed_approved", StateClosed, "", ResultApproved, "approved"},
			{"closed_declined", StateClosed, "", ResultDeclined, "declined"},
			{"closed_queued", StateClosed, "", ResultQueued, "queued"},
			{"closed_missed", StateClosed, "", ResultMissed, "expired"},
			{"closed_bot_lost_rights", StateClosed, "", ResultBotLostRights, "error"},
		} {
			t.Run(fmt.Sprintf("%v/%s", tc.kind, terminal.name), func(t *testing.T) {
				s, now, p := stepTestSession(terminal.state)
				s.Decision, s.Result = terminal.decision, terminal.result
				ev := stepTestEvent(tc.kind, s)
				ev.Attempt = -1
				got, effects := step(s, ev, now, p)
				observed := inspectStepEffects(t, effects)
				if got != s || len(effects) != 1 || observed.reply == nil || observed.reply.Kind != tc.reply ||
					observed.reply.Status != http.StatusOK || observed.reply.Result != terminal.reply {
					t.Fatalf("reply = %+v with state %+v, want %s", observed.reply, got, terminal.reply)
				}
				if tc.kind == eventOpen && observed.reply.State != terminal.state {
					t.Fatalf("open reply state = %q, want %q", observed.reply.State, terminal.state)
				}
			})
		}
	}
}

func TestStepDiscardsStaleCompletionsAndTimers(t *testing.T) {
	for _, tc := range []struct {
		name  string
		kind  eventKind
		state State
	}{
		{"present_result", eventP0Result, StatePresenting},
		{"answer_result", eventAnswerResult, StateDeciding},
		{"fallback_result", eventFallbackResult, StateDeciding},
		{"member_result", eventMemberResult, StateDeciding},
		{"check_result", eventCheckResult, StateVerifying},
		{"resend", eventResend, StateDeciding},
		{"expiry", eventExpire, StatePresented},
	} {
		for _, identity := range []string{"older", "other_query"} {
			t.Run(tc.name+"/"+identity, func(t *testing.T) {
				s, now, p := stepTestSession(tc.state)
				ev := stepTestEvent(tc.kind, s)
				ev.SendResult.Outcome.Class, ev.CheckOutcome = telegram.OK, verifier.Pass
				switch {
				case identity == "other_query":
					ev.QueryID = "other"
				case tc.kind == eventExpire:
					ev.For = ev.For.Add(-time.Second)
				default:
					ev.Seq--
				}
				got, effects := step(s, ev, now, p)
				requireStepIgnored(t, s, got, inspectStepEffects(t, effects))
			})
		}
	}
}

func TestStepRecoveryResumesOnlyLivePhases(t *testing.T) {
	for _, tc := range []struct {
		name     string
		start    State
		pre      bool
		removed  bool
		elapsed  time.Duration
		finish   State
		result   Result
		method   string
		deadline bool
		persist  bool
		schedule bool
	}{
		{name: "presenting_before_window", start: StatePresenting, finish: StatePresenting, method: "sendChatJoinRequestWebApp", deadline: true},
		{name: "presenting_at_window", start: StatePresenting, elapsed: 7 * time.Second, finish: StatePresenting, method: "sendChatJoinRequestWebApp", deadline: true},
		{name: "presenting_after_window", start: StatePresenting, elapsed: 7*time.Second + time.Nanosecond, finish: StatePresented, persist: true, schedule: true},
		{name: "presented_expired", start: StatePresented, elapsed: time.Second, finish: StatePresented, schedule: true},
		{name: "verifying_expired", start: StateVerifying, elapsed: time.Second, finish: StatePresented, schedule: true},
		{name: "pre_decision_inside_window", start: StateDeciding, pre: true, finish: StateDeciding, method: "answerChatJoinRequestQuery", deadline: true},
		{name: "pre_decision_after_window", start: StateDeciding, pre: true, elapsed: 8 * time.Second, finish: StateClosed, result: ResultMissed},
		{name: "decision_after_one_hour", start: StateDeciding, elapsed: 2 * time.Hour, finish: StateDeciding, method: "answerChatJoinRequestQuery"},
		{name: "removed_chat_stops_p0", start: StatePresenting, removed: true, finish: StateClosed, result: ResultChatClosed},
		{name: "removed_chat_stops_verification", start: StateVerifying, removed: true, finish: StateClosed, result: ResultChatClosed},
		{name: "removed_chat_stops_decision", start: StateDeciding, removed: true, finish: StateClosed, result: ResultChatClosed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, now, p := stepTestSession(tc.start)
			now = now.Add(tc.elapsed)
			if tc.pre {
				s.Deadline = time.Time{}
			}
			ev := stepTestEvent(eventRecover, s)
			ev.ChatRemoved = tc.removed
			got, effects := step(s, ev, now, p)
			observed := inspectStepEffects(t, effects)
			if tc.result != "" {
				requireStepClosed(t, s, got, now, observed, tc.result)
				return
			}
			if got.State != tc.finish || got.Seq != s.Seq+1 || got.Inflight || got.DecidingSince != s.DecidingSince ||
				(got.P0Ambiguous != (tc.start == StatePresenting)) || got.Result != "" {
				t.Fatalf("recovered session = %+v, want %q at sequence %d", got, tc.finish, s.Seq+1)
			}
			wantDeadline := s.Deadline
			if tc.start == StatePresenting && tc.finish == StatePresented {
				wantDeadline = now.Add(p.Timeout)
			}
			if !got.Deadline.Equal(wantDeadline) || (observed.persist != nil) != tc.persist ||
				(observed.schedule != nil) != tc.schedule || (observed.send != nil) != (tc.method != "") {
				t.Fatalf("recovered session or effects differ: %+v, %+v", got, observed)
			}
			if tc.persist && observed.persist.Session != got {
				t.Fatalf("recovered persistence = %+v, want %+v", observed.persist.Session, got)
			}
			if tc.schedule {
				requireStepExpiry(t, observed.schedule, got)
			}
			if tc.method != "" {
				if tc.deadline {
					requireStepSend(t, observed.send, got, tc.method, sender.Deadline, s.PresentBy)
				} else {
					requireStepSend(t, observed.send, got, tc.method, sender.Decision, time.Time{})
				}
			}
		})
	}
}

func TestStepRemovalAndAbandonmentCloseFromEveryActiveState(t *testing.T) {
	for _, state := range []State{StatePresenting, StatePresented, StateVerifying, StateDeciding} {
		for _, tc := range []struct {
			name       string
			kind       eventKind
			result     Result
			bestEffort bool
		}{
			{"chat_removed", eventChatRemoved, ResultChatClosed, false},
			{"abandoned_after_write_failures", eventAbandon, ResultError, true},
		} {
			t.Run(string(state)+"/"+tc.name, func(t *testing.T) {
				s, now, p := stepTestSession(state)
				got, effects := step(s, stepTestEvent(tc.kind, s), now, p)
				observed := inspectStepEffects(t, effects)
				requireStepClosed(t, s, got, now, observed, tc.result)
				if observed.persist.BestEffort != tc.bestEffort {
					t.Fatalf("closure persistence = %+v, want best effort %t", observed.persist, tc.bestEffort)
				}
			})
		}
	}
}

func TestStepPersistenceAndReplySnapshotsAreIndependent(t *testing.T) {
	s, now, p := stepTestSession(StatePresenting)
	ev := stepTestEvent(eventSubmit, s)
	next, effects := step(s, ev, now, p)
	first := inspectStepEffects(t, effects)
	_, repeatedEffects := step(s, ev, now, p)
	repeated := inspectStepEffects(t, repeatedEffects)
	first.persist.Session.QueryID = "changed persistence"
	first.reply.Check.QueryID = "changed grant"
	if next.QueryID != s.QueryID || repeated.persist.Session.QueryID != s.QueryID ||
		repeated.reply.Check.QueryID != s.QueryID {
		t.Fatal("changing an effect altered another transition or the surrounding session")
	}
}

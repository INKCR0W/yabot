package guard

import (
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"reflect"
	"testing"
	"time"

	"github.com/a0love/yabot/internal/platform/sender"
	"github.com/a0love/yabot/internal/platform/telegram"
	"github.com/a0love/yabot/internal/verifier"
)

type modelInput struct {
	event  event
	at     time.Time
	policy policy
}

type modelHistory struct {
	initial Session
	inputs  []modelInput
}

type modelRecord struct {
	input      modelInput
	state      State
	decision   Decision
	reason     Reason
	clientErr  string
	result     Result
	opened     bool
	ambiguous  bool
	present    bool
	latency    bool
	recovered  bool
	useAttempt bool
	save       bool
	bestEffort bool
	method     string
	timer      eventKind
	shown      bool
	settled    bool
	reply      replyKind
	status     int
	report     reportKind
	metric     metricEffect
	missed     string
}

// Replay accepted facts from the full input history so the oracle never retains an FSM snapshot.
func (m *modelHistory) replay(input modelInput) (Session, []effect) {
	m.inputs = append(m.inputs, input)
	records := make([]modelRecord, 0, len(m.inputs))
	var before Session
	for _, event := range m.inputs {
		before = modelProject(m.initial, records)
		records = append(records, modelInterpret(before, event))
	}
	after := modelProject(m.initial, records)
	return after, modelEffects(before, after, records[len(records)-1])
}

func modelProject(initial Session, records []modelRecord) Session {
	view := initial
	for _, record := range records {
		changed := record.state != "" && record.state != view.State
		if changed || record.method != "" || record.recovered || record.reply == replyGrant {
			view.Seq++
		}
		if record.state != "" {
			view.State = record.state
		}
		if record.decision != "" {
			view.Decision = record.decision
			view.DecidingSince = record.input.at.Round(0)
		}
		if record.reason != "" {
			view.Reason = record.reason
		}
		if record.clientErr != "" {
			view.ClientError = record.clientErr
		}
		if record.result != "" {
			view.Result = record.result
		}
		if record.present {
			view.Deadline = record.input.at.Add(record.input.policy.Timeout)
		}
		if record.useAttempt {
			view.Attempts++
		}
		view.Opened = view.Opened || record.opened
		view.P0Ambiguous = view.P0Ambiguous || record.ambiguous
	}
	view.Inflight = view.State == StateVerifying
	return view
}

func modelInterpret(view Session, input modelInput) modelRecord {
	rec := modelRecord{input: input}
	e := input.event
	switch e.Kind {
	case eventOpen, eventSubmit, eventReport:
		rec.api(view)
		return rec
	case eventP0Result, eventAnswerResult, eventFallbackResult, eventMemberResult, eventCheckResult, eventCooldownNoticeResult, eventResend:
		if e.QueryID != view.QueryID || e.Seq != view.Seq {
			rec.metric = modelMetric("yabot_guard_stale_event_total", "", slog.LevelInfo)
			return rec
		}
	case eventExpire:
		if e.QueryID != view.QueryID || !e.For.Equal(view.Deadline) {
			rec.metric = modelMetric("yabot_guard_stale_event_total", "", slog.LevelInfo)
			return rec
		}
	}

	switch {
	case view.State == StateClosed:
		rec.invalid()
	case rec.input.policy.Blacklisted && (e.Kind == eventCheckResult && view.State == StateVerifying ||
		e.Kind == eventExpire && view.State == StatePresented ||
		e.Kind == eventP0Result && view.State == StatePresenting && e.SendResult.Dropped != sender.Shutdown):
		rec.declineBlacklisted(view)
	case e.Kind == eventChatRemoved:
		rec.close(ResultChatClosed)
	case e.Kind == eventAbandon:
		rec.close(ResultError)
		rec.bestEffort = true
		rec.metric = modelMetric("yabot_guard_abandoned_total", "", slog.LevelError)
	case e.Kind == eventRecover:
		rec.recover(view)
	case e.Kind == eventBlacklisted:
		if view.State != StateDeciding {
			rec.declineBlacklisted(view)
		}
	case view.State == StatePresenting && e.Kind == eventP0Result:
		rec.ambiguous = e.SendResult.Dropped != sender.Shutdown && e.SendResult.Ambiguous
		rec.botResult(view)
	case view.State == StateDeciding && (e.Kind == eventAnswerResult || e.Kind == eventFallbackResult):
		rec.botResult(view)
	case view.State == StateDeciding && e.Kind == eventMemberResult:
		rec.memberResult()
	case view.State == StateDeciding && e.Kind == eventCooldownNoticeResult:
		rec.method = "answerChatJoinRequestQuery"
		reason := e.SendResult.Outcome.Class.String()
		if e.SendResult.Dropped != 0 {
			reason = string(modelReadBotResult(e.SendResult))
		}
		rec.metric = modelMetric("yabot_guard_cooldown_notice_total", reason, slog.LevelInfo)
	case view.State == StateDeciding && e.Kind == eventResend && !view.Deadline.IsZero():
		rec.method = "answerChatJoinRequestQuery"
	case view.State == StateVerifying && e.Kind == eventCheckResult:
		rec.checked(view)
	case view.State == StatePresented && e.Kind == eventExpire:
		rec.timeout(view, false)
	default:
		rec.invalid()
	}
	return rec
}

func (r *modelRecord) api(view Session) {
	r.reply = replyOpen
	switch r.input.event.Kind {
	case eventSubmit:
		r.reply = replySubmit
	case eventReport:
		r.reply = replyReport
	}
	r.status = http.StatusOK
	if view.QueryID != r.input.event.QueryID {
		r.status = http.StatusNotFound
		r.metric = modelMetric("yabot_guard_not_found_total", "", slog.LevelInfo)
		return
	}
	if view.State == StateClosed || view.State == StateDeciding {
		return
	}
	if r.input.policy.Blacklisted {
		r.declineBlacklisted(view)
		return
	}
	if view.State == StatePresented && !r.input.at.Before(view.Deadline) {
		r.timeout(view, false)
		return
	}
	if r.reply == replyOpen {
		r.opened = !view.Opened
		r.save = r.opened
		if view.State == StatePresenting {
			r.show()
			r.latency = true
		}
		return
	}
	if view.Inflight || int(view.Attempts)+1 != r.input.event.Attempt {
		r.status = http.StatusConflict
		r.metric = modelMetric("yabot_guard_conflict_total", "", slog.LevelInfo)
		return
	}
	if view.State == StatePresenting {
		r.show()
		r.latency = true
	}
	if r.reply == replySubmit {
		r.reply = replyGrant
		r.status = 0
		r.state = StateVerifying
		return
	}
	r.timer = 0
	r.decideShown(r.input.policy.OnClientFail, ReasonClientFailed)
	r.clientErr = r.input.event.ClientError
}

func (r *modelRecord) show() {
	r.state = StatePresented
	r.present = true
	r.save = true
	r.timer = eventExpire
}

func (r *modelRecord) close(result Result) {
	r.state = StateClosed
	r.result = result
	r.save = true
}

func (r *modelRecord) decide(decision Decision, reason Reason) {
	r.state = StateDeciding
	r.decision = decision
	r.reason = reason
	r.save = true
	r.method = "answerChatJoinRequestQuery"
}

// decideShown records a decision the user is watching; its answer waits for the display timer.
func (r *modelRecord) decideShown(decision Decision, reason Reason) {
	r.decide(decision, reason)
	r.method = ""
	r.timer = eventResend
	r.shown = true
}

// timeout decides by the timeout policy; shown is set when a late check result reaches a watching user.
func (r *modelRecord) timeout(view Session, shown bool) {
	switch {
	case view.P0Ambiguous && !view.Opened:
		r.close(ResultMissed)
		r.missed = "p0_unopened"
	case shown:
		r.decideShown(r.input.policy.OnTimeout, ReasonTimeout)
	default:
		r.decide(r.input.policy.OnTimeout, ReasonTimeout)
	}
}

func (r *modelRecord) declineBlacklisted(view Session) {
	r.present = view.State == StatePresenting
	r.decide(DecisionDecline, ReasonBlacklisted)
	r.settled = view.Inflight
}

func (r *modelRecord) invalid() {
	r.metric = modelMetric("yabot_guard_ignored_event_total", "", slog.LevelInfo)
}

func (r *modelRecord) recover(view Session) {
	r.recovered = true
	afterWindow := r.input.at.After(view.PresentBy)
	switch {
	case r.input.event.ChatRemoved:
		r.close(ResultChatClosed)
	case r.input.policy.Blacklisted && view.State != StateDeciding:
		r.declineBlacklisted(view)
	case view.State == StatePresenting:
		r.ambiguous = true
		if afterWindow {
			r.show()
		} else {
			r.method = "sendChatJoinRequestWebApp"
		}
	case view.State == StateDeciding:
		if view.Deadline.IsZero() && afterWindow {
			r.close(ResultMissed)
			r.missed = "present_by"
		} else {
			r.method = "answerChatJoinRequestQuery"
		}
	default:
		r.state = StatePresented
		r.timer = eventExpire
	}
}

func (r *modelRecord) checked(view Session) {
	policy := r.input.policy
	switch r.input.event.CheckOutcome {
	case verifier.Pass:
		if r.input.event.AdReason != "" && policy.OnAdProfile != DecisionApprove {
			r.decideShown(policy.OnAdProfile, r.input.event.AdReason)
			r.reply = replyCheck
			r.status = http.StatusOK
			return
		}
		r.decide(DecisionApprove, ReasonVerified)
		r.reply = replyAwaitApproval
	case verifier.Fail:
		r.decideShown(policy.OnFail, ReasonVerifyFailed)
		r.reply = replyCheck
		r.status = http.StatusOK
	case verifier.Retry:
		r.useAttempt = true
		switch {
		case !r.input.event.CheckedAt.Before(view.Deadline):
			r.timeout(view, true)
		case int(view.Attempts)+1 < policy.MaxAttempts:
			if r.input.at.Before(view.Deadline) {
				r.state = StatePresented
				r.save = true
			} else {
				r.timeout(view, true)
			}
		case r.input.event.VerifierError:
			r.decideShown(policy.OnClientFail, ReasonVerifierError)
		default:
			r.decideShown(policy.OnFail, ReasonAttemptsExhausted)
		}
		if r.result == "" {
			r.reply = replyCheck
			r.status = http.StatusOK
		}
	default:
		r.invalid()
	}
}

type modelBotOutcome string

const (
	modelDeliveryOK       modelBotOutcome = "ok"
	modelRequestMissing   modelBotOutcome = "missing"
	modelAlreadyMember    modelBotOutcome = "already_member"
	modelChatGone         modelBotOutcome = "chat_gone"
	modelMissingRights    modelBotOutcome = "missing_rights"
	modelMigrated         modelBotOutcome = "migrated"
	modelForbidden        modelBotOutcome = "forbidden"
	modelQueryExpired     modelBotOutcome = "query_expired"
	modelDeliveryRetry    modelBotOutcome = "retry"
	modelDeadlineExceeded modelBotOutcome = "expired"
	modelSenderBusy       modelBotOutcome = "busy"
	modelSenderStopped    modelBotOutcome = "shutdown"
	modelUnexpected       modelBotOutcome = "unexpected"
)

func modelReadBotResult(result sender.Result) modelBotOutcome {
	drops := map[sender.DropReason]modelBotOutcome{
		sender.Expired: modelDeadlineExceeded, sender.Busy: modelSenderBusy, sender.Shutdown: modelSenderStopped,
	}
	classes := map[telegram.Class]modelBotOutcome{
		telegram.OK: modelDeliveryOK, telegram.Retry: modelDeliveryRetry,
		telegram.Permission: modelMissingRights, telegram.Migrated: modelMigrated, telegram.Forbidden: modelForbidden,
	}
	reasons := map[telegram.Reason]modelBotOutcome{
		telegram.RequestMissing: modelRequestMissing, telegram.AlreadyParticipant: modelAlreadyMember,
		telegram.ChatGone: modelChatGone, telegram.QueryExpired: modelQueryExpired,
	}
	switch {
	case result.Dropped != 0:
		if outcome := drops[result.Dropped]; outcome != "" {
			return outcome
		}
	case result.Outcome.Class == telegram.Done:
		if outcome := reasons[result.Outcome.Reason]; outcome != "" {
			return outcome
		}
	default:
		if outcome := classes[result.Outcome.Class]; outcome != "" {
			return outcome
		}
	}
	return modelUnexpected
}

func (r *modelRecord) botResult(view Session) {
	result := r.input.event.SendResult
	outcome := modelReadBotResult(result)
	switch outcome {
	case modelRequestMissing:
		if view.State == StatePresenting {
			r.close(ResultWithdrawn)
		} else {
			r.method = "getChatMember"
		}
	case modelAlreadyMember:
		r.close(ResultApproved)
	case modelChatGone:
		r.close(ResultChatClosed)
		r.report = reportPermissionLost
	case modelMissingRights:
		r.close(ResultBotLostRights)
		r.report = reportPermissionLost
	case modelMigrated:
		r.close(ResultChatClosed)
		r.report = reportMigrated
	default:
		if view.State == StatePresenting {
			r.presentResult(view, outcome)
		} else {
			r.answerResult(view, outcome)
		}
	}
}

func (r *modelRecord) memberResult() {
	e := r.input.event
	outcome := modelReadBotResult(e.SendResult)
	switch {
	case outcome == modelSenderStopped:
		r.metric = modelMetric("yabot_guard_member_check_total", "shutdown", slog.LevelInfo)
	case outcome == modelDeliveryOK && e.Joined:
		r.close(ResultApproved)
		r.reason = ReasonAdminHandled
	case outcome == modelDeliveryOK:
		r.close(ResultWithdrawn)
	default:
		r.close(ResultWithdrawn)
		switch outcome {
		case modelMissingRights, modelChatGone:
			r.report = reportPermissionLost
		case modelMigrated:
			r.report = reportMigrated
		}
		reason := e.SendResult.Outcome.Class.String()
		if e.SendResult.Dropped != 0 {
			reason = string(outcome)
		}
		r.metric = modelMetric("yabot_guard_member_check_total", reason, slog.LevelInfo)
		if outcome == modelUnexpected {
			r.metric.Level = slog.LevelError
		}
	}
}

func modelOutcomeReason(outcome modelBotOutcome, result sender.Result) string {
	switch {
	case outcome != modelUnexpected:
		return string(outcome)
	case result.Dropped != 0:
		return "unknown_drop"
	case result.Outcome.Class == telegram.Done:
		return "unexpected_done"
	default:
		return result.Outcome.Class.String()
	}
}

func (r *modelRecord) presentResult(view Session, outcome modelBotOutcome) {
	reason := modelOutcomeReason(outcome, r.input.event.SendResult)
	r.metric = modelMetric("yabot_guard_p0_result_total", reason, slog.LevelInfo)
	if outcome == modelUnexpected || outcome == modelForbidden {
		r.metric.Level = slog.LevelError
	}
	switch {
	case outcome == modelDeliveryOK:
		r.show()
		r.latency = true
		r.metric = metricEffect{}
	case outcome == modelSenderStopped:
	case outcome == modelForbidden:
		r.close(ResultError)
	case view.P0Ambiguous || r.ambiguous:
		r.show()
	default:
		r.close(ResultMissed)
		r.missed = reason
	}
}

func (r *modelRecord) answerResult(view Session, outcome modelBotOutcome) {
	pre := view.Deadline.IsZero()
	reason := modelOutcomeReason(outcome, r.input.event.SendResult)
	switch outcome {
	case modelSenderStopped:
		r.metric = modelMetric("yabot_guard_answer_result_total", reason, slog.LevelInfo)
	case modelDeliveryOK:
		r.close(modelDecisionResult(view.Decision))
	case modelQueryExpired:
		switch {
		case pre:
			r.close(ResultMissed)
			r.missed = reason
		case r.input.event.Kind == eventAnswerResult && view.Decision == DecisionApprove:
			r.method = "approveChatJoinRequest"
		case r.input.event.Kind == eventAnswerResult && view.Decision == DecisionDecline:
			r.method = "declineChatJoinRequest"
		default:
			r.close(ResultExpired)
		}
		if r.method != "" {
			r.metric = modelMetric("yabot_guard_fallback_total", string(view.Decision), slog.LevelInfo)
		}
	case modelDeliveryRetry, modelSenderBusy, modelDeadlineExceeded:
		switch {
		case pre:
			r.close(ResultMissed)
			r.missed = reason
		case outcome == modelDeadlineExceeded:
			r.close(ResultError)
			r.metric = modelMetric("yabot_guard_answer_result_total", reason, slog.LevelError)
		case outcome == modelSenderBusy || r.input.at.Add(30*time.Second).Before(view.DecidingSince.Add(time.Hour)):
			r.timer = eventResend
			r.metric = modelMetric("yabot_guard_answer_result_total", reason, slog.LevelInfo)
		default:
			r.close(ResultError)
			r.metric = modelMetric("yabot_guard_answer_result_total", "retry_window", slog.LevelError)
		}
	default:
		r.close(ResultError)
		r.metric = modelMetric("yabot_guard_answer_result_total", reason, slog.LevelError)
	}
}

func modelDecisionResult(decision Decision) Result {
	switch decision {
	case DecisionApprove:
		return ResultApproved
	case DecisionDecline:
		return ResultDeclined
	default:
		return ResultQueued
	}
}

func modelResultText(result Result) string {
	switch result {
	case ResultApproved, ResultDeclined, ResultQueued:
		return string(result)
	case ResultExpired, ResultMissed, ResultWithdrawn, ResultSuperseded, ResultChatClosed:
		return "expired"
	default:
		return "error"
	}
}

func modelMetric(name, reason string, level slog.Level) metricEffect {
	return metricEffect{Name: name, Reason: reason, Level: level}
}

func modelEffects(before, after Session, rec modelRecord) []effect {
	var effects []effect
	if rec.save {
		row := after
		if row.Inflight {
			row.State = StatePresented
			row.Inflight = false
		}
		persist := persistEffect{Session: row, BestEffort: rec.bestEffort}
		if rec.result != "" {
			persist.At = rec.input.at
		}
		effects = append(effects, effect{Persist: &persist})
	}
	if rec.method == "getChatMember" {
		effects = append(effects, effect{Send: &sendEffect{Method: rec.method, Class: sender.Background,
			Chat: after.Chat, User: after.User, QueryID: after.QueryID, Seq: after.Seq}})
	} else if rec.method != "" {
		send := sendEffect{Method: rec.method, Class: sender.Decision, Chat: after.Chat, User: after.User,
			QueryID: after.QueryID, Seq: after.Seq, Decision: after.Decision}
		if after.Deadline.IsZero() {
			send.Class, send.Deadline = sender.Deadline, after.PresentBy
		}
		effects = append(effects, effect{Send: &send})
	}
	switch rec.timer {
	case eventExpire:
		effects = append(effects, effect{ScheduleAt: &scheduleAtEffect{
			Kind: eventExpire, At: after.Deadline, QueryID: after.QueryID,
		}})
	case eventResend:
		delay := 30 * time.Second
		if rec.shown {
			delay = 3 * time.Second
			if after.Decision == DecisionDecline && (after.Reason == ReasonAdName || after.Reason == ReasonAdBio) {
				delay = 6 * time.Second
			}
		}
		effects = append(effects, effect{ScheduleAt: &scheduleAtEffect{
			Kind: eventResend, At: rec.input.at.Add(delay), QueryID: after.QueryID, Seq: after.Seq,
		}})
	}
	latency := effect{Metric: &metricEffect{
		Name: "yabot_guard_present_latency_seconds", Duration: rec.input.at.Sub(before.RecvAt),
	}}
	if rec.latency && rec.reply != replyReport {
		effects = append(effects, latency)
	}
	if rec.settled {
		effects = append(effects, effect{Reply: &replyEffect{
			Kind: replyCheck, Status: http.StatusOK, Seq: before.Seq, Result: "declined",
		}})
	}
	if rec.reply != 0 && rec.result == "" {
		effects = append(effects, effect{Reply: modelReply(before, after, rec)})
	}
	if rec.latency && rec.reply == replyReport {
		effects = append(effects, latency)
	}
	if rec.result != "" {
		effects = append(effects, effect{Metric: &metricEffect{Name: "yabot_guard_closed_total", Result: rec.result}})
	}
	if rec.result == ResultMissed {
		effects = append(effects, effect{Notice: &noticeEffect{Kind: "guard_missed"}})
	}
	if rec.report != 0 {
		effects = append(effects, effect{Report: &reportEffect{
			Kind: rec.report, Chat: after.Chat, MigrateTo: rec.input.event.SendResult.Outcome.MigrateTo,
		}})
	}
	if rec.missed != "" {
		effects = append(effects, effect{Metric: &metricEffect{Name: "yabot_guard_missed_total", Reason: rec.missed}})
	}
	if rec.metric.Name != "" {
		effects = append(effects, effect{Metric: &rec.metric})
	}
	if rec.reply != 0 && rec.result != "" {
		effects = append(effects, effect{Reply: modelReply(before, after, rec)})
	}
	return effects
}

func modelReply(before, after Session, rec modelRecord) *replyEffect {
	reply := replyEffect{Kind: rec.reply, Status: rec.status}
	if rec.status >= http.StatusBadRequest {
		return &reply
	}
	switch rec.reply {
	case replyOpen:
		reply.State = after.State
		if after.State != StateClosed {
			reply.Deadline = after.Deadline
			reply.Attempt = int(after.Attempts) + 1
		}
	case replyGrant:
		reply.Check = verifier.CheckInput{
			ChatID: after.Chat, UserID: after.User, QueryID: after.QueryID, Seq: after.Seq, ReceivedAt: after.RecvAt,
		}
	case replyCheck, replyAwaitApproval:
		reply.Seq = before.Seq
	}
	switch {
	case after.State == StateClosed:
		reply.Result = modelResultText(after.Result)
	case after.State == StateDeciding && rec.reply != replyAwaitApproval:
		reply.Result = modelResultText(modelDecisionResult(after.Decision))
		if after.Decision == DecisionApprove && rec.reply != replyOpen {
			reply.Result = "processing"
		}
		reply.AdProfile = (rec.reply == replyCheck || rec.reply == replySubmit) && after.Decision == DecisionDecline &&
			(after.Reason == ReasonAdName || after.Reason == ReasonAdBio)
	case after.State == StatePresented && rec.reply == replyCheck:
		reply.Result = "retry"
		reply.Attempt = int(after.Attempts) + 1
	}
	return &reply
}

func TestStepAgainstEventHistory(t *testing.T) {
	for _, seed := range []uint64{434113, 558091, 831703, 1761013} {
		t.Run(fmt.Sprintf("seed_%d", seed), func(t *testing.T) {
			rng := rand.New(rand.NewPCG(seed, seed^78031))
			base := time.Date(2026, time.November, 12, 13, 0, 0, 0, time.UTC)
			for sequence := range 300 {
				start := modelInitialSession(rng, base, sequence)
				history := modelHistory{initial: start}
				actual, expected := start, start
				committed := start
				if committed.Inflight {
					committed.State, committed.Inflight = StatePresented, false
				}
				now := base
				for index := range 24 {
					input := modelRandomInput(rng, expected, now)
					now = input.at
					wantSession, wantEffects := history.replay(input)
					gotSession, gotEffects := step(actual, input.event, input.at, input.policy)
					if wantSession != gotSession || !reflect.DeepEqual(wantEffects, gotEffects) {
						t.Fatalf("sequence %d step %d input %+v from %+v\nsession got  %+v\nsession want %+v\neffects got  %v\neffects want %v",
							sequence, index, input, expected, gotSession, wantSession, modelDescribeEffects(gotEffects), modelDescribeEffects(wantEffects))
					}
					modelCheckInvariants(t, actual, gotSession, input, gotEffects, &committed)
					actual, expected = gotSession, wantSession
				}
			}
		})
	}
}

func modelInitialSession(rng *rand.Rand, now time.Time, sequence int) Session {
	states := []State{StatePresenting, StatePresented, StateVerifying, StateDeciding, StateDeciding}
	decisions := []Decision{DecisionApprove, DecisionDecline, DecisionQueue}
	recvAt := now.Add(-2 * time.Second)
	s := Session{
		Chat: -125436, User: 163494, QueryID: fmt.Sprintf("query_%d", sequence),
		ReqDate: recvAt.Unix(), UpdateID: int64(sequence), RecvAt: recvAt, PresentBy: recvAt.Add(7 * time.Second),
		State: states[sequence%len(states)], Seq: uint32(10 + sequence),
	}
	switch s.State {
	case StatePresenting:
		s.P0Ambiguous = rng.IntN(2) == 0
	case StatePresented, StateVerifying:
		s.Opened, s.P0Ambiguous = rng.IntN(2) == 0, rng.IntN(2) == 0
		s.Inflight = s.State == StateVerifying
		s.Attempts = uint8(rng.IntN(4))
		s.Deadline = now.Add(time.Duration(rng.IntN(5)+1) * time.Second)
	case StateDeciding:
		s.Decision = decisions[rng.IntN(len(decisions))]
		s.Reason = ReasonBlacklisted
		s.DecidingSince = now.Add(-time.Second)
		if sequence%len(states) == 4 {
			s.Reason = ReasonTimeout
			s.Deadline = now.Add(-2 * time.Second)
		}
	}
	return s
}

func modelRandomInput(rng *rand.Rand, state Session, previous time.Time) modelInput {
	events := []eventKind{
		eventOpen, eventOpen, eventSubmit, eventSubmit, eventReport, eventP0Result,
		eventAnswerResult, eventFallbackResult, eventMemberResult, eventCheckResult, eventExpire, eventCooldownNoticeResult, eventResend, eventRecover,
	}
	switch state.State {
	case StatePresenting:
		events = append(events, eventP0Result, eventP0Result, eventRecover)
	case StatePresented:
		events = append(events, eventSubmit, eventSubmit, eventExpire)
	case StateVerifying:
		events = append(events, eventCheckResult, eventCheckResult, eventCheckResult, eventExpire)
	case StateDeciding:
		events = append(events, eventAnswerResult, eventAnswerResult, eventFallbackResult, eventMemberResult, eventCooldownNoticeResult, eventResend)
	}
	if rng.IntN(9) == 0 {
		events = append(events, eventChatRemoved, eventAbandon, eventBlacklisted)
	}
	kind := events[rng.IntN(len(events))]
	event := event{Kind: kind, QueryID: state.QueryID, Seq: state.Seq, Attempt: int(state.Attempts) + 1, For: state.Deadline}
	if rng.IntN(12) == 0 {
		event.QueryID = "some_other_query"
	}
	if rng.IntN(8) == 0 {
		event.Seq--
	}
	if rng.IntN(4) == 0 {
		event.Attempt += 1
	}
	if rng.IntN(5) == 0 {
		event.For = state.Deadline.Add(-time.Second)
	}
	switch kind {
	case eventReport:
		event.ClientError = []string{"600010", "widget_timeout", "other"}[rng.IntN(3)]
	case eventCheckResult:
		check := []verifier.Outcome{verifier.Pass, verifier.Fail, verifier.Retry, verifier.Retry, verifier.Retry}
		event.CheckOutcome = check[rng.IntN(len(check))]
		event.VerifierError = event.CheckOutcome == verifier.Retry && rng.IntN(2) == 0
		if event.CheckOutcome == verifier.Pass {
			event.AdReason = []Reason{"", ReasonAdName, ReasonAdBio}[rng.IntN(3)]
		}
	case eventP0Result, eventAnswerResult, eventFallbackResult, eventCooldownNoticeResult:
		event.SendResult = modelRandomBotResult(rng)
	case eventMemberResult:
		event.SendResult = modelRandomBotResult(rng)
		if rng.IntN(2) == 0 {
			event.SendResult = sender.Result{Outcome: telegram.Outcome{Class: telegram.OK}}
		}
		event.Joined = rng.IntN(2) == 0
	case eventRecover:
		event.ChatRemoved = rng.IntN(10) == 0
	}
	choices := []Decision{DecisionQueue, DecisionDecline}
	policy := policy{
		Blacklisted: rng.IntN(4) == 0,
		Timeout:     time.Duration(1+rng.IntN(9)) * time.Second, MaxAttempts: 1 + rng.IntN(5),
		OnFail: choices[rng.IntN(2)], OnTimeout: choices[rng.IntN(2)], OnClientFail: choices[rng.IntN(2)],
		OnAdProfile: []Decision{DecisionApprove, DecisionQueue, DecisionDecline}[rng.IntN(3)],
	}
	at := modelRandomTime(rng, state, previous)
	if kind == eventCheckResult {
		event.CheckedAt = at.Add(-time.Duration(rng.IntN(3)) * time.Millisecond)
	}
	return modelInput{event: event, at: at, policy: policy}
}

func modelRandomTime(rng *rand.Rand, state Session, previous time.Time) time.Time {
	boundaries := []time.Time{state.PresentBy, state.Deadline, previous.Add(30 * time.Second)}
	if !state.DecidingSince.IsZero() {
		boundaries = append(boundaries, state.DecidingSince.Add(time.Hour-30*time.Second), state.DecidingSince.Add(time.Hour))
	}
	var candidates []time.Time
	for _, boundary := range boundaries {
		if boundary.IsZero() {
			continue
		}
		for _, delta := range []time.Duration{-time.Millisecond, 0, time.Millisecond} {
			candidate := boundary.Add(delta)
			if !candidate.Before(previous) {
				candidates = append(candidates, candidate)
			}
		}
	}
	if rng.IntN(5) < 3 && len(candidates) > 0 {
		return candidates[rng.IntN(len(candidates))]
	}
	return previous.Add(time.Duration(rng.IntN(201)) * time.Millisecond)
}

func modelRandomBotResult(rng *rand.Rand) sender.Result {
	outcomes := []telegram.Outcome{
		{Class: telegram.OK}, {Class: telegram.Retry}, {Class: telegram.Retry},
		{Class: telegram.Done, Reason: telegram.QueryExpired}, {Class: telegram.Done, Reason: telegram.QueryExpired},
		{Class: telegram.Done, Reason: telegram.AlreadyParticipant}, {Class: telegram.Done, Reason: telegram.RequestMissing},
		{Class: telegram.Done, Reason: telegram.ChatGone}, {Class: telegram.Done, Reason: telegram.BotBlocked},
		{Class: telegram.Permission}, {Class: telegram.Forbidden}, {Class: telegram.Fatal},
		{Class: telegram.Conflict}, {Class: telegram.Unauthorized}, {Class: telegram.Unknown},
		{Class: telegram.Migrated, MigrateTo: -862907},
	}
	result := sender.Result{Outcome: outcomes[rng.IntN(len(outcomes))], Ambiguous: rng.IntN(2) == 0}
	if rng.IntN(3) == 0 {
		drops := []sender.DropReason{sender.Busy, sender.Expired, sender.Shutdown}
		result.Dropped = drops[rng.IntN(len(drops))]
		result.Outcome = telegram.Outcome{Class: telegram.Retry}
	}
	return result
}

func modelCheckInvariants(t *testing.T, before, after Session, input modelInput, effects []effect, committed *Session) {
	t.Helper()
	if after.Seq-before.Seq > 1 || (before.State != after.State && before.Seq == after.Seq) {
		t.Fatalf("invalid sequence progression for %+v: %s/%d to %s/%d", input, before.State, before.Seq, after.State, after.Seq)
	}
	if input.event.Kind == eventOpen && !before.Opened && after.Opened &&
		(before.State == StatePresented || before.State == StateVerifying) && before.Seq != after.Seq {
		t.Fatalf("open invalidated the current sequence: %d to %d", before.Seq, after.Seq)
	}
	if after.Inflight != (after.State == StateVerifying) || (after.State == StateClosed) != (after.Result != "") {
		t.Fatalf("inconsistent session: %+v", after)
	}
	if before.P0Ambiguous && !after.P0Ambiguous {
		t.Fatalf("event %+v cleared P0 ambiguity", input.event)
	}
	if input.event.Kind == eventExpire && before.State != StatePresented && before != after {
		t.Fatalf("expiry timer changed a session in %s: %+v", before.State, after)
	}
	if input.policy.Blacklisted && before.State != StateDeciding && before.State != after.State &&
		input.event.Kind != eventChatRemoved && input.event.Kind != eventAbandon && !input.event.ChatRemoved &&
		(after.State != StateDeciding || after.Decision != DecisionDecline || after.Reason != ReasonBlacklisted) {
		t.Fatalf("event %+v moved a blacklisted applicant from %s to %+v", input.event, before.State, after)
	}
	if !before.Deadline.IsZero() && before.Deadline != after.Deadline {
		t.Fatalf("deadline changed from %v to %v", before.Deadline, after.Deadline)
	}
	if after.State == StateDeciding && after.Deadline.IsZero() != (before.State == StateDeciding && before.Deadline.IsZero()) {
		t.Fatalf("incorrect deadline for decision from %s: %+v", before.State, after)
	}
	for i, effect := range effects {
		switch {
		case effect.Persist != nil:
			if i != 0 {
				t.Fatalf("persist is not first: %v", modelDescribeEffects(effects))
			}
			if effect.Persist.Session.P0Ambiguous != after.P0Ambiguous {
				t.Fatalf("persisted P0 ambiguity differs from session: %+v", effect.Persist.Session)
			}
			*committed = effect.Persist.Session
		case effect.Send != nil:
			send := effect.Send
			if after.State == StateClosed || send.Seq != after.Seq || before.Seq == after.Seq {
				t.Fatalf("unsequenced or closed-session send: %+v, %+v", after, send)
			}
			// A membership check sends no decision, so it is not bound to the presentation deadline.
			if committed.QueryID != send.QueryID || committed.State != after.State || committed.Decision != after.Decision ||
				(send.Method != "getChatMember" && committed.Deadline.IsZero() != (send.Class == sender.Deadline)) {
				t.Fatalf("send lacks a committed basis: %+v, %+v", committed, send)
			}
		case effect.Reply != nil && effect.Reply.Kind == replyGrant:
			check := effect.Reply.Check
			if check.Seq != after.Seq || before.Seq == after.Seq || after.State != StateVerifying ||
				committed.QueryID != check.QueryID || committed.State != StatePresented || committed.Deadline != after.Deadline {
				t.Fatalf("verification grant lacks a sequenced, committed presentation: %+v, %+v, %+v", committed, after, check)
			}
		}
	}
}

func modelDescribeEffects(effects []effect) []any {
	var descriptions []any
	for _, effect := range effects {
		switch {
		case effect.Persist != nil:
			descriptions = append(descriptions, *effect.Persist)
		case effect.Send != nil:
			descriptions = append(descriptions, *effect.Send)
		case effect.ScheduleAt != nil:
			descriptions = append(descriptions, *effect.ScheduleAt)
		case effect.Reply != nil:
			descriptions = append(descriptions, *effect.Reply)
		case effect.Report != nil:
			descriptions = append(descriptions, *effect.Report)
		case effect.Metric != nil:
			descriptions = append(descriptions, *effect.Metric)
		case effect.Notice != nil:
			descriptions = append(descriptions, *effect.Notice)
		default:
			descriptions = append(descriptions, effect)
		}
	}
	return descriptions
}

package guard

import (
	"log/slog"
	"net/http"
	"time"

	"github.com/a0love/yabot/internal/platform/dispatch"
	"github.com/a0love/yabot/internal/platform/sender"
	"github.com/a0love/yabot/internal/verifier"
)

type policy struct {
	Timeout                         time.Duration
	MaxAttempts                     int
	OnFail, OnTimeout, OnClientFail Decision
	OnAdProfile                     Decision
	// Blacklisted is read when the event runs: completions can overtake eventBlacklisted, and a restart loses it.
	Blacklisted bool
}

type eventKind uint8

const (
	eventP0Result eventKind = iota + 1
	eventAnswerResult
	eventFallbackResult
	eventOpen
	eventSubmit
	eventReport
	eventCheckResult
	eventExpire
	eventCooldownNoticeResult
	eventResend // Sends the answer for the current decision round, first or again.
	eventChatRemoved
	eventRecover
	eventAbandon
	eventMemberResult
	eventBlacklisted // The applicant was blacklisted after applying.
)

type event struct {
	Kind          eventKind
	QueryID       string
	Seq           uint32
	For           time.Time // Original Deadline for eventExpire, even when delivery is delayed.
	Attempt       int
	ClientError   string // Normalized code, for eventReport.
	SendResult    sender.Result
	CheckOutcome  verifier.Outcome
	CheckedAt     time.Time
	VerifierError bool
	AdReason      Reason // Why a verified applicant still looks like an advertiser, or empty.
	ChatRemoved   bool   // Chat state at recovery.
	SkippedResult Result // Closure when a private decision was withheld before sending.
	Joined        bool   // The applicant is in the chat, for eventMemberResult.
}

// effect has exactly one payload. Execute Persist first and run the remaining effects only
// after commit, or immediately if there is no Persist. A BestEffort write runs them even if it fails.
type effect struct {
	Persist    *persistEffect
	Send       *sendEffect
	ScheduleAt *scheduleAtEffect
	Reply      *replyEffect
	Report     *reportEffect
	Metric     *metricEffect
	Notice     *noticeEffect
	// RecordMissed adds an application missed without a session to the history.
	RecordMissed bool
}

type noticeEffect struct{ Kind string }

// persistEffect upserts an active Session or closes a closed Session. A closed Superseded session
// adds its history in the same write. With BestEffort, keep the closure and settle replies even if the write fails.
type persistEffect struct {
	Session    Session
	Superseded Session
	At         time.Time
	BestEffort bool
}

type sendEffect struct {
	Method     string
	Class      sender.Class
	Deadline   time.Time
	Chat, User int64
	UserChatID int64
	QueryID    string
	Seq        uint32
	// RetryMinutes is set only for the cooldown notice, which shares sendMessage with the private verification link.
	RetryMinutes uint16
	Decision     Decision
	Order        dispatch.Order // Set for private decisions, which name only the chat and user.
}

type scheduleAtEffect struct {
	Kind      eventKind
	At        time.Time
	QueryID   string
	Seq       uint32
	triggerAt time.Time
}

type replyKind uint8

const (
	replyOpen replyKind = iota + 1
	replySubmit
	replyReport
	replyGrant
	replyCheck
	replyAwaitApproval
)

// Seq identifies the reservation for replyCheck and replyAwaitApproval.
type replyEffect struct {
	Kind   replyKind
	Status int
	State  State
	Result string
	// AdProfile tells the applicant that they were declined for their name or bio, which they can change.
	AdProfile bool
	Attempt   int
	Deadline  time.Time
	Seq       uint32
	Check     verifier.CheckInput // The executor supplies the submission payload.
}

type reportKind uint8

const (
	reportPermissionLost reportKind = iota + 1
	reportMigrated
	reportUnknown
)

type reportEffect struct {
	Kind            reportKind
	Chat, MigrateTo int64
}

type metricEffect struct {
	Name, Reason string
	Result       Result
	Level        slog.Level
	Duration     time.Duration
	Attrs        []any
}

const (
	p0Method            = "sendChatJoinRequestWebApp"
	sendMessageMethod   = "sendMessage"
	answerMethod        = "answerChatJoinRequestQuery"
	approveMethod       = "approveChatJoinRequest"
	declineMethod       = "declineChatJoinRequest"
	memberMethod        = "getChatMember"
	decisionRetryDelay  = 30 * time.Second
	decisionRetryWindow = time.Hour
	// Telegram closes the verification page as soon as it gets the answer, so a user-caused
	// non-approval waits this long to let the page show the result.
	declineDisplayDelay = 3 * time.Second
	// This result also says what to change, which takes longer to read.
	profileDeclineDisplayDelay = 6 * time.Second
)

// step expects an API or asynchronous event to carry its query identity. Recovery,
// abandonment, blacklisting, and chat removal are addressed directly to the supplied session.
func step(s Session, ev event, now time.Time, p policy) (Session, []effect) {
	var kind replyKind
	switch ev.Kind {
	case eventOpen:
		kind = replyOpen
	case eventSubmit:
		kind = replySubmit
	case eventReport:
		kind = replyReport
	}
	if kind != 0 {
		return handleAPI(s, ev, now, p, kind)
	}

	switch ev.Kind {
	case eventP0Result, eventAnswerResult, eventFallbackResult, eventMemberResult, eventCheckResult, eventCooldownNoticeResult, eventResend:
		if s.QueryID != ev.QueryID || s.Seq != ev.Seq {
			return s, []effect{observe("stale_event", "", slog.LevelInfo)}
		}
	case eventExpire:
		if s.QueryID != ev.QueryID || !ev.For.Equal(s.Deadline) {
			return s, []effect{observe("stale_event", "", slog.LevelInfo)}
		}
	}
	switch {
	case ev.Kind == eventBlacklisted && undecided(s.State),
		p.Blacklisted && ev.Kind == eventCheckResult && s.State == StateVerifying,
		p.Blacklisted && ev.Kind == eventExpire && s.State == StatePresented:
		return declineBlacklisted(s, now, p)
	case ev.Kind == eventP0Result && s.State == StatePresenting:
		return handleP0(s, ev.SendResult, now, p)
	case (ev.Kind == eventAnswerResult || ev.Kind == eventFallbackResult) && s.State == StateDeciding:
		return handleAnswer(s, ev, now)
	case ev.Kind == eventMemberResult && s.State == StateDeciding:
		return handleMember(s, ev, now)
	case ev.Kind == eventCheckResult && s.State == StateVerifying:
		return handleCheck(s, ev, now, p)
	case ev.Kind == eventExpire && s.State == StatePresented:
		return expire(s, now, p)
	case ev.Kind == eventCooldownNoticeResult && s.State == StateDeciding:
		s.Seq++
		return s, []effect{send(s, answerMethod), observe("cooldown_notice", deliveryLabel(ev.SendResult), slog.LevelInfo)}
	case ev.Kind == eventResend && s.State == StateDeciding && !s.presentWindow():
		s.Seq++
		return s, []effect{send(s, answerMethod)}
	case ev.Kind == eventBlacklisted && s.State == StateDeciding:
		// The decision already made stands; its answer may be on the way to Telegram.
		return s, nil
	case ev.Kind == eventChatRemoved && validStoredState(s.State):
		return closeSession(s, ResultChatClosed, now)
	case ev.Kind == eventRecover && validStoredState(s.State):
		return recoverSession(s, ev.ChatRemoved, now, p)
	case ev.Kind == eventAbandon && validStoredState(s.State):
		s, effects := closeSession(s, ResultError, now)
		effects[0].Persist.BestEffort = true
		return s, append(effects, observe("abandoned", "", slog.LevelError))
	}
	return s, ignoredEvent()
}

func handleAPI(s Session, ev event, now time.Time, p policy, kind replyKind) (Session, []effect) {
	if ev.QueryID != s.QueryID {
		return s, []effect{{Reply: &replyEffect{Kind: kind, Status: http.StatusNotFound}}, observe("not_found", "", slog.LevelInfo)}
	}
	var effects []effect
	switch {
	case p.Blacklisted && undecided(s.State):
		s, effects = declineBlacklisted(s, now, p)
	case s.State == StatePresented && !now.Before(s.Deadline):
		s, effects = expire(s, now, p)
	}
	if s.State == StateClosed {
		reply := replyEffect{Kind: kind, Status: http.StatusOK, Result: s.Result.APIResult()}
		if kind == replyOpen {
			reply.State = StateClosed
		}
		return s, append(effects, effect{Reply: &reply})
	}
	if s.State == StateDeciding {
		reply := replyEffect{Kind: kind, Status: http.StatusOK, Result: pendingResult(s.Decision)}
		if kind == replyOpen {
			reply = openReply(s)
			reply.Result = decisionResult(s.Decision).APIResult()
		}
		reply.AdProfile = kind == replySubmit && declinedForProfile(s)
		return s, append(effects, effect{Reply: &reply})
	}
	if !undecided(s.State) {
		return s, ignoredEvent()
	}
	if kind == replyOpen {
		return openSession(s, now, p)
	}
	if s.Inflight || ev.Attempt != int(s.Attempts)+1 {
		return s, []effect{{Reply: &replyEffect{Kind: kind, Status: http.StatusConflict}}, observe("conflict", "", slog.LevelInfo)}
	}
	wasPresenting := s.State == StatePresenting
	if wasPresenting {
		s = present(s, now, p)
	}
	if kind == replyReport {
		s.ClientError = ev.ClientError
		next, effects := decideShown(s, p.OnClientFail, ReasonClientFailed, now)
		effects = append(effects, effect{Reply: &replyEffect{Kind: replyReport, Status: http.StatusOK, Result: pendingResult(next.Decision)}})
		if wasPresenting {
			effects = append(effects, presentLatency(s, now))
		}
		return next, effects
	}
	return reserve(s, wasPresenting, now)
}

func openSession(s Session, now time.Time, p policy) (Session, []effect) {
	var effects []effect
	if s.State == StatePresenting {
		s = present(s, now, p)
		s.Seq++
		s.Opened = true
		effects = append(effects, persist(s), scheduleExpiry(s), presentLatency(s, now))
	} else if !s.Opened {
		s.Opened = true
		stored := s
		if s.Inflight {
			stored.State = StatePresented
			stored.Inflight = false
		}
		effects = append(effects, persist(stored))
	}
	reply := openReply(s)
	return s, append(effects, effect{Reply: &reply})
}

func openReply(s Session) replyEffect {
	return replyEffect{
		Kind: replyOpen, Status: http.StatusOK, State: s.State, Deadline: s.Deadline,
		Attempt: int(s.Attempts) + 1,
	}
}

func reserve(s Session, wasPresenting bool, now time.Time) (Session, []effect) {
	s.Seq++
	var effects []effect
	if wasPresenting {
		effects = append(effects, persist(s), scheduleExpiry(s), presentLatency(s, now))
	}
	s.State, s.Inflight = StateVerifying, true
	return s, append(effects, effect{Reply: &replyEffect{
		Kind: replyGrant, Check: verifier.CheckInput{
			ChatID: s.Chat, UserID: s.User, QueryID: s.QueryID, Seq: s.Seq, ReceivedAt: s.RecvAt,
		},
	}})
}

func handleCheck(s Session, ev event, now time.Time, p policy) (Session, []effect) {
	var effects []effect
	switch ev.CheckOutcome {
	case verifier.Pass:
		if ev.AdReason != "" && p.OnAdProfile != DecisionApprove {
			s, effects = decideShown(s, p.OnAdProfile, ev.AdReason, now)
			break
		}
		s, effects = decide(s, DecisionApprove, ReasonVerified, now)
		return s, append(effects, effect{Reply: &replyEffect{Kind: replyAwaitApproval, Seq: ev.Seq}})
	case verifier.Fail:
		s, effects = decideShown(s, p.OnFail, ReasonVerifyFailed, now)
	case verifier.Retry:
		s.Attempts++
		attemptsLeft := int(s.Attempts) < p.MaxAttempts
		switch {
		// Expiry may already have fired while the check was in flight.
		case !ev.CheckedAt.Before(s.Deadline), attemptsLeft && !now.Before(s.Deadline):
			if unopenedAmbiguous(s) {
				return expire(s, now, p)
			}
			s, effects = decideShown(s, p.OnTimeout, ReasonTimeout, now)
		case !attemptsLeft:
			if ev.VerifierError {
				s, effects = decideShown(s, p.OnClientFail, ReasonVerifierError, now)
			} else {
				s, effects = decideShown(s, p.OnFail, ReasonAttemptsExhausted, now)
			}
		default:
			s.State, s.Inflight = StatePresented, false
			s.Seq++
			return s, []effect{persist(s), {Reply: &replyEffect{
				Kind: replyCheck, Status: http.StatusOK, Seq: ev.Seq, Result: "retry", Attempt: int(s.Attempts) + 1,
			}}}
		}
	default:
		return s, ignoredEvent()
	}
	return s, append(effects, effect{Reply: &replyEffect{
		Kind: replyCheck, Status: http.StatusOK, Seq: ev.Seq, Result: pendingResult(s.Decision), AdProfile: declinedForProfile(s),
	}})
}

func expire(s Session, now time.Time, p policy) (Session, []effect) {
	if unopenedAmbiguous(s) {
		s, effects := closeSession(s, ResultMissed, now)
		return s, append(effects, observe("missed", "p0_unopened", slog.LevelInfo))
	}
	return decide(s, p.OnTimeout, ReasonTimeout, now)
}

func unopenedAmbiguous(s Session) bool {
	return s.P0Ambiguous && !s.Opened
}

func recoverSession(s Session, removed bool, now time.Time, p policy) (Session, []effect) {
	switch {
	case removed:
		return closeSession(s, ResultChatClosed, now)
	case p.Blacklisted && undecided(s.State):
		return declineBlacklisted(s, now, p)
	case s.State == StatePresenting:
		s.P0Ambiguous = true
		s.Seq++
		if now.After(s.PresentBy) {
			s = present(s, now, p)
			return s, []effect{persist(s), scheduleExpiry(s)}
		}
		return s, []effect{send(s, p0Method)}
	case s.State == StateDeciding:
		if s.presentWindow() && now.After(s.PresentBy) {
			s, effects := closeSession(s, ResultMissed, now)
			return s, append(effects, observe("missed", "present_by", slog.LevelInfo))
		}
		s.Seq++
		return s, []effect{send(s, answerMethod)}
	default:
		s.State, s.Inflight = StatePresented, false
		s.Seq++
		return s, []effect{scheduleExpiry(s)}
	}
}

func undecided(state State) bool {
	return state == StatePresenting || state == StatePresented || state == StateVerifying
}

func declineBlacklisted(s Session, now time.Time, p policy) (Session, []effect) {
	if s.State == StatePresenting {
		// The page may already be on its way, so the decline gets the retries and fallback of a presented session.
		s = present(s, now, p)
	}
	next, effects := decide(s, DecisionDecline, ReasonBlacklisted, now)
	if s.Inflight {
		effects = append(effects, effect{Reply: &replyEffect{
			Kind: replyCheck, Status: http.StatusOK, Seq: s.Seq, Result: pendingResult(next.Decision),
		}})
	}
	return next, effects
}

func decide(s Session, decision Decision, reason Reason, now time.Time) (Session, []effect) {
	if s.Mode == ModePrivate && decision == DecisionQueue {
		return queuePrivately(s, reason, now)
	}
	s = deciding(s, decision, reason, now)
	return s, []effect{persist(s), send(s, answerMethod)}
}

// decideShown persists a non-approval the user is watching and delays its answer so that they can read the result,
// because Telegram closes the Mini App as soon as the request is answered.
func decideShown(s Session, decision Decision, reason Reason, now time.Time) (Session, []effect) {
	if s.Mode == ModePrivate && decision == DecisionQueue {
		return queuePrivately(s, reason, now)
	}
	s = deciding(s, decision, reason, now)
	delay := declineDisplayDelay
	if declinedForProfile(s) {
		delay = profileDeclineDisplayDelay
	}
	return s, []effect{persist(s), {ScheduleAt: &scheduleAtEffect{
		Kind: eventResend, At: now.Add(delay), QueryID: s.QueryID, Seq: s.Seq,
	}}}
}

// queuePrivately closes a private session as queued: there is no query to answer, so the request
// simply stays with the administrators.
func queuePrivately(s Session, reason Reason, now time.Time) (Session, []effect) {
	s.Decision, s.Reason, s.DecidingSince = DecisionQueue, reason, now.Round(0)
	return closeSession(s, ResultQueued, now)
}

func deciding(s Session, decision Decision, reason Reason, now time.Time) Session {
	s.State, s.Inflight = StateDeciding, false
	s.Decision, s.Reason, s.DecidingSince = decision, reason, now.Round(0)
	s.Seq++
	return s
}

func present(s Session, now time.Time, p policy) Session {
	s.State = StatePresented
	s.Deadline = now.Add(p.Timeout)
	return s
}

func closeSession(s Session, result Result, now time.Time) (Session, []effect) {
	s.State, s.Result, s.Inflight = StateClosed, result, false
	s.Seq++
	effects := []effect{
		{Persist: &persistEffect{Session: s, At: now}},
		{Metric: &metricEffect{Name: "yabot_guard_closed_total", Result: result, Level: slog.LevelInfo}},
	}
	if result == ResultMissed {
		effects = append(effects, effect{Notice: &noticeEffect{Kind: missedNotice(s.Mode)}})
	}
	return s, effects
}

func scheduleExpiry(s Session) effect {
	return effect{ScheduleAt: &scheduleAtEffect{Kind: eventExpire, At: s.Deadline, QueryID: s.QueryID}}
}

func persist(s Session) effect {
	return effect{Persist: &persistEffect{Session: s}}
}

// send takes p0Method, answerMethod, or approveMethod/declineMethod on fallback. A private session's
// first request becomes sendMessage and its decision approve or decline; a private queue never gets here.
func send(s Session, method string) effect {
	request := sendEffect{
		Method: method, Class: sender.Decision,
		Chat: s.Chat, User: s.User, UserChatID: s.UserChatID, QueryID: s.QueryID, Seq: s.Seq, Decision: s.Decision,
	}
	if method == p0Method || s.presentWindow() {
		request.Class, request.Deadline = sender.Deadline, s.PresentBy
	}
	if s.Mode == ModePrivate {
		switch {
		case method == p0Method:
			request.Method = sendMessageMethod
		case s.Decision == DecisionApprove:
			request.Method, request.Order = approveMethod, s.Order()
		case s.Decision == DecisionDecline:
			request.Method, request.Order = declineMethod, s.Order()
		}
	}
	return effect{Send: &request}
}

// missedNotice tells the owner about a missed private application as one YaBot could not take over.
func missedNotice(m Mode) string {
	if m == ModePrivate {
		return noticeBypassed
	}
	return noticeMissed
}

func pendingResult(d Decision) string {
	if d == DecisionApprove {
		return "processing"
	}
	return decisionResult(d).APIResult()
}

func declinedForProfile(s Session) bool {
	return s.Decision == DecisionDecline && (s.Reason == ReasonAdName || s.Reason == ReasonAdBio)
}

func decisionResult(d Decision) Result {
	switch d {
	case DecisionApprove:
		return ResultApproved
	case DecisionDecline:
		return ResultDeclined
	case DecisionQueue:
		return ResultQueued
	default:
		return ResultError
	}
}

func observe(name, reason string, level slog.Level) effect {
	return effect{Metric: &metricEffect{Name: "yabot_guard_" + name + "_total", Reason: reason, Level: level}}
}

func presentLatency(s Session, now time.Time) effect {
	return effect{Metric: &metricEffect{Name: "yabot_guard_present_latency_seconds", Duration: now.Sub(s.RecvAt)}}
}

func ignoredEvent() []effect {
	return []effect{observe("ignored_event", "", slog.LevelInfo)}
}

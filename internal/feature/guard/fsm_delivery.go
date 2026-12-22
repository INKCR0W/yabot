package guard

import (
	"log/slog"
	"time"

	"github.com/INKCR0W/yabot/internal/platform/sender"
	"github.com/INKCR0W/yabot/internal/platform/telegram"
)

type deliveryKind uint8

const (
	deliveryOK deliveryKind = iota + 1
	deliveryShutdown
	deliveryBusy
	deliveryExpired
	deliveryRetry
	deliveryQueryExpired
	deliveryClosed
	deliveryForbidden
	deliveryUnreachable
	deliveryUnexpected
)

type delivery struct {
	kind   deliveryKind
	reason string
	result Result
	report reportKind
}

func classifyDelivery(r sender.Result) delivery {
	switch {
	case r.Dropped != 0:
		switch r.Dropped {
		case sender.Shutdown:
			return delivery{kind: deliveryShutdown, reason: "shutdown"}
		case sender.Busy:
			return delivery{kind: deliveryBusy, reason: "busy"}
		case sender.Expired:
			return delivery{kind: deliveryExpired, reason: "expired"}
		default:
			return delivery{kind: deliveryUnexpected, reason: "unknown_drop"}
		}
	case r.Outcome.Class == telegram.Retry:
		return delivery{kind: deliveryRetry, reason: "retry"}
	}
	switch r.Outcome.Class {
	case telegram.OK:
		return delivery{kind: deliveryOK}
	case telegram.Permission:
		return delivery{kind: deliveryClosed, result: ResultBotLostRights, report: reportPermissionLost}
	case telegram.Migrated:
		return delivery{kind: deliveryClosed, result: ResultChatClosed, report: reportMigrated}
	case telegram.Done:
		switch r.Outcome.Reason {
		case telegram.RequestMissing:
			return delivery{kind: deliveryClosed, result: ResultWithdrawn}
		case telegram.AlreadyParticipant:
			return delivery{kind: deliveryClosed, result: ResultApproved}
		case telegram.ChatGone:
			return delivery{kind: deliveryClosed, result: ResultChatClosed, report: reportPermissionLost}
		case telegram.QueryExpired:
			return delivery{kind: deliveryQueryExpired, reason: "query_expired"}
		}
		return delivery{kind: deliveryUnexpected, reason: "unexpected_done"}
	case telegram.Forbidden:
		return delivery{kind: deliveryForbidden, reason: "forbidden"}
	default:
		return delivery{kind: deliveryUnexpected, reason: r.Outcome.Class.String()}
	}
}

func deliveryLabel(r sender.Result) string {
	if r.Dropped != 0 {
		return r.Dropped.String()
	}
	return r.Outcome.Class.String()
}

func handleP0(s Session, r sender.Result, now time.Time, p policy) (Session, []effect) {
	d := classifyDelivery(r)
	if d.kind == deliveryShutdown {
		return s, []effect{observe("p0_result", d.reason, slog.LevelInfo)}
	}
	if p.Blacklisted {
		return declineBlacklisted(s, now, p)
	}
	s.P0Ambiguous = s.P0Ambiguous || r.Ambiguous
	// The applicant cannot be messaged: an unambiguous failure closes as missed for administrators,
	// an ambiguous one is treated as presented and waits for the deadline.
	if s.Mode == ModePrivate && (d.kind == deliveryForbidden || d.kind == deliveryClosed && r.Outcome.Reason == telegram.ChatGone) {
		d = delivery{kind: deliveryUnreachable, reason: "unreachable"}
	}
	switch d.kind {
	case deliveryOK:
		s = present(s, now, p)
		s.Seq++
		return s, []effect{persist(s), scheduleExpiry(s), presentLatency(s, now)}
	case deliveryClosed:
		return closeDelivery(s, d, r, now)
	case deliveryForbidden:
		s, effects := closeSession(s, ResultError, now)
		return s, append(effects, observe("p0_result", d.reason, slog.LevelError))
	}

	level := slog.LevelInfo
	if d.kind == deliveryUnexpected {
		level = slog.LevelError
	}
	observation := observe("p0_result", d.reason, level)
	if s.P0Ambiguous {
		s = present(s, now, p)
		s.Seq++
		return s, []effect{persist(s), scheduleExpiry(s), observation}
	}
	s, effects := closeSession(s, ResultMissed, now)
	return s, append(effects, observe("missed", d.reason, slog.LevelInfo), observation)
}

func handleAnswer(s Session, ev event, now time.Time) (Session, []effect) {
	if ev.SkippedResult != "" {
		return closeSession(s, ev.SkippedResult, now)
	}
	r := ev.SendResult
	d := classifyDelivery(r)
	switch d.kind {
	case deliveryShutdown:
		return s, []effect{observe("answer_result", d.reason, slog.LevelInfo)}
	case deliveryOK:
		return closeSession(s, decisionResult(s.Decision), now)
	case deliveryClosed:
		if d.result == ResultWithdrawn {
			// A missing request may already have been approved, so check current membership.
			s.Seq++
			return s, []effect{{Send: &sendEffect{Method: memberMethod, Class: sender.Background,
				Chat: s.Chat, User: s.User, QueryID: s.QueryID, Seq: s.Seq}}}
		}
		return closeDelivery(s, d, r, now)
	}

	switch {
	case s.presentWindow() && (d.kind == deliveryRetry || d.kind == deliveryBusy || d.kind == deliveryExpired || d.kind == deliveryQueryExpired):
		s, effects := closeSession(s, ResultMissed, now)
		return s, append(effects, observe("missed", d.reason, slog.LevelInfo))
	case d.kind == deliveryQueryExpired:
		if ev.Kind == eventAnswerResult {
			switch s.Decision {
			case DecisionApprove:
				return fallback(s, approveMethod)
			case DecisionDecline:
				return fallback(s, declineMethod)
			}
		}
		return closeSession(s, ResultExpired, now)
	case !s.presentWindow() && (d.kind == deliveryRetry || d.kind == deliveryBusy):
		retryAt := now.Add(decisionRetryDelay)
		if d.kind == deliveryRetry && !retryAt.Round(0).Before(s.DecidingSince.Add(decisionRetryWindow)) {
			s, effects := closeSession(s, ResultError, now)
			return s, append(effects, observe("answer_result", "retry_window", slog.LevelError))
		}
		return s, []effect{
			{ScheduleAt: &scheduleAtEffect{Kind: eventResend, At: retryAt, QueryID: s.QueryID, Seq: s.Seq}},
			observe("answer_result", d.reason, slog.LevelInfo),
		}
	default:
		s, effects := closeSession(s, ResultError, now)
		return s, append(effects, observe("answer_result", d.reason, slog.LevelError))
	}
}

func handleMember(s Session, ev event, now time.Time) (Session, []effect) {
	d := classifyDelivery(ev.SendResult)
	switch {
	case d.kind == deliveryShutdown:
		return s, []effect{observe("member_check", d.reason, slog.LevelInfo)}
	case d.kind == deliveryOK && ev.Joined:
		s.Reason = ReasonAdminHandled
		return closeSession(s, ResultApproved, now)
	case d.kind == deliveryOK:
		return closeSession(s, ResultWithdrawn, now)
	}
	level := slog.LevelInfo
	if d.kind == deliveryUnexpected {
		level = slog.LevelError
	}
	d.result = ResultWithdrawn
	s, effects := closeDelivery(s, d, ev.SendResult, now)
	return s, append(effects, observe("member_check", deliveryLabel(ev.SendResult), level))
}

func fallback(s Session, method string) (Session, []effect) {
	s.Seq++
	return s, []effect{send(s, method), observe("fallback", string(s.Decision), slog.LevelInfo)}
}

func closeDelivery(s Session, d delivery, r sender.Result, now time.Time) (Session, []effect) {
	s, effects := closeSession(s, d.result, now)
	if d.report != 0 {
		effects = append(effects, effect{Report: &reportEffect{Kind: d.report, Chat: s.Chat, MigrateTo: r.Outcome.MigrateTo}})
	}
	return s, effects
}

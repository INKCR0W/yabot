package guard

import (
	"log/slog"
	"net/http"
	"time"

	"github.com/INKCR0W/yabot/internal/platform/dispatch"
	"github.com/INKCR0W/yabot/internal/platform/sender"
	"github.com/INKCR0W/yabot/internal/tenant/chats"
)

type application struct {
	chat, user                   int64
	queryID                      string
	order                        dispatch.Order
	recvAt, now                  time.Time
	presentBudget, backlogCutoff time.Duration
	active                       *Session
	recentOrder                  *dispatch.Order
	declinedAt                   time.Time
}

type applicationQueries struct {
	chatState func() chats.ChatState
	age       func() time.Duration
	// recordRaid applies the chat weight for 10 seconds when it detects a raid.
	recordRaid    func() bool
	settings      func() Settings
	isBlacklisted func() bool
	// reserveChat atomically takes one verification slot for the chat, which the caller releases if no session is created.
	reserveChat   func() bool
	reserveGlobal func() bool
	wouldMiss     func(time.Time) bool
	admit         func() bool
}

type applicationOutcome uint8

const (
	applicationUnassigned applicationOutcome = iota + 1
	applicationStale
	applicationMissed
	applicationDirectQueue
	applicationCreate
)

// Apply order and recvAt at decision time for missed and direct queue, or after commit for creation.
type applicationResult struct {
	outcome      applicationOutcome
	missedReason string
	order        dispatch.Order
	recvAt       time.Time
	effects      []effect
}

// The caller releases any reserved slot on a missed or failed creation and cancels the write ticket if submission fails.
func decideApplication(in application, q applicationQueries) applicationResult {
	if in.queryID == "" {
		return applicationResult{outcome: applicationUnassigned, effects: []effect{observe("unassigned", "", slog.LevelInfo)}}
	}

	var active Session
	watermark := in.recentOrder
	if in.active != nil {
		active = *in.active
		order := active.Order()
		if watermark == nil || !watermark.After(order) {
			watermark = &order
		}
	}
	if (in.active != nil && in.queryID == active.QueryID) || (watermark != nil && !in.order.After(*watermark)) {
		return applicationResult{outcome: applicationStale, effects: []effect{
			{Metric: &metricEffect{Name: "yabot_dispatch_stale_updates_total", Reason: "chat_join_request"}},
		}}
	}

	chat := q.chatState()
	age := q.age()
	const telegramPresentWindow = 9 * time.Second
	presentBy := in.recvAt.Add(min(in.presentBudget, telegramPresentWindow-age))
	switch {
	case age >= in.backlogCutoff:
		return missedApplication(in, chat, "backlog")
	case in.now.After(presentBy):
		return missedApplication(in, chat, "present_by")
	case chat == chats.Removed:
		// The executor admits the direct send, which has no session write.
		return applicationResult{outcome: applicationDirectQueue, order: in.order, recvAt: in.recvAt, effects: []effect{
			{Report: &reportEffect{Kind: reportUnknown, Chat: in.chat}},
			{Send: &sendEffect{
				Method: answerMethod, Class: sender.Deadline, Deadline: presentBy,
				Chat: in.chat, User: in.user, QueryID: in.queryID, Decision: DecisionQueue,
			}},
		}}
	}

	raiding := q.recordRaid()
	settings := q.settings()
	var decision Decision
	var reason Reason
	switch {
	case chat == chats.Degraded:
		decision, reason = DecisionQueue, ReasonDegraded
	case q.isBlacklisted():
		decision, reason = DecisionDecline, ReasonBlacklisted
	case !settings.Enabled:
		decision, reason = DecisionQueue, ReasonDisabled
	case settings.RetryCooldown > 0 && !in.declinedAt.IsZero() &&
		in.now.Before(in.declinedAt.Add(settings.RetryCooldown.Duration())):
		decision, reason = DecisionDecline, ReasonCooldown
	case raiding && settings.RaidPolicy == "queue":
		decision, reason = DecisionQueue, ReasonRaid
	case raiding && settings.RaidPolicy == "decline":
		decision, reason = DecisionDecline, ReasonRaid
	case raiding && settings.RaidPolicy == "ignore":
		return missedApplication(in, chat, "raid")
	case !q.reserveChat():
		switch settings.RaidPolicy {
		case "ignore":
			return missedApplication(in, chat, "chat_limit")
		case "decline":
			decision, reason = DecisionDecline, ReasonChatLimit
		default:
			decision, reason = DecisionQueue, ReasonChatLimit
		}
	}
	switch {
	case !q.reserveGlobal():
		return missedApplication(in, chat, "global_limit")
	case q.wouldMiss(presentBy):
		return missedApplication(in, chat, "would_miss")
	case !q.admit():
		return missedApplication(in, chat, "admission")
	}

	s := Session{
		Chat: in.chat, User: in.user, QueryID: in.queryID,
		ReqDate: in.order.Date, UpdateID: in.order.ID, RecvAt: in.recvAt,
		PresentBy: presentBy, State: StatePresenting, Seq: 1,
	}
	method := p0Method
	if decision != "" {
		s.State, s.Decision, s.Reason, s.DecidingSince = StateDeciding, decision, reason, in.now.Round(0)
		method = answerMethod
	}
	write := persistEffect{Session: s}
	effects := appendUnknownChatReport([]effect{{Persist: &write}}, chat, in.chat)
	if active.State != "" {
		active.State, active.Result, active.Inflight = StateClosed, ResultSuperseded, false
		active.Seq++
		write.Superseded, write.At = active, in.now
		effects = append(effects,
			effect{Reply: &replyEffect{Kind: replyClosed, Status: http.StatusOK, Result: ResultSuperseded.APIResult()}},
			effect{Metric: &metricEffect{Name: "yabot_guard_closed_total", Result: ResultSuperseded}},
		)
	}
	return applicationResult{
		outcome: applicationCreate, order: in.order, recvAt: in.recvAt,
		effects: append(effects, send(s, method)),
	}
}

// For a busy write, use the chat state observed during the original decision.
func missedApplication(in application, chat chats.ChatState, reason string) applicationResult {
	effects := []effect{
		{Metric: &metricEffect{Name: "yabot_guard_closed_total", Result: ResultMissed}},
		observe("missed", reason, slog.LevelInfo),
	}
	return applicationResult{
		outcome: applicationMissed, missedReason: reason, order: in.order, recvAt: in.recvAt,
		effects: appendUnknownChatReport(effects, chat, in.chat),
	}
}

func appendUnknownChatReport(effects []effect, chat chats.ChatState, chatID int64) []effect {
	if chat == chats.NoRecord || chat == chats.Removed {
		return append(effects, effect{Report: &reportEffect{Kind: reportUnknown, Chat: chatID}})
	}
	return effects
}

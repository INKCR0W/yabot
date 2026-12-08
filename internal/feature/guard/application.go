package guard

import (
	"log/slog"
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
	viaLink, primaryLink         bool
}

type applicationQueries struct {
	chatState func() chats.ChatState
	age       func() time.Duration
	// recordRaid applies the chat weight for 10 seconds when it detects a raid.
	recordRaid    func(int) bool
	settings      func() Settings
	isBlacklisted func() bool
	// reserveChat atomically takes one verification slot for the chat, which the caller releases if no session is created.
	reserveChat   func() bool
	reserveGlobal func() bool
	wouldMiss     func(time.Time) bool
}

type applicationOutcome uint8

const (
	applicationUnassigned applicationOutcome = iota + 1
	applicationStale
	applicationMissed
	applicationDirectQueue
	applicationCreate
)

type applicationResult struct {
	outcome applicationOutcome
	effects []effect
}

// The caller releases any reserved slot on a missed or failed creation.
func decideApplication(in application, q applicationQueries) applicationResult {
	if in.queryID == "" {
		unassigned := observe("unassigned", "", slog.LevelInfo)
		unassigned.Metric.Attrs = []any{"via_link", in.viaLink, "primary_link", in.primaryLink}
		return applicationResult{outcome: applicationUnassigned, effects: []effect{
			unassigned,
			{Notice: &noticeEffect{Kind: noticeUnassigned}},
		}}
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
		return missedApplication(in.chat, chat, "backlog")
	case in.now.After(presentBy):
		return missedApplication(in.chat, chat, "present_by")
	case chat == chats.Removed:
		// The executor admits the direct send, which has no session write.
		return applicationResult{outcome: applicationDirectQueue, effects: []effect{
			{Report: &reportEffect{Kind: reportUnknown, Chat: in.chat}},
			{Send: &sendEffect{
				Method: answerMethod, Class: sender.Deadline, Deadline: presentBy,
				Chat: in.chat, User: in.user, QueryID: in.queryID, Decision: DecisionQueue,
			}},
		}}
	}

	settings := q.settings()
	raiding := q.recordRaid(settings.RaidRate)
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
		return missedApplication(in.chat, chat, "raid")
	case !q.reserveChat():
		switch settings.RaidPolicy {
		case "ignore":
			return missedApplication(in.chat, chat, "chat_limit")
		case "decline":
			decision, reason = DecisionDecline, ReasonChatLimit
		default:
			decision, reason = DecisionQueue, ReasonChatLimit
		}
	}
	switch {
	case !q.reserveGlobal():
		return missedApplication(in.chat, chat, "global_limit")
	case q.wouldMiss(presentBy):
		return missedApplication(in.chat, chat, "would_miss")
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
		effects = append(effects, effect{Metric: &metricEffect{Name: "yabot_guard_closed_total", Result: active.Result}})
	}
	return applicationResult{
		outcome: applicationCreate,
		effects: append(effects, send(s, method)),
	}
}

// For a busy write, use the chat state observed during the original decision.
func missedApplication(chatID int64, chat chats.ChatState, reason string) applicationResult {
	effects := []effect{
		{Metric: &metricEffect{Name: "yabot_guard_closed_total", Result: ResultMissed}},
		observe("missed", reason, slog.LevelInfo),
	}
	effects = appendUnknownChatReport(effects, chat, chatID)
	if reason != "raid" && reason != "chat_limit" {
		effects = append(effects, effect{Notice: &noticeEffect{Kind: noticeMissed}})
	}
	return applicationResult{outcome: applicationMissed, effects: effects}
}

func appendUnknownChatReport(effects []effect, chat chats.ChatState, chatID int64) []effect {
	if chat == chats.NoRecord || chat == chats.Removed {
		return append(effects, effect{Report: &reportEffect{Kind: reportUnknown, Chat: chatID}})
	}
	return effects
}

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
	name, username               string
	queryID                      string
	mode                         Mode
	userChatID                   int64
	order                        dispatch.Order
	recvAt, now                  time.Time
	presentBudget, backlogCutoff time.Duration
	active                       *Session
	recentOrder                  *dispatch.Order
	declinedAt                   time.Time
	cooldownNotified             bool
	viaLink, primaryLink         bool
}

type applicationQueries struct {
	chatState func() chats.ChatState
	age       func() time.Duration
	// recordRaid applies the chat weight for 10 seconds when it detects a raid.
	recordRaid    func(int) bool
	raidActive    func(int) bool
	settings      func() Settings
	isBlacklisted func() bool
	// reserveChat atomically takes one verification slot for the chat, which the caller releases if no session is created.
	reserveChat   func() bool
	reserveGlobal func() bool
	// wouldMiss predicts whether the first request misses the deadline.
	wouldMiss func(time.Time) bool
}

// Private messages must go out within Telegram's five-minute window for messaging an applicant.
const (
	privateWindow = 270 * time.Second
	privateBudget = 240 * time.Second
)

const (
	cooldownNoticeBudget = 2 * time.Second
	// Each shard skips notices above this pace, so that verification messages keep most of the global message limit.
	cooldownNoticeInterval = time.Second
	cooldownNoticeBurst    = 3
)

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
	cutoff := in.backlogCutoff
	if in.mode == ModePrivate {
		presentBy, cutoff = in.recvAt.Add(min(privateBudget, privateWindow-age)), privateWindow
	}
	switch {
	case age >= cutoff:
		return missedApplication(in.chat, in.mode, chat, "backlog")
	case in.now.After(presentBy):
		return missedApplication(in.chat, in.mode, chat, "present_by")
	case chat == chats.Removed && in.mode == ModePrivate:
		// Queuing a private application needs no request.
		return applicationResult{outcome: applicationDirectQueue, effects: []effect{
			{Report: &reportEffect{Kind: reportUnknown, Chat: in.chat}},
		}}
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
	var raiding bool
	if in.mode == ModePrivate && age >= in.backlogCutoff {
		raiding = q.raidActive(settings.RaidRate)
	} else {
		raiding = q.recordRaid(settings.RaidRate)
	}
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
		return missedApplication(in.chat, in.mode, chat, "raid")
	case !q.reserveChat():
		switch settings.RaidPolicy {
		case "ignore":
			return missedApplication(in.chat, in.mode, chat, "chat_limit")
		case "decline":
			decision, reason = DecisionDecline, ReasonChatLimit
		default:
			decision, reason = DecisionQueue, ReasonChatLimit
		}
	}
	// A private decision is sent without a deadline, and a private queue sends nothing.
	timed := in.mode == ModeQuery || decision == ""
	switch {
	case !q.reserveGlobal():
		return missedApplication(in.chat, in.mode, chat, "global_limit")
	case timed && q.wouldMiss(presentBy):
		return missedApplication(in.chat, in.mode, chat, "would_miss")
	}

	s := Session{
		Chat: in.chat, User: in.user, Name: in.name, Username: in.username, QueryID: in.queryID, Mode: in.mode,
		ReqDate: in.order.Date, UpdateID: in.order.ID, RecvAt: in.recvAt,
		PresentBy: presentBy, State: StatePresenting, Seq: 1,
	}
	if in.mode == ModePrivate {
		s.UserChatID = in.userChatID
	}
	var effects []effect
	switch {
	case decision == "":
		effects = []effect{send(s, p0Method)}
	case in.mode == ModePrivate && decision == DecisionQueue:
		s.State, s.Result = StateClosed, ResultQueued
		s.Decision, s.Reason, s.DecidingSince = decision, reason, in.now.Round(0)
	default:
		s.State, s.Decision, s.Reason, s.DecidingSince = StateDeciding, decision, reason, in.now.Round(0)
		// The decline waits for the notice, so a late request skips it.
		if reason == ReasonCooldown && !in.cooldownNotified && presentBy.Sub(in.now) >= 2*cooldownNoticeBudget {
			effects = []effect{sendCooldownNotice(s, in, settings.RetryCooldown.Duration())}
		} else {
			effects = []effect{send(s, answerMethod)}
		}
	}
	write := persistEffect{Session: s, At: in.now}
	created := appendUnknownChatReport([]effect{{Persist: &write}}, chat, in.chat)
	if s.State == StateClosed {
		created = append(created, effect{Metric: &metricEffect{Name: "yabot_guard_closed_total", Result: s.Result}})
	}
	if active.State != "" {
		active.State, active.Result, active.Inflight = StateClosed, ResultSuperseded, false
		active.Seq++
		write.Superseded = active
		created = append(created, effect{Metric: &metricEffect{Name: "yabot_guard_closed_total", Result: active.Result}})
	}
	return applicationResult{outcome: applicationCreate, effects: append(created, effects...)}
}

// sendCooldownNotice goes out before the decline, because Telegram lets the bot message an applicant only
// while the request is pending. The decline follows its result.
func sendCooldownNotice(s Session, in application, cooldown time.Duration) effect {
	remaining := in.declinedAt.Add(cooldown).Sub(in.now)
	return effect{Send: &sendEffect{
		Method: sendMessageMethod, Class: sender.Background,
		Deadline: in.now.Add(cooldownNoticeBudget),
		Chat:     s.Chat, User: s.User, UserChatID: in.userChatID, QueryID: s.QueryID, Seq: s.Seq,
		RetryMinutes: uint16(ceilMinutes(remaining)),
	}}
}

// For a busy write, use the chat state observed during the original decision.
func missedApplication(chatID int64, mode Mode, chat chats.ChatState, reason string) applicationResult {
	effects := []effect{
		{Metric: &metricEffect{Name: "yabot_guard_closed_total", Result: ResultMissed}},
		observe("missed", reason, slog.LevelInfo),
	}
	effects = appendUnknownChatReport(effects, chat, chatID)
	// Ignoring requests during a raid is the owner's own choice, so it is neither recorded nor reported.
	if reason != "raid" && reason != "chat_limit" {
		effects = append(effects, effect{RecordMissed: true}, effect{Notice: &noticeEffect{Kind: missedNotice(mode)}})
	}
	return applicationResult{outcome: applicationMissed, effects: effects}
}

func appendUnknownChatReport(effects []effect, chat chats.ChatState, chatID int64) []effect {
	if chat == chats.NoRecord || chat == chats.Removed {
		return append(effects, effect{Report: &reportEffect{Kind: reportUnknown, Chat: chatID}})
	}
	return effects
}

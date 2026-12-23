package guard

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/INKCR0W/yabot/internal/platform/dispatch"
	"github.com/INKCR0W/yabot/internal/platform/sender"
	"github.com/INKCR0W/yabot/internal/platform/telegram"
	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
)

func (g *Guard) executeEffects(sh *dispatch.Shard, k dispatch.Key, work *eventWork, effects []effect, direct bool) {
	source := work.source
	var log *metricEffect
	for _, e := range effects {
		switch {
		case e.Reply != nil:
			g.reply(sh, k, work, *e.Reply)
		case e.Send != nil:
			g.send(sh, k, source, *e.Send, direct, work.lang)
		case e.ScheduleAt != nil:
			g.schedule(k, *e.ScheduleAt, source.UpdateID)
		case e.Report != nil:
			r := e.Report
			switch r.Kind {
			case reportUnknown:
				g.deps.Reporter.ReportUnknown(r.Chat)
			case reportPermissionLost:
				g.deps.Reporter.ReportPermissionLost(r.Chat)
			case reportMigrated:
				g.deps.Reporter.ReportMigrated(r.Chat, r.MigrateTo)
			}
		case e.Metric != nil:
			if g.metrics.record(*e.Metric) && (log == nil || log.Level <= e.Metric.Level) {
				log = e.Metric
			}
		case e.Notice != nil:
			g.sendNotice(k.A, e.Notice.Kind, nil)
		case e.RecordMissed:
			g.recordMissed(sh, source)
		}
	}
	if log != nil {
		g.log(source, "guard event", log.Level, append([]any{"metric", log.Name, "reason", log.Reason}, log.Attrs...)...)
	}
}

// recordMissed gives up when the shard or the store is busy: a record must not delay new applications.
func (g *Guard) recordMissed(sh *dispatch.Shard, s Session) {
	if _, ok := g.guardedChat(s.Chat); !ok {
		return
	}
	lost := func() { g.metrics.count("yabot_guard_missed_unrecorded_total") }
	at := g.deps.Now()
	// After an outage it may have arrived hours late; the owner needs the time shown in Telegram.
	s.RecvAt = time.Unix(s.ReqDate, 0)
	ticket, ok := sh.AdmitDeferrable()
	if !ok {
		lost()
		return
	}
	err := g.deps.Store.Write(func(tx *sql.Tx) error {
		return g.writes.insertHistory(tx, s, ResultMissed, at)
	}, func(err error) {
		ticket.Complete(func(context.Context, *dispatch.Shard) {
			if err != nil {
				lost()
			}
		})
	})
	if err != nil {
		ticket.Cancel()
		lost()
	}
}

// schedule keeps only the timer's own fields and the update ID for its logs until it fires. Every timer
// is set while handling its own session, so the key and the timer's query identify the logged application.
func (g *Guard) schedule(k dispatch.Key, timer scheduleAtEffect, updateID int64) {
	at := timer.triggerAt
	if at.IsZero() {
		at = timer.At
	}
	kind, query, seq, due := timer.Kind, timer.QueryID, timer.Seq, timer.At
	g.deps.Scheduler.At(at, k, func(_ context.Context, sh *dispatch.Shard) {
		source := Session{Chat: k.A, User: k.B, QueryID: query, UpdateID: updateID}
		sh.DeferInternal(k, g.item(&eventWork{source: source, event: event{Kind: kind, QueryID: query, Seq: seq, For: due}}))
	})
}

// lang is the applicant's Telegram language for a private message, if known.
func (g *Guard) send(sh *dispatch.Shard, k dispatch.Key, source Session, s sendEffect, direct bool, lang string) {
	var joined bool
	complete := func(sh *dispatch.Shard, result sender.Result) {
		if direct {
			g.metrics.labeled("yabot_guard_direct_queue_total", "outcome", deliveryLabel(result))
			return
		}
		kind := eventFallbackResult
		switch {
		case s.RetryMinutes != 0:
			kind = eventCooldownNoticeResult
		case s.Method == p0Method || s.Method == sendMessageMethod:
			kind = eventP0Result
		case s.Method == answerMethod:
			kind = eventAnswerResult
		case s.Method == memberMethod:
			kind = eventMemberResult
		}
		ev := event{Kind: kind, QueryID: s.QueryID, Seq: s.Seq, SendResult: result, Joined: joined}
		sh.DeferInternal(k, g.item(&eventWork{source: source, event: ev}))
	}
	// A private decision names only the chat and user. Each attempt must recheck the application and assignment.
	checked := s.Order != (dispatch.Order{})
	if checked {
		var skipped Result
		if later, ok := g.shards.Get(sh).recent.get(k, g.deps.Now()); ok && later.Order.After(s.Order) {
			skipped = ResultSuperseded
		} else if chat, ok := g.deps.Chats.State(s.Chat); ok && chat.GuardKnown && !chat.GuardAssigned {
			skipped = ResultQueued
		}
		if skipped != "" {
			ev := event{Kind: eventAnswerResult, QueryID: s.QueryID, Seq: s.Seq, SkippedResult: skipped}
			sh.DeferInternal(k, g.item(&eventWork{source: source, event: ev}))
			return
		}
	}
	if s.RetryMinutes != 0 && !g.shards.Get(sh).takeCooldownNotice(g.deps.Now()) {
		complete(sh, sender.RejectedResult(sender.ErrBusy))
		return
	}
	admit := sh.Admit
	if s.Class != sender.Deadline {
		// A decision without a deadline can wait, and a cooldown notice can be skipped; they must not crowd out new applications.
		admit = sh.AdmitDeferrable
	}
	ticket, ok := admit()
	if !ok {
		complete(sh, sender.RejectedResult(sender.ErrBusy))
		return
	}
	handedOff := false
	defer func() {
		if !handedOff {
			ticket.Cancel()
		}
	}()
	target := s.Chat
	if s.Method == sendMessageMethod {
		target = s.UserChatID
	}
	err := g.deps.Sender.Enqueue(sender.Request{Class: s.Class, ChatID: target, Method: s.Method, Deadline: s.Deadline, NoRetry: checked || s.RetryMinutes != 0,
		Do: g.botCall(s, lang, &joined), Done: func(result sender.Result) {
			ticket.Complete(func(_ context.Context, sh *dispatch.Shard) { complete(sh, result) })
		},
	})
	if err != nil {
		ticket.Cancel()
		handedOff = true
		complete(sh, sender.RejectedResult(err))
		return
	}
	handedOff = true
}

// joined receives the membership read by getChatMember; the caller reads it only after the request is done.
func (g *Guard) botCall(s sendEffect, lang string, joined *bool) func(context.Context, *bot.Bot) error {
	switch s.Method {
	case memberMethod:
		return func(ctx context.Context, b *bot.Bot) error {
			member, err := b.GetChatMember(ctx, &bot.GetChatMemberParams{ChatID: s.Chat, UserID: s.User})
			if err != nil {
				return telegram.SafeError(err, b.Token())
			}
			if member == nil {
				return errors.New("getChatMember returned no member")
			}
			*joined = inChat(*member)
			return nil
		}
	case sendMessageMethod:
		build := g.privateMessage
		if s.RetryMinutes != 0 {
			build = g.cooldownMessage
		}
		message := build(s, lang)
		return func(ctx context.Context, b *bot.Bot) error {
			_, err := b.SendMessage(ctx, message)
			return telegram.SafeError(err, b.Token())
		}
	}
	return func(ctx context.Context, b *bot.Bot) error {
		var err error
		switch s.Method {
		case p0Method:
			_, err = b.SendChatJoinRequestWebApp(ctx, &bot.SendChatJoinRequestWebAppParams{ChatJoinRequestQueryID: s.QueryID, WebAppURL: g.webApp})
		case answerMethod:
			_, err = b.AnswerChatJoinRequestQuery(ctx, &bot.AnswerChatJoinRequestQueryParams{ChatJoinRequestQueryID: s.QueryID,
				Result: models.ChatJoinRequestQueryResult(s.Decision)})
		case approveMethod:
			_, err = b.ApproveChatJoinRequest(ctx, &bot.ApproveChatJoinRequestParams{ChatID: s.Chat, UserID: s.User})
		case declineMethod:
			_, err = b.DeclineChatJoinRequest(ctx, &bot.DeclineChatJoinRequestParams{ChatID: s.Chat, UserID: s.User})
		default:
			return errors.New("guard: unknown delivery method")
		}
		return telegram.SafeError(err, b.Token())
	}
}

func inChat(m models.ChatMember) bool {
	switch m.Type {
	case models.ChatMemberTypeOwner, models.ChatMemberTypeAdministrator, models.ChatMemberTypeMember:
		return true
	case models.ChatMemberTypeRestricted:
		return m.Restricted != nil && m.Restricted.IsMember
	}
	return false
}

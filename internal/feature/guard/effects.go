package guard

import (
	"context"
	"errors"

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
			g.send(sh, k, source, *e.Send, direct)
		case e.ScheduleAt != nil:
			timer := *e.ScheduleAt
			ev := event{Kind: timer.Kind, QueryID: timer.QueryID, Seq: timer.Seq, For: timer.At}
			w := &eventWork{source: source, event: ev}
			at := timer.triggerAt
			if at.IsZero() {
				at = timer.At
			}
			g.deps.Scheduler.At(at, k, func(_ context.Context, sh *dispatch.Shard) { sh.DeferInternal(k, g.item(w)) })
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
		}
	}
	if log != nil {
		g.log(source, "guard event", log.Level, append([]any{"metric", log.Name, "reason", log.Reason}, log.Attrs...)...)
	}
}

func (g *Guard) send(sh *dispatch.Shard, k dispatch.Key, source Session, s sendEffect, direct bool) {
	complete := func(sh *dispatch.Shard, result sender.Result) {
		if direct {
			reason := result.Outcome.Class.String()
			if result.Dropped != 0 {
				reason = result.Dropped.String()
			}
			g.metrics.labeled("yabot_guard_direct_queue_total", "outcome", reason)
			return
		}
		kind := eventFallbackResult
		switch s.Method {
		case p0Method:
			kind = eventP0Result
		case answerMethod:
			kind = eventAnswerResult
		}
		ev := event{Kind: kind, QueryID: s.QueryID, Seq: s.Seq, SendResult: result}
		sh.DeferInternal(k, g.item(&eventWork{source: source, event: ev}))
	}
	ticket, ok := sh.Admit()
	if !ok {
		complete(sh, syntheticDelivery(sender.ErrBusy))
		return
	}
	handedOff := false
	defer func() {
		if !handedOff {
			ticket.Cancel()
		}
	}()
	err := g.deps.Sender.Enqueue(sender.Request{Class: s.Class, ChatID: s.Chat, Method: s.Method, Deadline: s.Deadline,
		Do: g.botCall(s), Done: func(result sender.Result) {
			ticket.Complete(func(_ context.Context, sh *dispatch.Shard) { complete(sh, result) })
		},
	})
	if err != nil {
		ticket.Cancel()
		handedOff = true
		complete(sh, syntheticDelivery(err))
		return
	}
	handedOff = true
}

func syntheticDelivery(err error) sender.Result {
	r := sender.Result{Outcome: telegram.Outcome{Class: telegram.Retry}}
	switch {
	case errors.Is(err, sender.ErrBusy):
		r.Dropped = sender.Busy
	case errors.Is(err, sender.ErrWouldMiss):
		r.Dropped = sender.Expired
	case errors.Is(err, sender.ErrClosed):
		r.Dropped = sender.Shutdown
	default:
		r.Outcome.Class = telegram.Fatal
	}
	return r
}

func (g *Guard) botCall(s sendEffect) func(context.Context, *bot.Bot) error {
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
		return err
	}
}

package guard

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/INKCR0W/yabot/internal/platform/dispatch"
	"github.com/INKCR0W/yabot/internal/platform/miniapp/api"
	"github.com/INKCR0W/yabot/internal/verifier"
)

const (
	checkTimeout = 8 * time.Second
	approvalWait = 3 * time.Second
)

type checkGrant struct {
	ticket dispatch.Ticket
	input  verifier.CheckInput
	kind   string
	update int64
}

type submitWaiter struct {
	seq  uint32
	call *apiCall
}

func settleWaiter(s *activeSession, response apiResponse) {
	if s.waiter != nil {
		s.waiter.call.finish(response)
		s.waiter = nil
	}
}

func (g *Guard) grantCheck(local *shardState, k dispatch.Key, w *eventWork, input verifier.CheckInput) {
	call := w.api
	s := local.sessions[k]
	s.waiter = &submitWaiter{seq: input.Seq, call: call}
	local.sessions[k] = s
	call.grant <- checkGrant{ticket: *w.ticket, input: input, kind: w.settings.Verifier, update: w.source.UpdateID}
	w.ticket = nil
}

func (g *Guard) submit(ctx context.Context, w *eventWork, payload json.RawMessage) {
	call := w.api
	g.dispatchAPI(w)
	grant, ok := <-call.grant
	if !ok {
		return
	}
	in := grant.input
	in.Payload = payload
	source := Session{Chat: in.ChatID, User: in.UserID, QueryID: in.QueryID, UpdateID: grant.update}
	k := keyOf(in.ChatID, in.UserID)
	ev := event{Kind: eventCheckResult, QueryID: in.QueryID, Seq: in.Seq,
		CheckOutcome: verifier.Retry, VerifierError: true}
	returned := false
	defer func() {
		ev.CheckedAt = g.deps.Now()
		if !returned {
			recover()
			g.observe(source, "check_panic", slog.LevelError)
		}
		grant.ticket.Complete(func(_ context.Context, sh *dispatch.Shard) {
			sh.DeferInternal(k, g.item(&eventWork{source: source, event: ev}))
		})
	}()
	v, ok := g.deps.Verifiers.Get(grant.kind)
	if !ok {
		g.observe(source, "check_verifier_missing", slog.LevelError)
		returned = true
		return
	}
	ctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()
	outcome, err := v.Check(ctx, in)
	switch {
	case err != nil && (ctx.Err() == context.DeadlineExceeded || errors.Is(err, context.DeadlineExceeded)):
		g.metrics.labeled("yabot_guard_events_total", "reason", "check_timeout")
	case err != nil:
		g.metrics.labeled("yabot_guard_events_total", "reason", "check_failed")
	case outcome < verifier.Pass || outcome > verifier.Fail:
		g.observe(source, "check_outcome_invalid", slog.LevelError)
	default:
		ev.CheckOutcome, ev.VerifierError = outcome, false
	}
	if report := g.deps.VerifierResult; report != nil && (err != nil || ev.CheckOutcome == verifier.Pass) {
		report(grant.kind, err == nil)
	}
	returned = true
}

func resultResponse(result string, attempt int) apiResponse {
	return apiResponse{status: http.StatusOK, body: resultBody{Result: result, Attempt: attempt}}
}

func (g *Guard) finishSubmission(sh *dispatch.Shard, k dispatch.Key, query string, seq uint32, response apiResponse) {
	local := g.shards.Get(sh)
	s := local.sessions[k]
	if s.QueryID != query || s.waiter == nil || s.waiter.seq != seq {
		return
	}
	settleWaiter(&s, response)
	local.sessions[k] = s
}

func (g *Guard) reply(sh *dispatch.Shard, k dispatch.Key, w *eventWork, r replyEffect) {
	switch r.Kind {
	case replyCheck:
		g.finishSubmission(sh, k, w.source.QueryID, r.Seq, resultResponse(r.Result, r.Attempt))
	case replyAwaitApproval:
		if g.shards.Get(sh).sessions[k].waiter == nil {
			return
		}
		query := w.source.QueryID
		g.deps.Scheduler.At(g.deps.Now().Add(approvalWait), k, func(_ context.Context, sh *dispatch.Shard) {
			g.finishSubmission(sh, k, query, r.Seq, resultResponse("processing", 0))
		})
	case replyGrant:
		if w.api != nil {
			g.grantCheck(g.shards.Get(sh), k, w, r.Check)
		}
	default:
		if w.api == nil {
			return
		}
		switch r.Status {
		case http.StatusNotFound:
			w.api.finish(apiResponse{status: r.Status, code: api.CodeNotFound})
		case http.StatusConflict:
			w.api.finish(apiResponse{status: r.Status, code: api.CodeConflict})
		case http.StatusOK:
			if r.Kind == replyOpen {
				w.api.finish(g.openResponse(w, r))
			} else {
				w.api.finish(resultResponse(r.Result, r.Attempt))
			}
		}
	}
}

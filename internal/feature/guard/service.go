package guard

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/INKCR0W/yabot/internal/platform/dispatch"
	"github.com/INKCR0W/yabot/internal/platform/miniapp/api"
	"github.com/INKCR0W/yabot/internal/platform/store"
	"github.com/INKCR0W/yabot/internal/tenant/chats"
)

type eventWork struct {
	source               Session
	event                event
	ack                  dispatch.Ack
	chatState            chats.ChatState
	claim                quotaClaim
	retries, opFailures  int
	api                  *apiCall
	ticket               *dispatch.Ticket
	settings             Settings
	viaLink, primaryLink bool
	lang                 string // Applicant's Telegram language, known only while handling the update.
	userChatID           int64  // Private chat from the update; a session keeps it only in private mode.
}

func (w *eventWork) cancelReservation() {
	if w.ticket != nil {
		w.ticket.Cancel()
		w.ticket = nil
	}
}

func (w *eventWork) answer(err error) {
	if w.ack != nil {
		ack := w.ack
		w.ack = nil
		ack.Done(err)
	}
}

type pendingWrite struct {
	work    *eventWork
	next    Session
	write   *persistEffect // Read-only once apply stores it; next can differ from write.Session.
	effects []effect
}

func (g *Guard) releaseClaim(w *eventWork) {
	g.quota.release(w.source.Chat, w.claim)
	w.claim = quotaClaim{}
}

func (g *Guard) item(w *eventWork) dispatch.Item {
	k := keyOf(w.source.Chat, w.source.User)
	return dispatch.Item{
		Name: joinRoute,
		Run: func(ctx context.Context, sh *dispatch.Shard) {
			if ctx.Err() != nil {
				g.abort(w, dispatch.ErrClosed)
				return
			}
			local, now := g.shards.Get(sh), g.deps.Now()
			if w.event.Kind == 0 {
				g.runApplication(sh, k, local, w, now)
				return
			}
			state := g.chatState(k.A)
			s, ev := local.sessions[k].Session, w.event
			switch ev.Kind {
			case eventChatRemoved:
				if state != chats.Removed || s.State == "" {
					return
				}
				w.source = s
			case eventBlacklisted:
				if s.State == "" {
					return
				}
				w.source = s
			case eventRecover:
				ev.ChatRemoved = state == chats.Removed
			}
			if w.api != nil {
				var proceed bool
				s, proceed = g.prepareAPI(sh, k, local, w, s, now)
				if !proceed {
					return
				}
			}
			cfg := g.chatSettings(k.A, state)
			w.settings = cfg
			p := policy{Timeout: cfg.Timeout.Duration(), MaxAttempts: cfg.MaxAttempts,
				OnFail: Decision(cfg.OnFail), OnTimeout: Decision(cfg.OnTimeout), OnClientFail: Decision(cfg.OnClientFail), OnAdProfile: Decision(cfg.OnAdProfile),
				Blacklisted: g.isBlacklisted(k.A, k.B)}
			next, effects := step(s, ev, now, p)
			if ev.Kind == eventRecover {
				spreadRecoveredExpiry(k, effects, now)
			}
			g.apply(sh, k, local, w, next, effects, now)
		},
		Abort: func(err error) { g.abort(w, err) },
	}
}

type applicationError struct{ cause error }

func (e applicationError) Error() string { return "guard: application processing failed" }
func (e applicationError) Unwrap() error { return e.cause }

func (g *Guard) abort(w *eventWork, err error) {
	var panicErr *dispatch.PanicError
	response := apiResponse{status: http.StatusNotFound, code: api.CodeNotFound}
	switch {
	case errors.As(err, &panicErr):
		g.metrics.count("yabot_guard_panics_total")
		w.answer(dispatch.Permanent(applicationError{err}))
		response = apiResponse{status: http.StatusInternalServerError, code: api.CodeInternal}
	case errors.Is(err, dispatch.ErrClosed):
		g.observe(w.source, "shutdown", slog.LevelInfo)
		w.answer(dispatch.ErrClosed)
		response = busyResponse()
	default:
		w.answer(nil)
		if w.api != nil || w.event.Kind == eventCheckResult {
			g.observe(w.source, "api_removed", slog.LevelInfo)
		}
	}
	if w.api != nil {
		w.cancelReservation()
		w.api.finish(response)
	}
}

// apply returns true when the quota claim stays with the registered pendingWrite for settlement.
func (g *Guard) apply(sh *dispatch.Shard, k dispatch.Key, local *shardState, w *eventWork, next Session, effects []effect, now time.Time) bool {
	if len(effects) == 0 || effects[0].Persist == nil {
		if next.State != StateClosed {
			g.install(local, k, next, persistEffect{}, now)
		}
		g.executeEffects(sh, k, w, effects, false)
		w.cancelReservation()
		return false
	}
	p := &pendingWrite{work: w, next: next, write: effects[0].Persist, effects: effects[1:]}
	if p.write.BestEffort {
		g.install(local, k, next, *p.write, now)
	}
	ticket, ok := sh.Admit()
	if !ok {
		g.writeFailed(sh, k, local, p, dispatch.ErrBusy, "admission", now)
		return false
	}
	sh.Hold(k)
	local.pending[k] = p
	if w.event.Kind == 0 {
		local.index(k)
	}
	handedOff := false
	defer func() {
		if !handedOff {
			ticket.Cancel()
			delete(local.pending, k)
			local.unindexIfEmpty(k)
			sh.Release(k)
		}
	}()
	err := g.deps.Store.Write(p.write.op(g.writes), func(err error) {
		ticket.Complete(dispatch.SettleOnPanic(func(_ context.Context, sh *dispatch.Shard) {
			g.finishWrite(sh, k, p, err, "commit")
		}, func(err error) { g.abort(w, err) }))
	})
	handedOff = true
	if err == nil {
		return true
	}
	ticket.Cancel()
	g.finishWrite(sh, k, p, err, "submit")
	return false
}

func (w *persistEffect) op(writes sessionWrites) store.Op {
	switch {
	case w.Session.State == StateClosed && w.Superseded.State == StateClosed:
		// A private application queued on arrival closes at once and still replaces the older session.
		w := *w
		return func(tx *sql.Tx) error {
			if err := writes.insertHistory(tx, w.Superseded, ResultSuperseded, w.At); err != nil {
				return err
			}
			return writes.closeOp(w.Session, w.Session.Result, w.At)(tx)
		}
	case w.Session.State == StateClosed:
		return writes.closeOp(w.Session, w.Session.Result, w.At)
	case w.Superseded.State == StateClosed:
		return writes.supersedeOp(w.Superseded, w.Session, w.At)
	default:
		return writes.upsertOp(w.Session)
	}
}

func (g *Guard) finishWrite(sh *dispatch.Shard, k dispatch.Key, p *pendingWrite, err error, phase string) {
	local := g.shards.Get(sh)
	if local.pending[k] != p {
		return
	}
	delete(local.pending, k)
	released := false
	defer func() {
		g.releaseClaim(p.work)
		local.unindexIfEmpty(k)
		if !released {
			sh.Release(k)
		}
	}()
	now := g.deps.Now()
	if err != nil {
		released = g.writeFailed(sh, k, local, p, err, phase, now)
		return
	}
	if !p.write.BestEffort {
		g.install(local, k, p.next, *p.write, now)
		// An active session keeps the claim; one closed on arrival returns it.
		if p.next.State != StateClosed {
			p.work.claim = quotaClaim{}
		}
	}
	sh.Release(k)
	released = true
	p.work.answer(nil)
	if p.next.State == StateClosed {
		g.sendRaidSummary(g.raid.recordResult(k.A, p.next.Result))
	}
	g.executeEffects(sh, k, p.work, p.effects, false)
	p.work.cancelReservation()
}

// writeFailed returns true if it took over the current hold or already released it.
func (g *Guard) writeFailed(sh *dispatch.Shard, k dispatch.Key, local *shardState, p *pendingWrite, err error, phase string, now time.Time) bool {
	w := p.work
	g.releaseClaim(w)
	var opErr *store.OpError
	permanent := errors.As(err, &opErr)
	level := slog.LevelInfo
	if permanent || p.write.BestEffort {
		level = slog.LevelError
	}
	if w.event.Kind == 0 {
		if phase == "admission" || phase == "submit" && errors.Is(err, store.ErrBusy) {
			reason := "admission"
			if phase == "submit" {
				reason = "write_busy"
			}
			s := w.source
			r := missedApplication(s.Chat, s.Mode, w.chatState, reason)
			g.finishApplication(sh, k, local, w, r, now)
			return false
		}
		g.observe(w.source, "write_failed", level, "phase", phase, "error_kind", writeErrorKind(err, permanent))
		var receiptErr error = applicationError{err}
		if permanent {
			receiptErr = dispatch.Permanent(receiptErr)
		}
		w.answer(receiptErr)
		return false
	}
	g.observe(w.source, "write_failed", level, "phase", phase, "error_kind", writeErrorKind(err, permanent))
	if w.api != nil {
		w.cancelReservation()
		w.api.finish(busyResponse())
		return false
	}
	if p.write.BestEffort {
		g.executeEffects(sh, k, w, p.effects, false)
		return false
	}
	if permanent {
		w.opFailures++
		if w.opFailures == 3 {
			sh.Release(k)
			next, effects := step(local.sessions[k].Session, event{Kind: eventAbandon}, now, policy{})
			g.apply(sh, k, local, w, next, effects, now)
			return true
		}
	}
	sh.Requeue(k, g.item(w), w.retries)
	w.retries++
	return true
}

func writeErrorKind(err error, permanent bool) string {
	switch {
	case permanent:
		return "op_error"
	case errors.Is(err, store.ErrAborted):
		return "aborted"
	case errors.Is(err, store.ErrBusy), errors.Is(err, dispatch.ErrBusy):
		return "busy"
	default:
		return "other"
	}
}

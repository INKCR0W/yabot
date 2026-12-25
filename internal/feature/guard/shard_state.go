package guard

import (
	"log/slog"
	"sync"
	"time"

	"github.com/a0love/yabot/internal/platform/dispatch"
)

type activeSession struct {
	Session
	waiter *submitWaiter
}

type shardState struct {
	sessions    map[dispatch.Key]activeSession
	pending     map[dispatch.Key]*pendingWrite
	byChat      map[int64]map[int64]struct{}
	recent      *recentTable
	chatVersion uint64
	// nextCooldownNotice is when the next notice is due at the steady pace; a burst runs ahead of it.
	nextCooldownNotice time.Time
}

func newShardState() *shardState {
	return &shardState{
		sessions: make(map[dispatch.Key]activeSession), pending: make(map[dispatch.Key]*pendingWrite),
		byChat: make(map[int64]map[int64]struct{}), recent: newRecentTable(),
	}
}

func (s *shardState) takeCooldownNotice(now time.Time) bool {
	due := s.nextCooldownNotice
	if due.Before(now) {
		due = now
	}
	if due.Sub(now) > (cooldownNoticeBurst-1)*cooldownNoticeInterval {
		return false
	}
	s.nextCooldownNotice = due.Add(cooldownNoticeInterval)
	return true
}

func (s *shardState) index(k dispatch.Key) {
	if s.byChat[k.A] == nil {
		s.byChat[k.A] = make(map[int64]struct{})
	}
	s.byChat[k.A][k.B] = struct{}{}
}

func (s *shardState) unindexIfEmpty(k dispatch.Key) {
	if _, active := s.sessions[k]; active || s.pending[k] != nil {
		return
	}
	delete(s.byChat[k.A], k.B)
	if len(s.byChat[k.A]) == 0 {
		delete(s.byChat, k.A)
	}
}

func (g *Guard) install(s *shardState, k dispatch.Key, next Session, write persistEffect, now time.Time) {
	old, active := s.sessions[k]
	switch {
	case next.State == StateClosed:
		if active && old.QueryID != next.QueryID {
			// The application closed on arrival and replaced the active session.
			g.closed(&old, write.Superseded)
		}
		g.closed(&old, next)
		delete(s.sessions, k)
		s.unindexIfEmpty(k)
		if active {
			g.quota.release(k.A, quotaClaim{total: true, chat: usesChatSlot(old.Session)})
			g.metrics.addActive(-1)
		}
		s.recent.record(k, next, now, write.At)
	case next.State != "":
		if !active || old.QueryID != next.QueryID {
			if active {
				g.closed(&old, write.Superseded)
				g.quota.release(k.A, quotaClaim{total: true, chat: usesChatSlot(old.Session)})
			} else {
				g.metrics.addActive(1)
			}
			s.recent.record(k, next, now, time.Time{})
		}
		s.sessions[k] = activeSession{Session: next, waiter: old.waiter}
	}
}

func (g *Guard) closed(old *activeSession, s Session) {
	settleWaiter(old, resultResponse(resultBody{Result: s.Result.APIResult()}))
	g.log(s, "guard session closed", slog.LevelInfo, "result", s.Result, "reason", s.Reason, "opened", s.Opened, "mode", s.Mode.String())
}

type quotaClaim struct{ total, chat bool }

type sessionQuota struct {
	mu                sync.Mutex
	maxChat, maxTotal int
	chats             map[int64]int
	total             int
}

func (q *sessionQuota) takeChat(chat int64) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.chats[chat] >= q.maxChat {
		return false
	}
	q.chats[chat]++
	return true
}

func (q *sessionQuota) takeTotal() bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.total >= q.maxTotal {
		return false
	}
	q.total++
	return true
}

func (q *sessionQuota) release(chat int64, claim quotaClaim) {
	if claim == (quotaClaim{}) {
		return
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if claim.total {
		q.total--
	}
	if claim.chat {
		q.chats[chat]--
		if q.chats[chat] == 0 {
			delete(q.chats, chat)
		}
	}
}

func usesChatSlot(s Session) bool { return s.State != StateDeciding || !s.Deadline.IsZero() }

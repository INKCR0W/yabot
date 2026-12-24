package sender

import (
	"container/heap"
	"time"
)

func (s *Sender) run() {
	finished := false
	defer func() {
		if !finished {
			// A Done callback can exit this goroutine. The remaining work stays owned by Sender.
			go s.run()
		}
	}()

	for {
		s.mu.Lock()
		s.loops++
		now := time.Now()
		s.advanceStop(now)
		s.resumeChats(now)
		s.observeGate(now)
		s.expireAdmissions()
		s.promoteRetries(now)
		if len(s.pauseLogs) > 0 {
			logs := s.pauseLogs
			s.pauseLogs = nil
			s.mu.Unlock()
			for _, paused := range logs {
				if paused {
					s.deps.Log.Warn("sender entered global pause")
				} else {
					s.deps.Log.Info("sender left global pause")
				}
			}
			continue
		}
		if len(s.completions) > 0 {
			c := s.completions[0]
			s.completions[0] = completion{}
			s.completions = s.completions[1:]
			if len(s.completions) == 0 {
				s.completions = nil
			}
			s.mu.Unlock()
			s.deliver(c, now)
			continue
		}
		if s.state == senderStopping && s.others.live == 0 && s.messages.live == 0 && s.empty() && len(s.retries) == 0 {
			s.finishStop(now)
			finished = true
			s.mu.Unlock()
			return
		}

		wakeAt, _ := s.gate.nextRecovery(now)
		if len(s.retries) > 0 {
			wakeAt = earlierPause(wakeAt, s.retries[0].retryAt)
		}
		if s.state == senderStopping && !s.abort {
			wakeAt = earlierPause(wakeAt, s.stopAt)
		}
		if !s.globalPause && !s.empty() {
			at, dispatched := s.dispatch(now)
			if dispatched || len(s.completions) > 0 {
				s.mu.Unlock()
				continue
			}
			wakeAt = earlierPause(wakeAt, at)
		}
		s.mu.Unlock()
		if !wakeAt.After(now) {
			wakeAt = time.Time{}
		}
		s.wait(wakeAt)
	}
}

func (s *Sender) resumeChats(now time.Time) {
	for chatID, pauses := range s.gate.chats {
		if !now.Before(pauses[methodJoinRequest]) {
			s.others.queue.unpark(chatID)
		}
		if !now.Before(pauses[methodMessage]) {
			s.messages.queue.unpark(chatID)
			delete(s.gate.chats, chatID)
		}
	}
}

func (s *Sender) wait(at time.Time) {
	var ready <-chan time.Time
	if !at.IsZero() {
		timer := time.NewTimer(time.Until(at))
		defer timer.Stop()
		ready = timer.C
	}
	select {
	case <-s.wake:
	case <-ready:
	}
}

func (s *Sender) empty() bool {
	return s.others.queue.empty() && s.messages.queue.empty()
}

// dispatch starts at most one request from each scheduler. The two never compete for workers or tokens.
func (s *Sender) dispatch(now time.Time) (time.Time, bool) {
	otherWake, other := s.dispatchOther(now)
	messageWake, message := s.dispatchMessage(now)
	return earlierPause(otherWake, messageWake), other || message
}

func (s *Sender) dispatchOther(now time.Time) (time.Time, bool) {
	if s.others.queue.empty() {
		return time.Time{}, false
	}
	var wakeAt time.Time
	entry, expired := s.others.queue.next(now, func(candidate *item) bool {
		r := candidate.request
		wakeAt = earlierPause(wakeAt, r.Deadline)
		if s.others.live == s.others.limit || !s.others.quota.canTake(r.Class) {
			return false
		}
		_, blocked := s.gate.blockedUntil(now, r.ChatID, candidate.method)
		return !blocked
	})
	s.dropAll(expired, Expired)
	if entry == nil {
		return wakeAt, false
	}
	s.others.quota.busy[entry.request.Class]++
	s.start(now, &s.others, entry)
	return time.Time{}, true
}

func (s *Sender) dispatchMessage(now time.Time) (time.Time, bool) {
	if s.messages.queue.empty() {
		return time.Time{}, false
	}
	idle := s.messages.live < s.messages.limit
	if idle && !s.messageBucket.has(now) {
		// Skip the scan until the next token; heads that expire meanwhile are dropped then.
		at, _ := s.messageBucket.next(now)
		return at, false
	}
	// With every worker busy the scan still runs, so each chat's head expires at its deadline.
	// A request behind the head expires only once it reaches the head.
	var wakeAt time.Time
	entry, expired := s.messages.queue.next(now, func(candidate *item) bool {
		r := candidate.request
		wakeAt = earlierPause(wakeAt, r.Deadline)
		if !idle || !s.messages.quota.canTake(r.Class) {
			return false
		}
		if _, blocked := s.gate.blockedUntil(now, r.ChatID, candidate.method); blocked {
			return false
		}
		if !s.chatBuckets.has(now, r.ChatID, candidate.method) {
			ready, _ := s.chatBuckets.next(now, r.ChatID, candidate.method)
			wakeAt = earlierPause(wakeAt, ready)
			return false
		}
		return true
	})
	s.dropAll(expired, Expired)
	if entry == nil {
		return wakeAt, false
	}
	s.messageBucket.take(now)
	s.chatBuckets.take(now, entry.request.ChatID, entry.method)
	s.messages.quota.busy[entry.request.Class]++
	s.start(now, &s.messages, entry)
	return time.Time{}, true
}

func (s *Sender) start(now time.Time, sched *scheduler, entry *item) {
	class := entry.request.Class
	entry.dispatchedAt = now
	run := &call{entry: entry}
	s.calls[run] = struct{}{}
	sched.live++
	s.setBusy(class)
	s.setDepth(class)
	if s.onDispatch != nil {
		s.onDispatch(now, entry)
	}
	go s.work(run)
}

func (s *Sender) dropAll(entries []*item, reason DropReason) {
	for _, entry := range entries {
		s.queueDrop(entry, reason)
	}
}

func (s *Sender) refundTokens(now time.Time, entry *item) {
	if entry.method.rateLimited() {
		s.messageBucket.refund(now)
		s.chatBuckets.refund(now, entry.request.ChatID, entry.method)
	}
}

func (s *Sender) expireAdmissions() {
	admitted := func(entry *item) bool { return entry.expireOnAdmission }
	for key := range s.expireChats {
		s.dropAll(s.others.queue.removeChat(key.class, key.chat, admitted), Expired)
		s.dropAll(s.messages.queue.removeChat(key.class, key.chat, admitted), Expired)
		delete(s.expireChats, key)
	}
}

func (s *Sender) promoteRetries(now time.Time) {
	for len(s.retries) > 0 && !now.Before(s.retries[0].retryAt) {
		entry := heap.Pop(&s.retries).(*item)
		_, expires := s.pauseStatus(now, entry)
		if expires || expiresBy(entry, now) {
			s.queueDrop(entry, Expired)
		} else {
			s.requeue(entry)
		}
	}
}

func (s *Sender) requeue(entry *item) {
	s.schedulerFor(entry).queue.requeue(entry)
	s.setDepth(entry.request.Class)
}

func (s *Sender) queueDrop(entry *item, reason DropReason) {
	s.completions = append(s.completions, completion{entry, drop(entry.result, reason)})
	s.setDepth(entry.request.Class)
}

func expiresBy(entry *item, at time.Time) bool {
	deadline := entry.request.Deadline
	return !deadline.IsZero() && !at.Before(deadline)
}

func (s *Sender) pauseStatus(now time.Time, entry *item) (blocked, expires bool) {
	until, blocked := s.gate.blockedUntil(now, entry.request.ChatID, entry.method)
	return blocked, blocked && expiresBy(entry, until)
}

func (s *Sender) observeGate(now time.Time) {
	_, paused := s.gate.globalPause(now)
	if paused != s.globalPause {
		s.globalPause = paused
		s.pauseLogs = append(s.pauseLogs, paused)
	}
	if s.metrics.set != nil {
		s.metrics.setGate(s.gate.counts(now))
	}
}

func (s *Sender) record429(now time.Time, chat int64, method methodClass, retryAfter time.Duration) {
	s.observeGate(now)
	methodUntil := activePause(now, s.gate.methods[method])
	globalUntil, _ := s.gate.globalPause(now)
	update := s.gate.record429(now, chat, method, retryAfter)
	globalExtended := update.globalUntil.After(globalUntil)
	if globalExtended {
		until := update.globalUntil
		s.healthPauseUntil.Store(&until)
	}
	s.observeGate(now)
	chatExtended := !update.chatUntil.IsZero()
	if chatExtended {
		s.messages.queue.park(chat)
		if method == methodJoinRequest { // Join requests share this queue with queries and go on when only those pause.
			s.others.queue.park(chat)
		}
	}
	methodExtended := update.methodUntil.After(methodUntil)
	if !chatExtended && !methodExtended && !globalExtended {
		return
	}
	expires := func(entry *item) bool {
		_, expires := s.pauseStatus(now, entry)
		return expires
	}
	affected := func(entry *item) bool {
		return (globalExtended || (methodExtended && entry.method == method) ||
			(chatExtended && entry.request.ChatID == chat)) && expires(entry)
	}
	for _, q := range [...]*queue{s.others.queue, s.messages.queue} {
		for class := Deadline; class <= Background; class++ {
			s.pauseScans++
			if methodExtended || globalExtended {
				s.fullPauseScans++
				s.dropAll(q.removeClass(class, affected), Expired)
			} else {
				s.dropAll(q.removeChat(class, chat, expires), Expired)
			}
		}
	}
}

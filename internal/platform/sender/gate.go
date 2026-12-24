package sender

import (
	"slices"
	"time"
)

const (
	gateBucket            = 100 * time.Millisecond
	gateBuckets           = int64(10 * time.Second / gateBucket)
	gateChatThreshold     = 3
	gateGlobalThreshold   = 30 * time.Second
	gateMaxEscalatedPause = 30 * time.Second
)

// A rateGate is ready to use at its zero value and needs external synchronization.
type rateGate struct {
	chats       map[int64]chatPauses
	methods     [methodClassCount]time.Time
	globalUntil time.Time
	windows     [methodClassCount]resultWindow
}

// chatPauses holds until when each pause rank of a chat waits. No rank recovers after a higher one.
type chatPauses [methodMessage + 1]time.Time

type gateUpdate struct {
	// chatUntil is set only when the input chat is newly paused or its pause is extended.
	chatUntil time.Time
	// methodUntil and globalUntil report active pauses after the update. Zero means inactive.
	methodUntil time.Time
	globalUntil time.Time
}

type gateCounts struct {
	chats   int
	methods int
	global  int
}

// record429 counts a 429 toward its method class. A zero retryAfter pauses nothing.
// It never pauses more urgent requests of the chat: join requests would miss their deadline in a chat where many
// messages are being checked or deleted.
func (g *rateGate) record429(now time.Time, chatID int64, class methodClass, retryAfter time.Duration) gateUpdate {
	delay := g.windows[class].record429(now, chatID, retryAfter)
	var update gateUpdate
	if retryAfter > 0 {
		until := now.Add(retryAfter)
		if chatID == 0 {
			g.methods[class] = laterPause(g.methods[class], until)
			if retryAfter > gateGlobalThreshold {
				g.globalUntil = laterPause(g.globalUntil, until)
			}
		} else {
			pauses := g.chats[chatID]
			for rank := class.pauseRank(); int(rank) < len(pauses); rank++ {
				if pauses[rank].Before(until) {
					pauses[rank] = until
					update.chatUntil = until
				}
			}
			if g.chats == nil {
				g.chats = make(map[int64]chatPauses)
			}
			g.chats[chatID] = pauses
		}
		if delay > 0 {
			g.methods[class] = laterPause(g.methods[class], now.Add(min(delay, gateMaxEscalatedPause)))
		}
	}
	update.methodUntil = activePause(now, g.methods[class])
	update.globalUntil, _ = g.globalPause(now)
	return update
}

// recordResult counts a finished attempt that was not a 429 toward its method class.
func (g *rateGate) recordResult(now time.Time, class methodClass) {
	g.windows[class].bucket(now).results++
}

func (g *rateGate) blockedUntil(now time.Time, chatID int64, class methodClass) (time.Time, bool) {
	global, _ := g.globalPause(now)
	until := laterPause(g.chats[chatID][class.pauseRank()], g.methods[class])
	until = activePause(now, laterPause(until, global))
	return until, !until.IsZero()
}

func (g *rateGate) globalPause(now time.Time) (time.Time, bool) {
	explicit := activePause(now, g.globalUntil)
	var earliest time.Time
	for _, until := range g.methods {
		if !now.Before(until) || until.IsZero() {
			return explicit, !explicit.IsZero()
		}
		earliest = earlierPause(earliest, until)
	}
	return laterPause(explicit, earliest), true
}

func (g *rateGate) nextRecovery(now time.Time) (time.Time, bool) {
	next := activePause(now, g.globalUntil)
	for _, until := range g.methods {
		next = earlierPause(next, activePause(now, until))
	}
	for _, pauses := range g.chats {
		for _, until := range pauses {
			next = earlierPause(next, activePause(now, until))
		}
	}
	return next, !next.IsZero()
}

func (g *rateGate) counts(now time.Time) gateCounts {
	var counts gateCounts
	for _, pauses := range g.chats {
		if !activePause(now, pauses[methodMessage]).IsZero() {
			counts.chats++
		}
	}
	for _, until := range g.methods {
		if !activePause(now, until).IsZero() {
			counts.methods++
		}
	}
	if _, paused := g.globalPause(now); paused {
		counts.global = 1
	}
	return counts
}

func activePause(now, until time.Time) time.Time {
	if now.Before(until) {
		return until
	}
	return time.Time{}
}

func laterPause(a, b time.Time) time.Time {
	if a.IsZero() || (!b.IsZero() && b.After(a)) {
		return b
	}
	return a
}

func earlierPause(a, b time.Time) time.Time {
	if a.IsZero() || (!b.IsZero() && b.Before(a)) {
		return b
	}
	return a
}

// A resultWindow counts responses in 0.1-second buckets, so it covers the last
// 9.9 to 10 seconds. Bucket ticks are measured from start; time.Now readings
// carry a monotonic clock, so wall clock jumps do not move them.
type resultWindow struct {
	start   time.Time
	buckets [gateBuckets]resultBucket
}

type resultBucket struct {
	tick    int64
	results int
	limited int
	longest time.Duration
	// chats holds up to gateChatThreshold distinct chats, enough to tell whether
	// the whole window reaches the threshold.
	chats [gateChatThreshold]int64
	count int
}

func (w *resultWindow) bucket(now time.Time) *resultBucket {
	if w.start.IsZero() {
		w.start = now
	}
	tick := int64(now.Sub(w.start) / gateBucket)
	b := &w.buckets[tick%gateBuckets]
	if b.tick != tick {
		*b = resultBucket{tick: tick}
	}
	return b
}

// record429 returns the longest retry_after in the window when enough distinct
// chats were rate limited and 429s are more than half of the class's responses.
func (w *resultWindow) record429(now time.Time, chatID int64, retryAfter time.Duration) time.Duration {
	b := w.bucket(now)
	b.results++
	b.limited++
	if chatID == 0 {
		return 0
	}
	b.longest = max(b.longest, retryAfter)
	if b.count < len(b.chats) && !slices.Contains(b.chats[:b.count], chatID) {
		b.chats[b.count] = chatID
		b.count++
	}
	var distinct [gateChatThreshold]int64
	var found, results, limited int
	var longest time.Duration
	for i := range w.buckets {
		prior := &w.buckets[i]
		if b.tick-prior.tick >= gateBuckets {
			continue
		}
		results += prior.results
		limited += prior.limited
		longest = max(longest, prior.longest)
		for _, chat := range prior.chats[:prior.count] {
			if found < len(distinct) && !slices.Contains(distinct[:found], chat) {
				distinct[found] = chat
				found++
			}
		}
	}
	if found >= gateChatThreshold && limited*2 > results {
		return longest
	}
	return 0
}

package guard

import (
	"time"

	"github.com/INKCR0W/yabot/internal/platform/dispatch"
)

const (
	recentTTL      = time.Hour
	recentCapacity = 100_000
)

type recentApplication struct {
	Order      dispatch.Order
	RecvMilli  int64 // Receive time in Unix milliseconds.
	QueryHash  [16]byte
	Result     Result
	DeclinedAt time.Time
	// CooldownNotified is set by the first session declined because of the cooldown that DeclinedAt started,
	// whether or not its notice arrives.
	CooldownNotified bool
}

// recentEntry links itself into the expiry order and keeps its times as Unix nanoseconds, so that a full
// table costs one small allocation per application. Times read back carry no monotonic reading and compare
// on the wall clock, as entries restored after a restart always have.
type recentEntry struct {
	prev, next *recentEntry
	key        dispatch.Key
	order      dispatch.Order
	recvMilli  int64
	queryHash  [16]byte
	result     Result
	declinedAt int64 // Zero when no cooldown has started.
	expiresAt  int64
	notified   bool
}

func (e *recentEntry) application() recentApplication {
	value := recentApplication{
		Order: e.order, RecvMilli: e.recvMilli, QueryHash: e.queryHash, Result: e.result, CooldownNotified: e.notified,
	}
	if e.declinedAt != 0 {
		value.DeclinedAt = time.Unix(0, e.declinedAt)
	}
	return value
}

func (e *recentEntry) set(value recentApplication, expiresAt int64) {
	e.order, e.recvMilli, e.queryHash, e.result = value.Order, value.RecvMilli, value.QueryHash, value.Result
	e.notified, e.expiresAt, e.declinedAt = value.CooldownNotified, expiresAt, 0
	if !value.DeclinedAt.IsZero() {
		e.declinedAt = value.DeclinedAt.UnixNano()
	}
}

type recentTable struct {
	entries        map[dispatch.Key]*recentEntry
	oldest, newest *recentEntry
}

func newRecentTable() *recentTable {
	return &recentTable{entries: make(map[dispatch.Key]*recentEntry)}
}

func (r *recentTable) get(k dispatch.Key, now time.Time) (recentApplication, bool) {
	at := now.UnixNano()
	for r.oldest != nil && at >= r.oldest.expiresAt {
		r.evict(r.oldest)
	}
	if entry := r.entries[k]; entry != nil {
		return entry.application(), true
	}
	return recentApplication{}, false
}

func (r *recentTable) advance(k dispatch.Key, order dispatch.Order, recvAt, now time.Time) {
	prev, ok := r.get(k, now)
	if ok && !order.After(prev.Order) {
		return
	}
	r.put(k, recentApplication{Order: order, RecvMilli: recvAt.UnixMilli(), DeclinedAt: prev.DeclinedAt, CooldownNotified: prev.CooldownNotified}, now)
}

func (r *recentTable) record(k dispatch.Key, s Session, now, closedAt time.Time) {
	prev, ok := r.get(k, now)
	order := s.Order()
	cooldown := s.State == StateClosed && createsCooldown(s.Result, s.Reason)
	if !ok || !prev.Order.After(order) {
		prev = recentApplication{
			Order: order, RecvMilli: s.RecvAt.UnixMilli(), QueryHash: hashQuery(s.QueryID), Result: s.Result, DeclinedAt: prev.DeclinedAt,
			CooldownNotified: prev.CooldownNotified || s.Reason == ReasonCooldown,
		}
	} else if !cooldown {
		return
	}
	if cooldown {
		prev.DeclinedAt, prev.CooldownNotified = closedAt, false
	}
	r.put(k, prev, now)
}

func (r *recentTable) put(k dispatch.Key, value recentApplication, now time.Time) {
	expiresAt := now.Add(recentTTL).UnixNano()
	entry := r.entries[k]
	if entry != nil {
		r.unlink(entry)
	} else {
		entry = &recentEntry{key: k}
		r.entries[k] = entry
	}
	entry.set(value, expiresAt)
	entry.prev = r.newest
	if r.newest != nil {
		r.newest.next = entry
	} else {
		r.oldest = entry
	}
	r.newest = entry
	if len(r.entries) > recentCapacity {
		r.evict(r.oldest)
	}
}

// erase removes the matching entries. An entry that matches only with a zero receive time is newer than the
// erasure: it stays in place, but the user's cooldown goes whenever it started.
func (r *recentTable) erase(matches privacyMatch) {
	for k, entry := range r.entries {
		if matches(k, time.UnixMilli(entry.recvMilli)) {
			r.evict(entry)
		} else if matches(k, time.Time{}) {
			entry.declinedAt, entry.notified = 0, false
		}
	}
}

func (r *recentTable) evict(entry *recentEntry) {
	delete(r.entries, entry.key)
	r.unlink(entry)
}

func (r *recentTable) unlink(entry *recentEntry) {
	if entry.prev != nil {
		entry.prev.next = entry.next
	} else {
		r.oldest = entry.next
	}
	if entry.next != nil {
		entry.next.prev = entry.prev
	} else {
		r.newest = entry.prev
	}
	entry.prev, entry.next = nil, nil
}

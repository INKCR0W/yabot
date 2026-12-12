package guard

import (
	"container/list"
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

type recentEntry struct {
	key       dispatch.Key
	value     recentApplication
	expiresAt time.Time
}

type recentTable struct {
	entries map[dispatch.Key]*list.Element
	expiry  list.List
}

func newRecentTable() *recentTable {
	return &recentTable{entries: make(map[dispatch.Key]*list.Element)}
}

func (r *recentTable) get(k dispatch.Key, now time.Time) (recentApplication, bool) {
	for oldest := r.expiry.Front(); oldest != nil; oldest = r.expiry.Front() {
		if now.Before(oldest.Value.(*recentEntry).expiresAt) {
			break
		}
		r.evict(oldest)
	}
	if elem := r.entries[k]; elem != nil {
		return elem.Value.(*recentEntry).value, true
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
	expiresAt := now.Add(recentTTL)
	if elem := r.entries[k]; elem != nil {
		entry := elem.Value.(*recentEntry)
		entry.value, entry.expiresAt = value, expiresAt
		r.expiry.MoveToBack(elem)
		return
	}
	r.entries[k] = r.expiry.PushBack(&recentEntry{key: k, value: value, expiresAt: expiresAt})
	if len(r.entries) > recentCapacity {
		r.evict(r.expiry.Front())
	}
}

func (r *recentTable) evict(elem *list.Element) {
	delete(r.entries, elem.Value.(*recentEntry).key)
	r.expiry.Remove(elem)
}

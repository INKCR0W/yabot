package guard

import (
	"testing"
	"time"

	"github.com/INKCR0W/yabot/internal/platform/dispatch"
)

func TestRecentApplicationRetainsNewerWatermarkAcrossClosure(t *testing.T) {
	now := time.Unix(1000, 0)
	k := dispatch.Key{A: -1, B: 1}
	table := newRecentTable()
	old := Session{State: StatePresenting, QueryID: "old", ReqDate: now.Unix(), UpdateID: 1, RecvAt: now}
	table.record(k, old, now, time.Time{})
	if got, ok := table.get(k, now); !ok || got.Order != old.Order() || got.QueryHash != hashQuery(old.QueryID) || got.Result != "" {
		t.Fatalf("recent application after creation = %+v, %t", got, ok)
	}

	recvAt := now.Add(time.Second)
	newer := dispatch.Order{Date: recvAt.Unix(), ID: 2}
	table.advance(k, newer, recvAt, recvAt)
	table.advance(k, old.Order(), now, recvAt)
	old.State, old.Result, old.Reason = StateClosed, ResultDeclined, ReasonTimeout
	closedAt := recvAt.Add(time.Minute)
	table.record(k, old, closedAt.Add(time.Second), closedAt)
	want := recentApplication{Order: newer, RecvMilli: recvAt.UnixMilli(), DeclinedAt: closedAt}
	if got, ok := table.get(k, closedAt.Add(time.Second)); !ok || got != want {
		t.Fatalf("recent application after older session closed = %+v, %t; want %+v", got, ok, want)
	}
	last := Session{State: StatePresenting, QueryID: "last", ReqDate: closedAt.Unix(), UpdateID: 3, RecvAt: closedAt}
	table.record(k, last, closedAt.Add(2*time.Second), time.Time{})
	want = recentApplication{Order: last.Order(), RecvMilli: last.RecvAt.UnixMilli(), QueryHash: hashQuery(last.QueryID), DeclinedAt: closedAt}
	if got, ok := table.get(k, closedAt.Add(2*time.Second)); !ok || got != want {
		t.Fatalf("recent application after newer creation = %+v, %t; want %+v", got, ok, want)
	}
}

func TestRecentApplicationStoresResultAndQualifyingCooldown(t *testing.T) {
	for _, tc := range []struct {
		name     string
		result   Result
		reason   Reason
		cooldown bool
	}{
		{"failed check", ResultDeclined, ReasonVerifyFailed, true},
		{"attempts exhausted", ResultDeclined, ReasonAttemptsExhausted, true},
		{"timeout", ResultDeclined, ReasonTimeout, true},
		{"already cooling down", ResultDeclined, ReasonCooldown, false},
		{"blacklist", ResultDeclined, ReasonBlacklisted, false},
		{"raid", ResultDeclined, ReasonRaid, false},
		{"chat limit", ResultDeclined, ReasonChatLimit, false},
		{"client failure", ResultDeclined, ReasonClientFailed, false},
		{"verifier error", ResultDeclined, ReasonVerifierError, false},
		{"timeout queued", ResultQueued, ReasonTimeout, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Unix(1000, 0)
			k := dispatch.Key{A: -1, B: 1}
			table := newRecentTable()
			priorDecline := now.Add(-time.Minute)
			prior := Session{State: StateClosed, Result: ResultDeclined, Reason: ReasonTimeout, QueryID: "prior", ReqDate: priorDecline.Unix(), UpdateID: 1}
			table.record(k, prior, priorDecline, priorDecline)
			s := Session{State: StateClosed, Result: tc.result, Reason: tc.reason, QueryID: "current", ReqDate: now.Unix(), UpdateID: 2, RecvAt: now}
			closedAt := now.Add(time.Minute)
			table.record(k, s, closedAt, closedAt)
			want := recentApplication{Order: s.Order(), RecvMilli: s.RecvAt.UnixMilli(), QueryHash: hashQuery(s.QueryID), Result: tc.result, DeclinedAt: priorDecline,
				CooldownNotified: tc.reason == ReasonCooldown}
			if tc.cooldown {
				want.DeclinedAt = closedAt
			}
			if got, ok := table.get(k, closedAt); !ok || got != want {
				t.Fatalf("recent application = %+v, %t; want %+v", got, ok, want)
			}
		})
	}
}

func TestRecentApplicationNotifiesOncePerCooldown(t *testing.T) {
	now := time.Unix(1000, 0)
	k := dispatch.Key{A: -1, B: 1}
	table := newRecentTable()
	update := int64(0)
	closeApplication := func(reason Reason) {
		update++
		table.record(k, Session{State: StateClosed, Result: ResultDeclined, Reason: reason, ReqDate: now.Unix(), UpdateID: update, RecvAt: now}, now, now)
	}
	want := func(step string, notified bool) {
		t.Helper()
		if got, ok := table.get(k, now); !ok || got.CooldownNotified != notified {
			t.Fatalf("%s: notified = %t, present = %t, want %t", step, got.CooldownNotified, ok, notified)
		}
	}
	closeApplication(ReasonVerifyFailed)
	want("cooldown started", false)
	update++
	table.record(k, Session{State: StateDeciding, Reason: ReasonCooldown, ReqDate: now.Unix(), UpdateID: update, RecvAt: now}, now, time.Time{})
	want("declined during the cooldown", true)
	update++
	table.advance(k, dispatch.Order{Date: now.Unix(), ID: update}, now, now)
	want("missed afterwards", true)
	closeApplication(ReasonBlacklisted)
	want("blacklisted afterwards", true)
	closeApplication(ReasonTimeout)
	want("next cooldown started", false)
}

func TestRecentApplicationExpirationUsesLastWrite(t *testing.T) {
	now := time.Unix(1000, 0)
	k, other := dispatch.Key{A: -1, B: 1}, dispatch.Key{A: -1, B: 2}
	table := newRecentTable()
	table.advance(k, dispatch.Order{Date: now.Unix(), ID: 1}, now, now)
	table.advance(other, dispatch.Order{Date: now.Unix(), ID: 2}, now, now)
	refresh := now.Add(time.Minute)
	table.advance(k, dispatch.Order{Date: refresh.Unix(), ID: 3}, refresh, refresh)
	if _, ok := table.get(other, now.Add(time.Hour-time.Nanosecond)); !ok {
		t.Fatal("entry expired before one hour")
	}
	if _, ok := table.get(other, now.Add(time.Hour)); ok {
		t.Fatal("reading retained the entry after its TTL")
	}
	if _, ok := table.get(k, now.Add(time.Hour)); !ok {
		t.Fatal("writing did not refresh the TTL")
	}
	if _, ok := table.get(k, refresh.Add(time.Hour)); ok {
		t.Fatal("refreshed entry did not expire")
	}
}

func TestRecentApplicationCapacityKeepsRefreshedEntry(t *testing.T) {
	now := time.Unix(1000, 0)
	table := newRecentTable()
	for i := int64(1); i <= 100_000; i++ {
		table.advance(dispatch.Key{A: -1, B: i}, dispatch.Order{Date: now.Unix(), ID: i}, now, now)
	}
	first, second := dispatch.Key{A: -1, B: 1}, dispatch.Key{A: -1, B: 2}
	table.advance(first, dispatch.Order{Date: now.Unix(), ID: 100_001}, now, now)
	table.advance(dispatch.Key{A: -1, B: 100_001}, dispatch.Order{Date: now.Unix(), ID: 100_002}, now, now)
	if _, ok := table.get(first, now); !ok {
		t.Fatal("capacity eviction dropped the refreshed entry")
	}
	if _, ok := table.get(second, now); ok {
		t.Fatal("oldest untouched entry survived capacity eviction")
	}
}

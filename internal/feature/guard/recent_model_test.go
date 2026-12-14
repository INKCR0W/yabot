package guard

import (
	"math/rand/v2"
	"strconv"
	"testing"
	"time"

	"github.com/INKCR0W/yabot/internal/platform/dispatch"
)

// recentReference is a slow reference for recentTable. It keeps every write in a log in write order; a write
// is live while it is the latest write of its key and its key has not been removed since.
type recentReference struct {
	log  []recentWrite
	live map[dispatch.Key]int // Index of the key's live write in log.
	head int                  // Every write before head is dead.
	full int                  // Writes that evicted the oldest entry for capacity.
}

type recentWrite struct {
	key       dispatch.Key
	value     recentApplication
	expiresAt time.Time
}

func newRecentReference() *recentReference {
	return &recentReference{live: make(map[dispatch.Key]int)}
}

func (m *recentReference) oldest() (int, bool) {
	for ; m.head < len(m.log); m.head++ {
		if i, ok := m.live[m.log[m.head].key]; ok && i == m.head {
			return m.head, true
		}
	}
	return 0, false
}

// contents returns the live writes from the oldest write to the newest and drops the dead ones from the log.
func (m *recentReference) contents() []recentWrite {
	out := make([]recentWrite, 0, len(m.live))
	for i := m.head; i < len(m.log); i++ {
		if j, ok := m.live[m.log[i].key]; ok && j == i {
			m.live[m.log[i].key] = len(out)
			out = append(out, m.log[i])
		}
	}
	m.log, m.head = out, 0
	return out
}

func (m *recentReference) get(k dispatch.Key, now time.Time) (recentApplication, bool) {
	for {
		i, ok := m.oldest()
		if !ok || now.Before(m.log[i].expiresAt) {
			break
		}
		delete(m.live, m.log[i].key)
	}
	if i, ok := m.live[k]; ok {
		return m.log[i].value, true
	}
	return recentApplication{}, false
}

func (m *recentReference) put(k dispatch.Key, value recentApplication, now time.Time) {
	m.log = append(m.log, recentWrite{key: k, value: value, expiresAt: now.Add(time.Hour)})
	m.live[k] = len(m.log) - 1
	if len(m.live) > 100_000 {
		i, _ := m.oldest()
		delete(m.live, m.log[i].key)
		m.full++
	}
}

// advance: a newer order replaces the application and keeps the cooldown.
func (m *recentReference) advance(k dispatch.Key, order dispatch.Order, recvAt, now time.Time) {
	prev, ok := m.get(k, now)
	if ok && !order.After(prev.Order) {
		return
	}
	m.put(k, recentApplication{Order: order, RecvMilli: recvAt.UnixMilli(), DeclinedAt: prev.DeclinedAt, CooldownNotified: prev.CooldownNotified}, now)
}

// record: a session not older than the entry replaces the application; a qualifying decline starts a new
// cooldown whatever the session's age.
func (m *recentReference) record(k dispatch.Key, s Session, now, closedAt time.Time) {
	prev, ok := m.get(k, now)
	next := prev
	current := !ok || !prev.Order.After(s.Order())
	if current {
		next.Order, next.RecvMilli, next.QueryHash, next.Result = s.Order(), s.RecvAt.UnixMilli(), hashQuery(s.QueryID), s.Result
		if s.Reason == ReasonCooldown {
			next.CooldownNotified = true
		}
	}
	declined := s.State == StateClosed && s.Result == ResultDeclined &&
		(s.Reason == ReasonVerifyFailed || s.Reason == ReasonAttemptsExhausted || s.Reason == ReasonTimeout)
	if declined {
		next.DeclinedAt, next.CooldownNotified = closedAt, false
	}
	if current || declined {
		m.put(k, next, now)
	}
}

// restore: the newest order wins, the latest qualifying decline sets the cooldown.
func (m *recentReference) restore(k dispatch.Key, row historyRow, now time.Time) {
	prev, ok := m.get(k, now)
	next := prev
	newer := !ok || row.Order.After(prev.Order)
	if newer {
		next.Order, next.RecvMilli, next.QueryHash, next.Result = row.Order, row.RecvAt.UnixMilli(), row.QueryHash, row.Result
		if row.Reason == ReasonCooldown {
			next.CooldownNotified = true
		}
	}
	declined := row.Result == ResultDeclined && row.ClosedAt.After(prev.DeclinedAt) &&
		(row.Reason == ReasonVerifyFailed || row.Reason == ReasonAttemptsExhausted || row.Reason == ReasonTimeout)
	if declined {
		next.DeclinedAt, next.CooldownNotified = row.ClosedAt, false
	}
	if newer || declined {
		m.put(k, next, row.ClosedAt)
	}
}

func (m *recentReference) erase(matches privacyMatch) {
	for k, i := range m.live {
		if matches(k, time.UnixMilli(m.log[i].value.RecvMilli)) {
			delete(m.live, k)
		} else if matches(k, time.Time{}) {
			m.log[i].value.DeclinedAt, m.log[i].value.CooldownNotified = time.Time{}, false
		}
	}
}

// sameRecentApplication compares instants, since stored times keep neither location nor monotonic reading.
func sameRecentApplication(a, b recentApplication) bool {
	return a.Order == b.Order && a.RecvMilli == b.RecvMilli && a.QueryHash == b.QueryHash && a.Result == b.Result &&
		a.CooldownNotified == b.CooldownNotified && a.DeclinedAt.IsZero() == b.DeclinedAt.IsZero() && a.DeclinedAt.Equal(b.DeclinedAt)
}

// recentContents walks the table from the oldest write to the newest and checks that the links and the map agree.
func recentContents(t *testing.T, table *recentTable) []recentWrite {
	t.Helper()
	out := make([]recentWrite, 0, len(table.entries))
	var prev *recentEntry
	for e := table.oldest; e != nil; prev, e = e, e.next {
		if e.prev != prev {
			t.Fatalf("entry %v links back to %p, want %p", e.key, e.prev, prev)
		}
		if table.entries[e.key] != e {
			t.Fatalf("entry %v in the expiry order is not the one in the map", e.key)
		}
		if len(out) == len(table.entries) {
			t.Fatalf("expiry order is longer than the map of %d entries", len(table.entries))
		}
		out = append(out, recentWrite{key: e.key, value: e.application(), expiresAt: time.Unix(0, e.expiresAt)})
	}
	if table.newest != prev {
		t.Fatalf("newest entry is %p, want the end of the expiry order %p", table.newest, prev)
	}
	if len(out) != len(table.entries) {
		t.Fatalf("expiry order holds %d entries, map holds %d", len(out), len(table.entries))
	}
	return out
}

func checkRecentContents(t *testing.T, step int, table *recentTable, ref *recentReference) {
	t.Helper()
	got, want := recentContents(t, table), ref.contents()
	if len(got) != len(want) {
		t.Fatalf("step %d: table holds %d entries, want %d", step, len(got), len(want))
	}
	for i := range got {
		if got[i].key != want[i].key || !sameRecentApplication(got[i].value, want[i].value) || !got[i].expiresAt.Equal(want[i].expiresAt) {
			t.Fatalf("step %d: entry %d = %v %+v until %v; want %v %+v until %v", step, i,
				got[i].key, got[i].value, got[i].expiresAt, want[i].key, want[i].value, want[i].expiresAt)
		}
	}
}

type recentRun struct {
	steps    int
	users    int  // Distinct users per chat.
	moving   bool // Whether the clock moves; a still clock leaves eviction to capacity and erasure.
	checkGap int  // Steps between full comparisons.
	erase    int  // One in erase steps erases a user or a chat.
	purge    int  // One in purge erasures removes a whole chat instead of one user.
}

func runRecentReference(t *testing.T, seed uint64, run recentRun) *recentReference {
	t.Helper()
	rng := rand.New(rand.NewPCG(seed, seed*0x9e3779b97f4a7c15))
	table, ref := newRecentTable(), newRecentReference()
	now := time.Unix(1_800_000_000, 0)
	results := []Result{"", ResultApproved, ResultDeclined, ResultDeclined, ResultQueued, ResultMissed, ResultSuperseded}
	reasons := []Reason{"", ReasonVerified, ReasonVerifyFailed, ReasonAttemptsExhausted, ReasonTimeout, ReasonCooldown, ReasonBlacklisted}
	states := []State{StatePresenting, StateDeciding, StateClosed, StateClosed}
	update := int64(0)
	for step := range run.steps {
		if run.moving {
			switch r := rng.IntN(1000); {
			case r < 4:
				// A large jump can make many entries expire together.
				now = now.Add(time.Duration(rng.Int64N(int64(2 * time.Hour))))
			case r < 8:
				now = now.Add(-time.Duration(rng.Int64N(int64(time.Minute))))
			case r < 300:
				now = now.Add(time.Duration(rng.Int64N(int64(20 * time.Second))))
			}
		}
		k := dispatch.Key{Space: SpaceGuard, A: -100 - int64(rng.IntN(3)), B: 1 + int64(rng.IntN(run.users))}
		update++
		// Some orders are older than or equal to the stored one.
		order := dispatch.Order{Date: now.Unix() - int64(rng.IntN(3)), ID: update - int64(rng.IntN(4))}
		recvAt := now.Add(-time.Duration(rng.Int64N(int64(5 * time.Second))))
		switch op := rng.IntN(96); {
		case rng.IntN(run.erase) == 0:
			if rng.IntN(run.purge) == 0 {
				chat := k.A
				matches := func(k dispatch.Key, _ time.Time) bool { return k.A == chat }
				table.erase(matches)
				ref.erase(matches)
				break
			}
			user, cutoff := k.B, now.Add(-time.Duration(rng.Int64N(int64(10*time.Second))))
			matches := func(k dispatch.Key, at time.Time) bool { return k.B == user && at.UnixMilli() <= cutoff.UnixMilli() }
			table.erase(matches)
			ref.erase(matches)
		case op < 30:
			got, gotOK := table.get(k, now)
			want, wantOK := ref.get(k, now)
			if gotOK != wantOK || !sameRecentApplication(got, want) {
				t.Fatalf("step %d: get(%v) = %+v, %t; want %+v, %t", step, k, got, gotOK, want, wantOK)
			}
		case op < 50:
			table.advance(k, order, recvAt, now)
			ref.advance(k, order, recvAt, now)
		case op < 85:
			s := Session{Chat: k.A, User: k.B, QueryID: string(rune('a' + rng.IntN(26))), ReqDate: order.Date, UpdateID: order.ID, RecvAt: recvAt,
				State: states[rng.IntN(len(states))], Reason: reasons[rng.IntN(len(reasons))]}
			closedAt := time.Time{}
			if s.State == StateClosed {
				s.Result = results[rng.IntN(len(results))]
				closedAt = now.Add(-time.Duration(rng.Int64N(int64(time.Second))))
			}
			table.record(k, s, now, closedAt)
			ref.record(k, s, now, closedAt)
		case op < 90:
			// A direct write replaces every field, including a stored decline time with none.
			value := recentApplication{Order: order, RecvMilli: recvAt.UnixMilli(), QueryHash: hashQuery(string(rune('a' + rng.IntN(26)))),
				Result: results[rng.IntN(len(results))], CooldownNotified: rng.IntN(2) == 0}
			if rng.IntN(2) == 0 {
				value.DeclinedAt = now.Add(-time.Duration(rng.Int64N(int64(time.Hour))))
			}
			table.put(k, value, now)
			ref.put(k, value, now)
		case op < 96:
			closedAt := now.Add(-time.Duration(rng.Int64N(int64(time.Minute))))
			row := historyRow{Chat: k.A, User: k.B, Order: order, RecvAt: recvAt, QueryHash: hashQuery(string(rune('a' + rng.IntN(26)))),
				Result: results[rng.IntN(len(results))], Reason: reasons[rng.IntN(len(reasons))], ClosedAt: time.UnixMilli(closedAt.UnixMilli()).UTC()}
			restoreRecentHistory(table, k, row, now)
			ref.restore(k, row, now)
		}
		if step%run.checkGap == 0 {
			checkRecentContents(t, step, table, ref)
		}
	}
	checkRecentContents(t, run.steps, table, ref)
	return ref
}

func TestRecentTableMatchesReference(t *testing.T) {
	for seed := uint64(1); seed <= 20; seed++ {
		t.Run(strconv.FormatUint(seed, 10), func(t *testing.T) {
			runRecentReference(t, seed, recentRun{steps: 4_000, users: 40, moving: true, checkGap: 3, erase: 25, purge: 4})
		})
	}
}

func TestRecentTableMatchesReferenceAtCapacity(t *testing.T) {
	if recentCapacity != 100_000 {
		t.Fatalf("capacity = %d, want 100000", recentCapacity)
	}
	// Three chats of 50,000 users exceed the capacity, so new keys keep evicting the oldest entry.
	ref := runRecentReference(t, 7, recentRun{steps: 300_000, users: 50_000, checkGap: 50_000, erase: 50_000, purge: 4})
	if ref.full < 1_000 {
		t.Fatalf("only %d writes evicted for capacity", ref.full)
	}
}

func TestRecentTableWriteMovesEntryToNewest(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	key := func(user int64) dispatch.Key { return dispatch.Key{Space: SpaceGuard, A: -1, B: user} }
	for _, tc := range []struct {
		name    string
		size    int
		refresh int64
		want    []int64
	}{
		{"only entry", 1, 1, []int64{1}},
		{"oldest of two", 2, 1, []int64{2, 1}},
		{"newest of two", 2, 2, []int64{1, 2}},
		{"oldest", 4, 1, []int64{2, 3, 4, 1}},
		{"middle", 4, 3, []int64{1, 2, 4, 3}},
		{"newest", 4, 4, []int64{1, 2, 3, 4}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			table := newRecentTable()
			for user := int64(1); user <= int64(tc.size); user++ {
				table.advance(key(user), dispatch.Order{Date: now.Unix(), ID: user}, now, now.Add(time.Duration(user)*time.Second))
			}
			refreshAt := now.Add(time.Minute)
			if _, ok := table.get(key(tc.refresh), refreshAt); !ok {
				t.Fatal("entry missing before the write")
			}
			table.advance(key(tc.refresh), dispatch.Order{Date: refreshAt.Unix(), ID: 100}, refreshAt, refreshAt)
			// A read does not move the entry it returns.
			table.get(key(tc.want[0]), refreshAt)
			contents := recentContents(t, table)
			if len(contents) != len(tc.want) {
				t.Fatalf("table holds %d entries, want %d", len(contents), len(tc.want))
			}
			for i, user := range tc.want {
				if contents[i].key != key(user) {
					t.Fatalf("entry %d is user %d, want %d", i, contents[i].key.B, user)
				}
			}
			// Each entry expires one hour after its own write, in write order.
			for i, user := range tc.want {
				at := now.Add(time.Duration(user)*time.Second + time.Hour)
				if user == tc.refresh {
					at = refreshAt.Add(time.Hour)
				}
				if _, ok := table.get(key(user), at.Add(-time.Nanosecond)); !ok {
					t.Fatalf("user %d expired before its TTL", user)
				}
				if _, ok := table.get(key(user), at); ok {
					t.Fatalf("user %d outlived its TTL", user)
				}
				if got := len(table.entries); got != len(tc.want)-i-1 {
					t.Fatalf("after user %d expired the table holds %d entries, want %d", user, got, len(tc.want)-i-1)
				}
			}
			recentContents(t, table)
		})
	}
}

func TestRecentTableExpiresEveryDueEntryAtOnce(t *testing.T) {
	start := time.Unix(1_800_000_000, 0)
	table := newRecentTable()
	for user := int64(1); user <= 1000; user++ {
		at := start.Add(time.Duration(user) * time.Millisecond)
		table.advance(dispatch.Key{Space: SpaceGuard, A: -1, B: user}, dispatch.Order{Date: at.Unix(), ID: user}, at, at)
	}
	// The entry written at 600 ms expires exactly now; the one written at 601 ms one millisecond later.
	now := start.Add(600*time.Millisecond + time.Hour)
	if _, ok := table.get(dispatch.Key{Space: SpaceGuard, A: -1, B: 601}, now); !ok {
		t.Fatal("entry one millisecond from its TTL expired")
	}
	contents := recentContents(t, table)
	if len(contents) != 400 || contents[0].key.B != 601 || contents[399].key.B != 1000 {
		t.Fatalf("table holds %d entries from user %d, want 400 from user 601", len(contents), contents[0].key.B)
	}
	if _, ok := table.get(dispatch.Key{Space: SpaceGuard, A: -1, B: 1}, start.Add(2*time.Hour)); ok || len(table.entries) != 0 {
		t.Fatalf("table holds %d entries after all expired", len(table.entries))
	}
	recentContents(t, table)
	table.advance(dispatch.Key{Space: SpaceGuard, A: -1, B: 1}, dispatch.Order{Date: start.Unix(), ID: 2000}, start, start.Add(2*time.Hour))
	if contents := recentContents(t, table); len(contents) != 1 {
		t.Fatalf("emptied table holds %d entries after one write", len(contents))
	}
}

func TestRecentTableHoldsExactlyCapacity(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	key := func(user int64) dispatch.Key { return dispatch.Key{Space: SpaceGuard, A: -1, B: user} }
	table := newRecentTable()
	for user := int64(1); user <= recentCapacity; user++ {
		table.advance(key(user), dispatch.Order{Date: now.Unix(), ID: user}, now, now)
	}
	if _, ok := table.get(key(1), now); !ok || len(table.entries) != recentCapacity {
		t.Fatalf("full table holds %d entries, oldest present %t", len(table.entries), ok)
	}
	// Rewriting an entry of a full table evicts nothing.
	table.advance(key(recentCapacity), dispatch.Order{Date: now.Unix(), ID: recentCapacity + 1}, now, now)
	if _, ok := table.get(key(1), now); !ok || len(table.entries) != recentCapacity {
		t.Fatalf("rewrite in a full table left %d entries, oldest present %t", len(table.entries), ok)
	}
	table.advance(key(recentCapacity+1), dispatch.Order{Date: now.Unix(), ID: recentCapacity + 2}, now, now)
	if _, ok := table.get(key(1), now); ok {
		t.Fatal("oldest entry survived the write past capacity")
	}
	if _, ok := table.get(key(2), now); !ok || len(table.entries) != recentCapacity {
		t.Fatalf("write past capacity left %d entries, second oldest present %t", len(table.entries), ok)
	}
	contents := recentContents(t, table)
	if contents[0].key != key(2) || contents[len(contents)-1].key != key(recentCapacity+1) || contents[len(contents)-2].key != key(recentCapacity) {
		t.Fatalf("expiry order runs from user %d to %d", contents[0].key.B, contents[len(contents)-1].key.B)
	}
}

func TestRecentTableDirectWriteReplacesDeclineTime(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	k := dispatch.Key{Space: SpaceGuard, A: -1, B: 1}
	first, second := now.Add(-time.Minute), now.Add(-time.Second)
	for _, tc := range []struct {
		name          string
		before, after time.Time
	}{
		{"none to none", time.Time{}, time.Time{}},
		{"none to set", time.Time{}, second},
		{"set to none", first, time.Time{}},
		{"set to another", first, second},
		{"set to the same", first, first},
	} {
		t.Run(tc.name, func(t *testing.T) {
			table := newRecentTable()
			before := recentApplication{Order: dispatch.Order{Date: now.Unix(), ID: 1}, RecvMilli: 5, QueryHash: hashQuery("a"), Result: ResultDeclined,
				DeclinedAt: tc.before, CooldownNotified: true}
			table.put(k, before, now)
			if got, ok := table.get(k, now); !ok || !sameRecentApplication(got, before) {
				t.Fatalf("first read = %+v, %t; want %+v", got, ok, before)
			}
			after := recentApplication{Order: dispatch.Order{Date: now.Unix(), ID: 2}, RecvMilli: 6, DeclinedAt: tc.after}
			table.put(k, after, now)
			if got, ok := table.get(k, now); !ok || !sameRecentApplication(got, after) {
				t.Fatalf("second read = %+v, %t; want %+v", got, ok, after)
			}
		})
	}
}

func TestRecentTableEraseRemovesOrClearsCooldown(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	cutoff := now.Add(-time.Second)
	declinedAt := now.Add(-time.Minute)
	key := func(chat, user int64) dispatch.Key { return dispatch.Key{Space: SpaceGuard, A: chat, B: user} }
	table := newRecentTable()
	for i, entry := range []struct {
		k      dispatch.Key
		recvAt time.Time
	}{
		{key(-1, 1), cutoff.Add(-time.Second)},                                      // Received before the cutoff.
		{key(-2, 1), cutoff.Add(time.Millisecond)},                                  // Received after the cutoff.
		{key(-1, 2), cutoff.Add(-time.Second)},                                      // Another user.
		{key(-3, 1), cutoff.Truncate(time.Millisecond).Add(999 * time.Microsecond)}, // Same millisecond as the cutoff.
		{key(-4, 1), cutoff.Add(2 * time.Millisecond)},                              // Received after the cutoff.
	} {
		table.put(entry.k, recentApplication{Order: dispatch.Order{Date: now.Unix(), ID: int64(i + 1)}, RecvMilli: entry.recvAt.UnixMilli(),
			DeclinedAt: declinedAt, CooldownNotified: true}, now.Add(time.Duration(i)*time.Second))
	}
	table.erase(func(k dispatch.Key, at time.Time) bool { return k.B == 1 && at.UnixMilli() <= cutoff.UnixMilli() })

	contents := recentContents(t, table)
	want := []struct {
		k        dispatch.Key
		declined bool
	}{{key(-2, 1), false}, {key(-1, 2), true}, {key(-4, 1), false}}
	if len(contents) != len(want) {
		t.Fatalf("table holds %d entries after erasure, want %d", len(contents), len(want))
	}
	for i, w := range want {
		got := contents[i]
		if got.key != w.k || got.value.DeclinedAt.IsZero() == w.declined || got.value.CooldownNotified != w.declined || got.value.Order.ID == 0 {
			t.Fatalf("entry %d = %v %+v; want %v with cooldown %t", i, got.key, got.value, w.k, w.declined)
		}
	}
	// A kept entry keeps its place in the expiry order.
	if _, ok := table.get(key(-2, 1), now.Add(time.Second+time.Hour)); ok {
		t.Fatal("kept entry outlived the TTL of its last write")
	}
	if _, ok := table.get(key(-4, 1), now.Add(time.Second+time.Hour)); !ok {
		t.Fatal("kept entry expired early")
	}

	table.erase(func(k dispatch.Key, _ time.Time) bool { return k.A == -4 })
	if contents := recentContents(t, table); len(contents) != 1 || contents[0].key != key(-1, 2) {
		t.Fatalf("chat erasure left %+v", contents)
	}
}

package sender

import (
	"slices"
	"testing"
	"time"
)

func TestRateGateChatPause(t *testing.T) {
	now := time.Unix(100, 0)
	until := now.Add(5 * time.Second)
	var gate rateGate
	if got := gate.record429(now, -1, methodMessage, 5*time.Second); got != (gateUpdate{chatUntil: until}) {
		t.Fatalf("record429() = %+v, want chat pause until %v", got, until)
	}
	for _, tc := range []struct {
		name  string
		at    time.Time
		chat  int64
		class methodClass
		want  time.Time
	}{
		{"affected chat", now, -1, methodMessage, until},
		{"same chat, different method", now, -1, methodOther, until},
		{"another chat", now, -2, methodMessage, time.Time{}},
		{"no chat", now, 0, methodMessage, time.Time{}},
		{"one nanosecond before recovery", until.Add(-time.Nanosecond), -1, methodMessage, until},
		{"at recovery", until, -1, methodMessage, time.Time{}},
		{"after recovery", until.Add(time.Nanosecond), -1, methodMessage, time.Time{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, paused := gate.blockedUntil(tc.at, tc.chat, tc.class)
			checkGateTime(t, got, paused, tc.want)
		})
	}
}

func TestRateGateChatPauseSparesMoreUrgentMethods(t *testing.T) {
	now := time.Unix(100, 0)
	all := []methodClass{methodJoinRequest, methodQuery, methodMessage, methodOther}
	for class, paused := range map[methodClass][]methodClass{
		methodJoinRequest: all,
		methodQuery:       {methodQuery, methodMessage, methodOther},
		methodMessage:     {methodMessage, methodOther},
		methodOther:       {methodMessage, methodOther},
	} {
		var gate rateGate
		until := now.Add(2 * time.Second)
		if got := gate.record429(now, -1, class, 2*time.Second); got != (gateUpdate{chatUntil: until}) {
			t.Fatalf("record429(%s) = %+v, want chat pause until %v", class, got, until)
		}
		for _, blocked := range all {
			want := time.Time{}
			if slices.Contains(paused, blocked) {
				want = until
			}
			if got, _ := gate.blockedUntil(now, -1, blocked); !got.Equal(want) {
				t.Errorf("after a 429 for %s, %s is paused until %v, want %v", class, blocked, got, want)
			}
		}
		if got := gate.record429(now, -1, class, time.Second); got != (gateUpdate{}) {
			t.Errorf("shorter record429(%s) = %+v, want no change", class, got)
		}
	}
}

func TestRateGateMethodEscalation(t *testing.T) {
	for _, tc := range []struct {
		name       string
		span       time.Duration
		chats      [3]int64
		thirdClass methodClass
		upgrades   bool
	}{
		{"three different chats", 3 * time.Second, [3]int64{1, 2, 3}, methodMessage, true},
		{"one chat three times", 3 * time.Second, [3]int64{1, 1, 1}, methodMessage, false},
		{"two different chats", 3 * time.Second, [3]int64{1, 2, 1}, methodMessage, false},
		{"one nanosecond inside the window", 10*time.Second - time.Nanosecond, [3]int64{1, 2, 3}, methodMessage, true},
		{"exactly ten seconds", 10 * time.Second, [3]int64{1, 2, 3}, methodMessage, false},
		{"over ten seconds", 10*time.Second + time.Nanosecond, [3]int64{1, 2, 3}, methodMessage, false},
		{"different method class", 3 * time.Second, [3]int64{1, 2, 3}, methodOther, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			start := time.Unix(100, 0)
			now := start.Add(tc.span)
			var gate rateGate
			gate.record429(start, tc.chats[0], methodMessage, 6*time.Second)
			gate.record429(start.Add(time.Second), tc.chats[1], methodMessage, 13*time.Second)
			update := gate.record429(now, tc.chats[2], tc.thirdClass, 4*time.Second)
			var want time.Time
			if tc.upgrades {
				want = now.Add(13 * time.Second)
			}
			if !update.methodUntil.Equal(want) || !update.globalUntil.IsZero() {
				t.Fatalf("record429() = %+v, want method pause until %v and no global pause", update, want)
			}
			got, paused := gate.blockedUntil(now, 9, methodMessage)
			checkGateTime(t, got, paused, want)
			got, paused = gate.blockedUntil(now, 9, methodOther)
			checkGateTime(t, got, paused, time.Time{})
		})
	}
}

func TestRateGateRetryAfter(t *testing.T) {
	for _, tc := range []struct {
		name       string
		chatID     int64
		retryAfter time.Duration
		wantDelay  time.Duration
		global     bool
	}{
		{"no chat pauses the method class", 0, 5 * time.Second, 5 * time.Second, false},
		{"zero retry after pauses nothing", 1, 0, 0, false},
		{"negative retry after pauses nothing", 0, -3 * time.Second, 0, false},
		{"exactly thirty seconds with chat", 1, 30 * time.Second, 30 * time.Second, false},
		{"exactly thirty seconds without chat", 0, 30 * time.Second, 30 * time.Second, false},
		{"over thirty seconds without chat", 0, 30*time.Second + time.Nanosecond, 30*time.Second + time.Nanosecond, true},
		{"over thirty seconds with chat", 1, 30*time.Second + time.Nanosecond, 30*time.Second + time.Nanosecond, false},
		{"thirty-one seconds with chat", 1, 31 * time.Second, 31 * time.Second, false},
		{"thirty-one seconds without chat", 0, 31 * time.Second, 31 * time.Second, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Unix(100, 0)
			var until time.Time
			if tc.wantDelay > 0 {
				until = now.Add(tc.wantDelay)
			}
			var gate rateGate
			var want gateUpdate
			var wantCounts gateCounts
			switch {
			case tc.wantDelay == 0:
			case tc.chatID == 0:
				want.methodUntil = until
				wantCounts = gateCounts{methods: 1}
			default:
				want.chatUntil = until
				wantCounts = gateCounts{chats: 1}
			}
			if tc.global {
				want.globalUntil = until
				wantCounts.global = 1
			}
			if got := gate.record429(now, tc.chatID, methodMessage, tc.retryAfter); got != want {
				t.Fatalf("record429() = %+v, want %+v", got, want)
			}
			if got := gate.counts(now); got != wantCounts {
				t.Fatalf("counts() = %+v, want %+v", got, wantCounts)
			}
			got, paused := gate.blockedUntil(now, tc.chatID, methodMessage)
			checkGateTime(t, got, paused, until)
			got, paused = gate.blockedUntil(now, 2, methodJoinRequest)
			checkGateTime(t, got, paused, want.globalUntil)
			got, paused = gate.globalPause(until)
			checkGateTime(t, got, paused, time.Time{})
		})
	}
}

func TestRateGateAllMethodsPaused(t *testing.T) {
	for _, explicitDelay := range []time.Duration{0, 31 * time.Second} {
		t.Run(explicitDelay.String(), func(t *testing.T) {
			now := time.Unix(100, 0)
			first := now.Add(3 * time.Second)
			var gate rateGate
			if explicitDelay > 0 {
				gate.record429(now, 0, methodOther, explicitDelay)
			}
			gate.record429(now, 0, methodJoinRequest, 8*time.Second)
			gate.record429(now, 0, methodQuery, 6*time.Second)
			gate.record429(now, 0, methodOther, 5*time.Second)
			update := gate.record429(now, 0, methodMessage, 3*time.Second)
			until := now.Add(max(3*time.Second, explicitDelay))
			if !update.globalUntil.Equal(until) || !update.methodUntil.Equal(first) {
				t.Fatalf("record429() = %+v, want method until %v and global until %v", update, first, until)
			}
			got, paused := gate.globalPause(until.Add(-time.Nanosecond))
			checkGateTime(t, got, paused, until)
			got, paused = gate.blockedUntil(now, 2, methodJoinRequest)
			checkGateTime(t, got, paused, now.Add(max(8*time.Second, explicitDelay)))
			got, paused = gate.nextRecovery(now)
			checkGateTime(t, got, paused, first)
			if counts := gate.counts(now); counts.methods != 4 || counts.global != 1 {
				t.Fatalf("counts() = %+v, want four method pauses and one global pause", counts)
			}
			got, paused = gate.globalPause(until)
			checkGateTime(t, got, paused, time.Time{})
			got, paused = gate.blockedUntil(until, 2, methodMessage)
			checkGateTime(t, got, paused, time.Time{})
		})
	}
	t.Run("method pauses outlast explicit pause", func(t *testing.T) {
		start := time.Unix(100, 0)
		now := start.Add(5 * time.Second)
		until := start.Add(35 * time.Second)
		var gate rateGate
		gate.record429(start, 0, methodOther, 31*time.Second)
		gate.record429(now, 0, methodJoinRequest, 30*time.Second)
		gate.record429(now, 0, methodQuery, 30*time.Second)
		gate.record429(now, 0, methodOther, 30*time.Second)
		update := gate.record429(now, 0, methodMessage, 30*time.Second)
		if !update.globalUntil.Equal(until) {
			t.Errorf("record429().globalUntil = %v, want %v", update.globalUntil, until)
		}
		got, paused := gate.globalPause(now)
		checkGateTime(t, got, paused, until)
	})
}

func TestRateGatePauseExtension(t *testing.T) {
	for _, tc := range []struct {
		name    string
		chatID  int64
		initial time.Duration
		global  bool
	}{
		{"chat", 1, 10 * time.Second, false},
		{"method", 0, 10 * time.Second, false},
		{"long chat pause", 1, 40 * time.Second, false},
		{"method and global", 0, 40 * time.Second, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Unix(100, 0)
			initial := tc.initial
			var gate rateGate
			for _, event := range []struct {
				offset     time.Duration
				retryAfter time.Duration
				wantDelay  time.Duration
				changes    bool
			}{
				{0, initial, initial, true},
				{time.Second, initial - 2*time.Second, initial, false},
				{2 * time.Second, initial - 2*time.Second, initial, false},
				{3 * time.Second, initial, initial + 3*time.Second, true},
			} {
				at, until := now.Add(event.offset), now.Add(event.wantDelay)
				got := gate.record429(at, tc.chatID, methodMessage, event.retryAfter)
				var want gateUpdate
				if tc.chatID == 0 {
					want.methodUntil = until
				} else if event.changes {
					want.chatUntil = until
				}
				if tc.global {
					want.globalUntil = until
				}
				if got != want {
					t.Fatalf("record429() at %v = %+v, want %+v", event.offset, got, want)
				}
				blockedUntil, paused := gate.blockedUntil(at, tc.chatID, methodMessage)
				checkGateTime(t, blockedUntil, paused, until)
			}
		})
	}
}

func TestRateGateEscalationWithExistingPause(t *testing.T) {
	now := time.Unix(100, 0)
	var gate rateGate
	gate.record429(now, 0, methodMessage, 20*time.Second)
	gate.record429(now, 1, methodMessage, time.Second)
	gate.record429(now, 2, methodMessage, 5*time.Second)
	for _, tc := range []struct {
		retryAfter time.Duration
		wantDelay  time.Duration
	}{
		{time.Second, 20 * time.Second},
		{25 * time.Second, 25 * time.Second},
		{3590 * time.Second, 30 * time.Second},
	} {
		t.Run(tc.retryAfter.String(), func(t *testing.T) {
			until := now.Add(tc.wantDelay)
			update := gate.record429(now, 3, methodMessage, tc.retryAfter)
			if !update.methodUntil.Equal(until) {
				t.Fatalf("method pause = %v, want %v", update.methodUntil, until)
			}
		})
	}
}

func TestRateGateLatestApplicablePause(t *testing.T) {
	start := time.Unix(100, 0)
	now := start.Add(20 * time.Second)
	var gate rateGate
	gate.record429(start, 0, methodJoinRequest, 31*time.Second)
	gate.record429(now, 1, methodMessage, 18*time.Second)
	gate.record429(now, 0, methodMessage, 15*time.Second)
	for _, tc := range []struct {
		name  string
		chat  int64
		class methodClass
		until time.Time
	}{
		{"chat", 1, methodMessage, now.Add(18 * time.Second)},
		{"method", 2, methodMessage, now.Add(15 * time.Second)},
		{"global", 2, methodOther, start.Add(31 * time.Second)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, paused := gate.blockedUntil(now, tc.chat, tc.class)
			checkGateTime(t, got, paused, tc.until)
		})
	}
}

func TestRateGateMethodPauseOutlastsChat(t *testing.T) {
	start := time.Unix(100, 0)
	now := start.Add(2 * time.Second)
	var gate rateGate
	gate.record429(start, 1, methodMessage, 5*time.Second)
	gate.record429(start.Add(time.Second), 2, methodMessage, 5*time.Second)
	gate.record429(now, 3, methodMessage, time.Second)
	got, paused := gate.blockedUntil(now, 3, methodMessage)
	checkGateTime(t, got, paused, start.Add(7*time.Second))
}

func TestRateGateChatless429DoesNotCountTowardEscalation(t *testing.T) {
	start := time.Unix(100, 0)
	now := start.Add(4 * time.Second)
	var gate rateGate
	gate.record429(start, 0, methodMessage, 2*time.Second)
	gate.record429(start.Add(3*time.Second), 1, methodMessage, 5*time.Second)
	gate.record429(now, 2, methodMessage, 5*time.Second)
	got, paused := gate.blockedUntil(now, 3, methodMessage)
	checkGateTime(t, got, paused, time.Time{})
}

func TestRateGateRecoveryAndCounts(t *testing.T) {
	t.Run("one recovery after another", func(t *testing.T) {
		now := time.Unix(100, 0)
		var gate rateGate
		gate.record429(now, 2, methodMessage, time.Second)
		gate.record429(now, 1, methodJoinRequest, time.Second)
		gate.record429(now, 3, methodOther, 4*time.Second)
		gate.record429(now, 0, methodMessage, 3*time.Second)
		gate.record429(now, 0, methodJoinRequest, 31*time.Second)
		for _, tc := range []struct {
			at     time.Duration
			next   time.Duration
			counts gateCounts
		}{
			{0, time.Second, gateCounts{chats: 3, methods: 2, global: 1}},
			{time.Second, 3 * time.Second, gateCounts{chats: 1, methods: 2, global: 1}},
			{3 * time.Second, 4 * time.Second, gateCounts{chats: 1, methods: 1, global: 1}},
			{4 * time.Second, 31 * time.Second, gateCounts{methods: 1, global: 1}},
			{31 * time.Second, 0, gateCounts{}},
		} {
			at := now.Add(tc.at)
			if got := gate.counts(at); got != tc.counts {
				t.Fatalf("counts() at %v = %+v, want %+v", tc.at, got, tc.counts)
			}
			var want time.Time
			if tc.next != 0 {
				want = now.Add(tc.next)
			}
			got, ok := gate.nextRecovery(at)
			if !got.Equal(want) || ok != !want.IsZero() {
				t.Fatalf("nextRecovery() at %v = (%v, %v), want (%v, %v)", tc.at, got, ok, want, !want.IsZero())
			}
		}
	})
	t.Run("explicit global pause recovers first", func(t *testing.T) {
		start := time.Unix(100, 0)
		now := start.Add(5 * time.Second)
		globalUntil := start.Add(31 * time.Second)
		chatUntil := start.Add(35 * time.Second)
		var gate rateGate
		gate.record429(start, 0, methodMessage, 31*time.Second)
		gate.record429(start, 1, methodMessage, 31*time.Second)
		update := gate.record429(now, 1, methodMessage, 30*time.Second)
		if !update.chatUntil.Equal(chatUntil) {
			t.Fatalf("record429().chatUntil = %v, want %v", update.chatUntil, chatUntil)
		}
		got, ok := gate.nextRecovery(now)
		checkGateTime(t, got, ok, globalUntil)
		got, ok = gate.nextRecovery(globalUntil)
		checkGateTime(t, got, ok, chatUntil)
	})
	t.Run("explicit global pause recovers before derived pause", func(t *testing.T) {
		start := time.Unix(100, 0)
		now := start.Add(5 * time.Second)
		var gate rateGate
		gate.record429(start, 0, methodMessage, 31*time.Second)
		for _, class := range []methodClass{methodJoinRequest, methodMessage, methodQuery, methodOther} {
			gate.record429(now, 0, class, 30*time.Second)
		}
		got, ok := gate.nextRecovery(now)
		checkGateTime(t, got, ok, start.Add(31*time.Second))
	})
}

func TestRateGateScattered429PausesOnlyChats(t *testing.T) {
	start := time.Unix(100, 0)
	for _, class := range []methodClass{methodJoinRequest, methodQuery, methodMessage, methodOther} {
		var gate rateGate
		// One response in twenty is a 429, spread over different chats.
		for i := range 400 {
			now := start.Add(time.Duration(i) * 25 * time.Millisecond)
			chat := int64(i/20 + 1)
			if i%20 != 0 {
				gate.recordResult(now, class)
				continue
			}
			update := gate.record429(now, chat, class, 2*time.Second)
			if !update.methodUntil.IsZero() {
				t.Fatalf("429 %d for %s paused the method class: %+v", i/20, class, update)
			}
			got, paused := gate.blockedUntil(now, chat, class)
			checkGateTime(t, got, paused, now.Add(2*time.Second))
		}
	}
}

func TestRateGateConcentrated429PausesClass(t *testing.T) {
	now := time.Unix(100, 0)
	var gate rateGate
	gate.recordResult(now, methodMessage)
	gate.recordResult(now, methodMessage)
	gate.record429(now, 1, methodMessage, 2*time.Second)
	gate.record429(now, 2, methodMessage, 3*time.Second)
	update := gate.record429(now, 3, methodMessage, 2*time.Second)
	until := now.Add(3 * time.Second)
	if !update.methodUntil.Equal(until) {
		t.Fatalf("record429() = %+v, want method pause until %v", update, until)
	}
	got, paused := gate.blockedUntil(now, 9, methodMessage)
	checkGateTime(t, got, paused, until)
}

func TestRateGateChatless429IgnoresRatio(t *testing.T) {
	now := time.Unix(100, 0)
	var gate rateGate
	for range 100 {
		gate.recordResult(now, methodOther)
	}
	until := now.Add(4 * time.Second)
	if update := gate.record429(now, 0, methodOther, 4*time.Second); !update.methodUntil.Equal(until) {
		t.Fatalf("record429() = %+v, want method pause until %v", update, until)
	}
}

func TestRateGateChatless429CountsAsLimited(t *testing.T) {
	now := time.Unix(100, 0)
	var gate rateGate
	for range 3 {
		gate.recordResult(now, methodMessage)
	}
	gate.record429(now, 0, methodMessage, time.Second)
	later := now.Add(2 * time.Second)
	gate.record429(later, 1, methodMessage, 2*time.Second)
	gate.record429(later, 2, methodMessage, 2*time.Second)
	// Four 429s out of seven responses.
	update := gate.record429(later, 3, methodMessage, 2*time.Second)
	if until := later.Add(2 * time.Second); !update.methodUntil.Equal(until) {
		t.Fatalf("record429() = %+v, want method pause until %v", update, until)
	}
}

func TestRateGateWindowBoundary(t *testing.T) {
	// Starting off a whole second catches windows that bucket by wall clock seconds.
	start := time.Unix(100, 900*int64(time.Millisecond))
	for _, tc := range []struct {
		name    string
		elapsed time.Duration
		// earlier are recorded at start: 429s from chats 1 and 2, or successes.
		earlier429 bool
		pauses     bool
	}{
		{"429s at 9.2s still count", 9200 * time.Millisecond, true, true},
		{"429s at 9.95s still count", 9950 * time.Millisecond, true, true},
		{"429s at 10.05s no longer count", 10050 * time.Millisecond, true, false},
		{"successes at 9.2s still count", 9200 * time.Millisecond, false, false},
		{"successes at 9.95s still count", 9950 * time.Millisecond, false, false},
		{"successes at 10.05s no longer count", 10050 * time.Millisecond, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var gate rateGate
			later := start.Add(tc.elapsed)
			if tc.earlier429 {
				gate.record429(start, 1, methodMessage, time.Second)
				gate.record429(start, 2, methodMessage, time.Second)
				gate.recordResult(later, methodMessage)
			} else {
				for range 4 {
					gate.recordResult(start, methodMessage)
				}
				gate.record429(later, 1, methodMessage, time.Second)
				gate.record429(later, 2, methodMessage, time.Second)
			}
			update := gate.record429(later, 3, methodMessage, time.Second)
			if paused := !update.methodUntil.IsZero(); paused != tc.pauses {
				t.Fatalf("record429() = %+v, want method pause %v", update, tc.pauses)
			}
		})
	}
}

func TestRateGateWindowBucketWidth(t *testing.T) {
	start := time.Unix(100, 0)
	t.Run("successes after the window start still count", func(t *testing.T) {
		var gate rateGate
		gate.recordResult(start, methodMessage)
		for range 3 {
			gate.recordResult(start.Add(900*time.Millisecond), methodMessage)
		}
		later := start.Add(10050 * time.Millisecond)
		gate.record429(later, 1, methodMessage, time.Second)
		gate.record429(later, 2, methodMessage, time.Second)
		// Three 429s out of six responses.
		if update := gate.record429(later, 3, methodMessage, time.Second); !update.methodUntil.IsZero() {
			t.Fatalf("record429() = %+v, want no method pause", update)
		}
	})
	t.Run("429s after the window start still count", func(t *testing.T) {
		var gate rateGate
		gate.record429(start, 1, methodMessage, 2*time.Second)
		gate.record429(start.Add(950*time.Millisecond), 2, methodMessage, 2*time.Second)
		later := start.Add(10150 * time.Millisecond)
		gate.record429(later, 3, methodMessage, 2*time.Second)
		update := gate.record429(later, 4, methodMessage, 2*time.Second)
		if until := later.Add(2 * time.Second); !update.methodUntil.Equal(until) {
			t.Fatalf("record429() = %+v, want method pause until %v", update, until)
		}
	})
}

func TestRateGateWindowBucketGranularity(t *testing.T) {
	start := time.Unix(100, 0)
	var gate rateGate
	gate.recordResult(start, methodMessage)
	for range 3 {
		gate.recordResult(start.Add(950*time.Millisecond), methodMessage)
	}
	// The successes are 9.9 seconds old and must still dilute the 429s.
	later := start.Add(10850 * time.Millisecond)
	gate.record429(later, 1, methodMessage, 2*time.Second)
	gate.record429(later, 2, methodMessage, 2*time.Second)
	if update := gate.record429(later, 3, methodMessage, 2*time.Second); !update.methodUntil.IsZero() {
		t.Fatalf("record429() = %+v, want no method pause", update)
	}
}

func TestRateGateRepeatedChatInBucket(t *testing.T) {
	now := time.Unix(100, 0)
	var gate rateGate
	gate.record429(now, 1, methodMessage, time.Second)
	gate.record429(now, 1, methodMessage, time.Second)
	gate.record429(now, 2, methodMessage, time.Second)
	update := gate.record429(now, 3, methodMessage, time.Second)
	if until := now.Add(time.Second); !update.methodUntil.Equal(until) {
		t.Fatalf("record429() = %+v, want method pause until %v", update, until)
	}
}

func TestRateGateZeroRetryAfterCountsWithoutPausing(t *testing.T) {
	now := time.Unix(100, 0)
	var gate rateGate
	if update := gate.record429(now, 1, methodMessage, 0); update != (gateUpdate{}) {
		t.Fatalf("record429() with zero retry_after = %+v, want no pause", update)
	}
	gate.record429(now, 2, methodMessage, 0)
	if update := gate.record429(now, 3, methodMessage, 0); update != (gateUpdate{}) {
		t.Fatalf("third zero retry_after = %+v, want no pause", update)
	}
	// The earlier zero-delay 429s complete the distinct chats; the pause lasts the longest retry_after.
	update := gate.record429(now, 4, methodMessage, 2*time.Second)
	if until := now.Add(2 * time.Second); !update.methodUntil.Equal(until) {
		t.Fatalf("record429() = %+v, want method pause until %v", update, until)
	}
}

func TestRateGateRatioBoundary(t *testing.T) {
	for _, tc := range []struct {
		name    string
		results int
		pauses  bool
	}{
		{"exactly half", 3, false},
		{"over half", 2, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Unix(100, 0)
			var gate rateGate
			for range tc.results {
				gate.recordResult(now, methodMessage)
			}
			gate.record429(now, 1, methodMessage, 2*time.Second)
			gate.record429(now, 2, methodMessage, 2*time.Second)
			update := gate.record429(now, 3, methodMessage, 2*time.Second)
			if paused := !update.methodUntil.IsZero(); paused != tc.pauses {
				t.Fatalf("record429() = %+v, want method pause %v", update, tc.pauses)
			}
		})
	}
}

func TestRateGateRatioWindowSlides(t *testing.T) {
	start := time.Unix(100, 0)
	var gate rateGate
	for range 10 {
		gate.recordResult(start, methodMessage)
	}
	burst := func(at time.Duration, first int64) gateUpdate {
		now := start.Add(at)
		gate.record429(now, first, methodMessage, time.Second)
		gate.record429(now, first+1, methodMessage, time.Second)
		return gate.record429(now, first+2, methodMessage, time.Second)
	}
	if update := burst(9*time.Second+999*time.Millisecond, 1); !update.methodUntil.IsZero() {
		t.Fatalf("record429() with earlier results in the window = %+v, want no method pause", update)
	}
	// The earlier results leave the window, and the next burst is mostly 429s.
	if update := burst(19*time.Second, 4); update.methodUntil.IsZero() {
		t.Fatalf("record429() after results left the window = %+v, want method pause", update)
	}
	// The burst leaves the window too, so the ratio falls back to half.
	for range 3 {
		gate.recordResult(start.Add(29*time.Second), methodMessage)
	}
	if update := burst(29*time.Second, 7); !update.methodUntil.IsZero() {
		t.Fatalf("record429() after the burst left the window = %+v, want no method pause", update)
	}
}

func checkGateTime(t *testing.T, got time.Time, ok bool, want time.Time) {
	t.Helper()
	if !got.Equal(want) || ok != !want.IsZero() {
		t.Fatalf("got (%v, %v), want (%v, %v)", got, ok, want, !want.IsZero())
	}
}

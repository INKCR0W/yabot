package guard

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/INKCR0W/yabot/internal/platform/scheduler"
)

func TestRaidMeterSlidingWindow(t *testing.T) {
	for _, tc := range []struct {
		name string
		rate int
		old  int
	}{
		{"minimum rate", 1, 10},
		{"maximum rate", 50, 500},
		{"more requests than retained samples", 50, 1000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clock := scheduler.NewFakeClock(time.Unix(1000, 0))
			meter := newRaidMeter(clock.Now)
			for i := 1; i <= tc.old; i++ {
				if got, want := meter.record(-1, tc.rate), i > tc.rate*10; got != want {
					t.Fatalf("raid after %d requests = %t; want %t", i, got, want)
				}
			}
			clock.Advance(time.Second)
			if meter.record(-2, tc.rate) {
				t.Fatal("activity in a different chat triggered the raid")
			}
			if !meter.record(-1, tc.rate) {
				t.Fatal("rate above the threshold did not trigger the raid")
			}
			clock.Advance(9*time.Second - time.Nanosecond)
			if got := meter.active(func(int64) int { return tc.rate }); got != 1 {
				t.Fatalf("active raids before window edge = %d; want 1", got)
			}
			clock.Advance(time.Nanosecond)
			if got := meter.active(func(int64) int { return tc.rate }); got != 0 {
				t.Fatalf("active raids at window edge = %d; want 0", got)
			}
		})
	}
}

func TestRaidMeterUpdatesRateAndReleasesIdleChats(t *testing.T) {
	clock := scheduler.NewFakeClock(time.Unix(1000, 0))
	meter := newRaidMeter(clock.Now)
	for range 10 {
		meter.record(-1, 2)
	}
	if !meter.record(-1, 1) || meter.active(func(int64) int { return 1 }) != 1 {
		t.Fatal("lowering the rate did not apply to earlier requests in the window")
	}
	if meter.active(func(int64) int { return 2 }) != 0 || meter.record(-1, 2) {
		t.Fatal("raising the rate did not clear the raid")
	}
	meter.sweep()
	clock.Advance(10 * time.Second)
	meter.record(-2, 1)
	meter.sweep()
	if got := len(meter.chats); got != 1 {
		t.Fatalf("retained raid chat entries = %d; want 1", got)
	}
	clock.Advance(10 * time.Second)
	meter.sweep()
	if got := len(meter.chats); got != 0 {
		t.Fatalf("retained raid chat entries = %d; want 0", got)
	}
}

func TestRaidMeterCountsConcurrentApplications(t *testing.T) {
	clock := scheduler.NewFakeClock(time.Unix(1000, 0))
	meter := newRaidMeter(clock.Now)
	start := make(chan struct{})
	var workers sync.WaitGroup
	var requestsDuringRaid atomic.Int32
	for range 40 {
		workers.Go(func() {
			<-start
			if meter.record(-1, 1) {
				requestsDuringRaid.Add(1)
			}
			meter.record(-2, 1)
		})
	}
	close(start)
	workers.Wait()
	if got := requestsDuringRaid.Load(); got != 30 {
		t.Fatalf("requests made above the threshold = %d; want 30", got)
	}
	if got := meter.active(func(int64) int { return 1 }); got != 2 {
		t.Fatalf("active raids = %d; want 2", got)
	}
}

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
				want := i > tc.rate*10
				if got, _, _ := meter.record(-1, tc.rate); got != want {
					t.Fatalf("raid after %d requests = %t; want %t", i, got, want)
				}
			}
			clock.Advance(time.Second)
			if raiding, _, _ := meter.record(-2, tc.rate); raiding {
				t.Fatal("activity in a different chat triggered the raid")
			}
			if raiding, _, _ := meter.record(-1, tc.rate); !raiding {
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
	if raiding, _, _ := meter.record(-1, 1); !raiding || meter.active(func(int64) int { return 1 }) != 1 {
		t.Fatal("lowering the rate did not apply to earlier requests in the window")
	}
	if meter.active(func(int64) int { return 2 }) != 0 {
		t.Fatal("raising the rate did not clear the active raid count")
	}
	if raiding, _, _ := meter.record(-1, 2); raiding {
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
	var raidsStarted atomic.Int32
	for range 40 {
		workers.Go(func() {
			<-start
			raiding, started, _ := meter.record(-1, 1)
			if raiding {
				requestsDuringRaid.Add(1)
			}
			if started {
				raidsStarted.Add(1)
			}
			meter.record(-2, 1)
		})
	}
	close(start)
	workers.Wait()
	if got := requestsDuringRaid.Load(); got != 30 {
		t.Fatalf("requests made above the threshold = %d; want 30", got)
	}
	if got := raidsStarted.Load(); got != 1 {
		t.Fatalf("raid starts in the same chat = %d; want 1", got)
	}
	if got := meter.active(func(int64) int { return 1 }); got != 2 {
		t.Fatalf("active raids = %d; want 2", got)
	}
	clock.Advance(10 * time.Minute)
	ended := meter.sweep()
	if len(ended) != 2 || ended[0].chatID == ended[1].chatID {
		t.Fatalf("sweep ended %d raids; want one per chat", len(ended))
	}
	for _, record := range ended {
		if record.applications != 40 {
			t.Fatalf("chat %d applications = %d; want 40", record.chatID, record.applications)
		}
	}
}

func TestRaidMeterSweepsQuietRaidAfterSamplesAreReclaimed(t *testing.T) {
	const chatID = -1
	start := time.Unix(1000, 0)
	clock := scheduler.NewFakeClock(start)
	meter := newRaidMeter(clock.Now)
	for range 15 {
		if raiding, started, ended := meter.record(chatID, 2); raiding || started || ended != nil {
			t.Fatal("below-threshold requests changed raid state")
		}
	}
	if raiding, started, ended := meter.record(chatID, 1); !raiding || !started || ended != nil {
		t.Fatal("lowering the threshold did not start one raid")
	}
	clock.Advance(45 * time.Second)
	if ended := meter.sweep(); len(ended) != 0 {
		t.Fatalf("sample cleanup ended the raid: %+v", *ended[0])
	}
	for i := 1; i <= 11; i++ {
		if raiding, started, ended := meter.record(chatID, 1); raiding != (i == 11) || started || ended != nil {
			t.Fatalf("request %d after sample cleanup: raiding = %t, started = %t, ended = %+v", i, raiding, started, ended)
		}
	}
	lastExceeded := clock.Now()
	clock.Advance(11 * time.Second)
	if raiding, started, ended := meter.record(chatID, 1); raiding || started || ended != nil {
		t.Fatal("the isolated request changed raid state")
	}
	clock.Advance(start.Add(10 * time.Minute).Sub(clock.Now()))
	if ended := meter.sweep(); len(ended) != 0 {
		t.Fatalf("raid ended before ten quiet minutes: %+v", *ended[0])
	}
	clock.Advance(lastExceeded.Add(10 * time.Minute).Sub(clock.Now()))
	want := raidRecord{chatID: chatID, startedAt: start, lastExceededAt: lastExceeded, applications: 23}
	if ended := meter.sweep(); len(ended) != 1 || *ended[0] != want {
		t.Fatalf("ended records = %+v; want one record %+v", ended, want)
	}
	clock.Advance(10 * time.Second)
	if ended := meter.sweep(); len(ended) != 0 {
		t.Fatal("sweep ended the raid twice")
	}
}

func TestRaidMeterSeparatesRaidsAtQuietBoundary(t *testing.T) {
	const chatID = -1
	for _, tc := range []struct {
		name string
		end  func(*raidMeter) *raidRecord
	}{
		{"application", nil},
		{"result", func(m *raidMeter) *raidRecord { return m.recordResult(chatID, ResultApproved) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			firstStart := time.Unix(1000, 0)
			clock := scheduler.NewFakeClock(firstStart)
			meter := newRaidMeter(clock.Now)
			for range 11 {
				meter.record(chatID, 1)
			}
			clock.Advance(10*time.Minute - time.Nanosecond)
			for range 10 {
				if raiding, started, ended := meter.record(chatID, 1); raiding || started || ended != nil {
					t.Fatal("raid changed state before the quiet boundary")
				}
			}
			clock.Advance(time.Nanosecond)
			var endedByResult *raidRecord
			if tc.end != nil {
				endedByResult = tc.end(meter)
			}
			raiding, started, endedByApplication := meter.record(chatID, 1)
			if !raiding || !started {
				t.Fatal("the next above-threshold request did not start a new raid")
			}
			ended := endedByApplication
			if tc.end != nil {
				if endedByApplication != nil {
					t.Fatal("application ended the raid already ended by the result")
				}
				ended = endedByResult
			}
			want := raidRecord{chatID: chatID, startedAt: firstStart, lastExceededAt: firstStart, applications: 21}
			if ended == nil || *ended != want {
				t.Fatalf("first raid = %+v; want %+v", ended, want)
			}
			secondStart := clock.Now()
			clock.Advance(10 * time.Minute)
			want = raidRecord{chatID: chatID, startedAt: secondStart, lastExceededAt: secondStart, applications: 11}
			if ended := meter.sweep(); len(ended) != 1 || *ended[0] != want {
				t.Fatalf("ended records = %+v; want one record %+v", ended, want)
			}
		})
	}
}

func TestRaidMeterCountsOnlyApprovalDeclineAndQueueDuringRaid(t *testing.T) {
	const chatID = -1
	start := time.Unix(1000, 0)
	clock := scheduler.NewFakeClock(start)
	meter := newRaidMeter(clock.Now)
	if ended := meter.recordResult(chatID, ResultApproved); ended != nil {
		t.Fatalf("result ended a raid before the first application: %+v", ended)
	}
	for range 11 {
		meter.record(chatID, 1)
	}
	clock.Advance(10*time.Minute - time.Nanosecond)
	for _, result := range []Result{
		ResultApproved, ResultDeclined, ResultDeclined, ResultQueued, ResultQueued, ResultQueued,
		ResultExpired, ResultMissed, ResultWithdrawn, ResultBotLostRights, ResultChatClosed, ResultSuperseded, ResultError,
	} {
		if ended := meter.recordResult(chatID, result); ended != nil {
			t.Fatalf("result %q ended the raid before the boundary: %+v", result, ended)
		}
	}
	meter.recordResult(-2, ResultApproved)
	clock.Advance(time.Nanosecond)
	ended := meter.recordResult(chatID, ResultMissed)
	want := raidRecord{chatID: chatID, startedAt: start, lastExceededAt: start, applications: 11, approved: 1, declined: 2, queued: 3}
	if ended == nil || *ended != want {
		t.Fatalf("ended raid = %+v; want %+v", ended, want)
	}
	if ended := meter.sweep(); len(ended) != 0 {
		t.Fatal("sweep ended the raid already ended by the result")
	}
}

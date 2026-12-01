package erasure_test

import (
	"sync"
	"testing"

	"github.com/INKCR0W/yabot/internal/tenant/erasure"
)

func TestCleanAcrossErasure(t *testing.T) {
	const userID = 1
	gate := erasure.New()
	before := gate.Mark()
	checkClean(t, gate, userID, erasure.Mark{}, false)
	checkClean(t, gate, userID, before, true)

	end := gate.Begin(userID)
	during := gate.Mark()
	checkClean(t, gate, userID, before, false)
	checkClean(t, gate, userID, during, false)
	end()

	for _, tc := range []struct {
		name string
		mark erasure.Mark
		want bool
	}{
		{name: "before", mark: before},
		{name: "during", mark: during},
		{name: "after", mark: gate.Mark(), want: true},
		{name: "zero"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkClean(t, gate, userID, tc.mark, tc.want)
		})
	}
}

func TestCleanIsScopedToBucket(t *testing.T) {
	const erasedUser = 1
	for _, tc := range []struct {
		name   string
		userID int64
		clean  bool
	}{
		{name: "different bucket", userID: 2, clean: true},
		{name: "same bucket", userID: 4097},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gate := erasure.New()
			before := gate.Mark()
			end := gate.Begin(erasedUser)
			checkClean(t, gate, tc.userID, before, tc.clean)
			end()
			checkClean(t, gate, tc.userID, before, tc.clean)
			checkClean(t, gate, tc.userID, gate.Mark(), true)
		})
	}
}

func TestEndInvalidatesEarlierMarksAcrossBucketChanges(t *testing.T) {
	const userID, otherUserID = 1, 2
	gate := erasure.New()
	end := gate.Begin(userID)
	beforeOtherChanges := gate.Mark()
	for range 4 {
		endOther := gate.Begin(otherUserID)
		endOther()
	}
	beforeEnd := gate.Mark()
	end()
	afterEnd := gate.Mark()

	for _, tc := range []struct {
		name string
		mark erasure.Mark
		want bool
	}{
		{name: "before other bucket changes", mark: beforeOtherChanges},
		{name: "after other bucket changes but before end", mark: beforeEnd},
		{name: "after end", mark: afterEnd, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkClean(t, gate, userID, tc.mark, tc.want)
		})
	}
}

func TestCleanWithOverlappingErasures(t *testing.T) {
	const userID = 1
	for _, firstEnd := range []int{0, 1} {
		gate := erasure.New()
		ends := [2]func(){gate.Begin(userID), gate.Begin(userID)}
		checkClean(t, gate, userID, gate.Mark(), false)
		ends[firstEnd]()
		checkClean(t, gate, userID, gate.Mark(), false)
		ends[1-firstEnd]()
		checkClean(t, gate, userID, gate.Mark(), true)
	}
}

func TestEndIsIdempotent(t *testing.T) {
	const userID = 1
	gate := erasure.New()
	end := gate.Begin(userID)
	end()
	after := gate.Mark()
	end()
	checkClean(t, gate, userID, after, true)
}

func TestConcurrentErasures(t *testing.T) {
	const workers = 24
	users := []int64{1, 2, 4097}
	gate := erasure.New()
	for range 8 {
		start := make(chan struct{})
		release := make(chan struct{})
		var begun, ended sync.WaitGroup
		begun.Add(workers)
		for i := range workers {
			userID := users[i%len(users)]
			ended.Go(func() {
				<-start
				end := gate.Begin(userID)
				checkClean(t, gate, userID, gate.Mark(), false)
				begun.Done()
				<-release
				end()
				for range 4 {
					end := gate.Begin(userID)
					checkClean(t, gate, userID, gate.Mark(), false)
					end()
				}
			})
		}
		before := gate.Mark()
		close(start)
		begun.Wait()
		during := gate.Mark()
		for _, userID := range users {
			checkClean(t, gate, userID, during, false)
		}
		close(release)
		ended.Wait()

		after := gate.Mark()
		for _, userID := range users {
			checkClean(t, gate, userID, before, false)
			checkClean(t, gate, userID, during, false)
			checkClean(t, gate, userID, after, true)
		}
	}
}

func TestConcurrentCallsToSameEnd(t *testing.T) {
	const userID = 1
	gate := erasure.New()
	end := gate.Begin(userID)
	start := make(chan struct{})
	var calls sync.WaitGroup
	for range 24 {
		calls.Go(func() {
			<-start
			end()
			checkClean(t, gate, userID, gate.Mark(), true)
		})
	}
	close(start)
	calls.Wait()
}

func TestRejectedMarksStayInvalidWhenErasureEnds(t *testing.T) {
	const (
		userID            = 1
		rounds            = 512
		observers         = 8
		attemptsPerWorker = 8
	)
	otherUsers := []int64{2, 3, 4, 5}

	gate := erasure.New()
	for round := range rounds {
		end := gate.Begin(userID)
		during := gate.Mark()
		checkClean(t, gate, userID, during, false)

		start := make(chan struct{})
		var workers sync.WaitGroup
		var rejected [observers][]erasure.Mark
		for i := range rejected {
			workers.Go(func() {
				<-start
				for range attemptsPerWorker {
					if gate.Clean(userID, during) {
						t.Errorf("round %d: Clean accepted a mark taken during erasure", round+1)
					}
					mark := gate.Mark()
					if !gate.Clean(userID, mark) {
						rejected[i] = append(rejected[i], mark)
					}
				}
			})
		}
		for _, otherUser := range otherUsers {
			workers.Go(func() {
				<-start
				for range attemptsPerWorker {
					endOther := gate.Begin(otherUser)
					endOther()
				}
			})
		}
		workers.Go(func() {
			<-start
			end()
		})
		close(start)
		workers.Wait()

		// Check before the next round can invalidate marks from this round.
		for _, marks := range rejected {
			for _, mark := range marks {
				if gate.Clean(userID, mark) {
					t.Fatalf("round %d: mark rejected during erasure became clean after end", round+1)
				}
			}
		}
		checkClean(t, gate, userID, during, false)
		checkClean(t, gate, userID, gate.Mark(), true)
	}
}

func checkClean(t *testing.T, gate *erasure.Gate, userID int64, mark erasure.Mark, want bool) {
	t.Helper()
	if got := gate.Clean(userID, mark); got != want {
		t.Errorf("Clean for user %d = %t, want %t", userID, got, want)
	}
}

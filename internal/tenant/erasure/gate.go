// Package erasure coordinates identity writes with user erasure. Writers take
// a Mark before verification or an external call and check Clean at the commit point.
package erasure

import "sync"

const bucketCount = 4096

// Initialize a Gate with New. It is safe for concurrent use and must not be
// copied after first use.
type Gate struct {
	mu      sync.Mutex
	seq     uint64
	buckets [bucketCount]bucketState
}

type Mark struct {
	sequence uint64
}

type bucketState struct {
	last   uint64
	active int
}

func New() *Gate {
	return &Gate{seq: 1}
}

func (g *Gate) Mark() Mark {
	g.mu.Lock()
	defer g.mu.Unlock()
	return Mark{sequence: g.seq}
}

// Clean requires a mark from this gate. The zero mark is always invalid.
func (g *Gate) Clean(userID int64, m Mark) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	bucket := g.buckets[bucketIndex(userID)]
	return m.sequence != 0 && bucket.active == 0 && bucket.last <= m.sequence
}

// Begin starts an erasure. The returned end function is safe to call repeatedly
// and concurrently.
func (g *Gate) Begin(userID int64) (end func()) {
	g.mu.Lock()
	bucket := &g.buckets[bucketIndex(userID)]
	g.seq++
	bucket.last = g.seq
	bucket.active++
	g.mu.Unlock()

	// All operations linearize under the same lock. An end sets its bucket's last
	// above every earlier mark and at or below every later mark.
	return sync.OnceFunc(func() {
		g.mu.Lock()
		defer g.mu.Unlock()
		g.seq++
		bucket.last = g.seq
		bucket.active--
	})
}

func bucketIndex(userID int64) int {
	return int(uint64(userID) % bucketCount)
}

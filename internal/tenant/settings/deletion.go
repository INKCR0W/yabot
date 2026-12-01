package settings

import "sync/atomic"

const (
	deletionBuckets    = 256
	deletionActiveBits = 16
	deletionActiveMask = 1<<deletionActiveBits - 1
)

type deletionBucket struct {
	// Read the generation and active count together when issuing an identity token.
	state atomic.Uint64
}

// IdentityToken is scoped to the issuing registry and user. Its zero value masks the actor.
type IdentityToken struct {
	bucket *deletionBucket
	userID int64
	state  uint64
}

// IdentityToken captures erasure state before live authorization. An erasure in the same bucket
// invalidates the token if it is active at capture or starts before the write check.
func (r *Registry) IdentityToken(userID int64) IdentityToken {
	bucket := r.deletionBucket(userID)
	return IdentityToken{bucket: bucket, userID: userID, state: bucket.state.Load()}
}

func (r *Registry) validIdentityToken(userID int64, token IdentityToken) bool {
	bucket := r.deletionBucket(userID)
	return token.bucket == bucket && token.userID == userID &&
		token.state&deletionActiveMask == 0 &&
		token.state>>deletionActiveBits == bucket.state.Load()>>deletionActiveBits
}

func (r *Registry) deletionBucket(userID int64) *deletionBucket {
	// Collisions can also anonymize overlapping public writes from other users.
	hash := uint64(userID)
	hash ^= hash >> 32
	hash ^= hash >> 16
	hash ^= hash >> 8
	return &r.deletions[hash%deletionBuckets]
}

func (b *deletionBucket) begin() bool {
	for {
		state := b.state.Load()
		if state&deletionActiveMask == deletionActiveMask {
			return false
		}
		if b.state.CompareAndSwap(state, state+(1<<deletionActiveBits)+1) {
			return true
		}
	}
}

func (b *deletionBucket) finish() {
	b.state.Add(^uint64(0))
}

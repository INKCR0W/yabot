package peerlist

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"time"

	"github.com/INKCR0W/yabot/internal/platform/app"
	"github.com/INKCR0W/yabot/internal/platform/store"
	"github.com/INKCR0W/yabot/internal/tenant/contract"
)

type Kind string

const (
	Blacklist Kind  = "blacklist"
	Operators Kind  = "operators"
	Global    int64 = 0
	MaxPeerID int64 = 1<<52 - 1
)

const (
	ErrStale listError = "peerlist: authorization is stale"
	ErrFull  listError = "peerlist: chat list is full"
)

type listError string

func (e listError) Error() string { return string(e) }

type Entry struct {
	PeerID  int64
	AddedAt time.Time // UTC, with second precision.
}

type Store interface {
	// Write calls done once per accepted operation, in queue order after the transaction ends.
	Write(op store.Op, done func(error)) error
	Read() *sql.DB
}

type Deps struct {
	Store Store
	Now   func() time.Time // Defaults to time.Now.
}

type Lists struct {
	store Store
	now   func() time.Time

	mu      sync.RWMutex
	members membership
}

var (
	_ app.Component       = (*Lists)(nil)
	_ contract.ChatPurger = (*Lists)(nil)
)

type listKey struct {
	chatID int64
	kind   Kind
}

type membership map[listKey]map[int64]struct{}

func (m membership) add(key listKey, peerID int64) {
	peers := m[key]
	if peers == nil {
		peers = make(map[int64]struct{})
		m[key] = peers
	}
	peers[peerID] = struct{}{}
}

func (m membership) remove(key listKey, peerID int64) {
	peers := m[key]
	delete(peers, peerID)
	if len(peers) == 0 {
		delete(m, key)
	}
}

func (m membership) contains(key listKey, peerID int64) bool {
	_, ok := m[key][peerID]
	return ok
}

func New(d Deps) (*Lists, error) {
	if d.Store == nil {
		return nil, errors.New("peerlist: store is required")
	}
	if d.Now == nil {
		d.Now = time.Now
	}
	return &Lists{store: d.Store, now: d.Now, members: make(membership)}, nil
}

func (l *Lists) Name() string { return componentName }

// Start preloads membership before any caller starts using the lists.
func (l *Lists) Start(ctx context.Context) error {
	loaded, err := loadMembership(ctx, l.store.Read())
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	l.mu.Lock()
	l.members = loaded
	l.mu.Unlock()
	return nil
}

func (l *Lists) Stop(context.Context) error { return nil }

func (l *Lists) Blacklisted(chatID, userID int64) bool {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.members.contains(listKey{chatID, Blacklist}, userID) ||
		l.members.contains(listKey{Global, Blacklist}, userID)
}

func (l *Lists) Banned(chatID int64) bool {
	return l.Listed(Blacklist, Global, chatID)
}

// Listed reports whether peerID is on the list; chatID Global with Blacklist is the global blacklist.
func (l *Lists) Listed(kind Kind, chatID, peerID int64) bool {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.members.contains(listKey{chatID, kind}, peerID)
}

func (l *Lists) Count(kind Kind, chatID int64) int {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return len(l.members[listKey{chatID, kind}])
}

func (l *Lists) Operator(chatID, userID int64) bool {
	return l.Listed(Operators, chatID, userID)
}

// Add checks valid inside the transaction. A nil valid skips the check.
// valid must return promptly and must not wait for a store write.
func (l *Lists) Add(ctx context.Context, kind Kind, chatID, peerID int64, valid func() bool) error {
	key := listKey{chatID, kind}
	var inserted bool
	return l.write(ctx, func(tx *sql.Tx) error {
		if valid != nil && !valid() {
			return ErrStale
		}
		var err error
		inserted, err = insertPeer(tx, key, peerID, l.now)
		return err
	}, func() {
		if inserted {
			l.mu.Lock()
			l.members.add(key, peerID)
			l.mu.Unlock()
		}
	})
}

// Remove uses the same validity check as Add and reports whether an entry was deleted.
func (l *Lists) Remove(ctx context.Context, kind Kind, chatID, peerID int64, valid func() bool) (bool, error) {
	key := listKey{chatID, kind}
	var removed bool
	err := l.write(ctx, func(tx *sql.Tx) error {
		if valid != nil && !valid() {
			return ErrStale
		}
		var err error
		removed, err = deletePeer(tx, key, peerID)
		return err
	}, func() {
		if removed {
			l.mu.Lock()
			l.members.remove(key, peerID)
			l.mu.Unlock()
		}
	})
	return err == nil && removed, err
}

// PurgeChat requires a non-nil valid and checks it inside each batch's transaction.
func (l *Lists) PurgeChat(ctx context.Context, chatID int64, valid func() bool) error {
	for {
		var deleted []listPeer
		err := l.write(ctx, func(tx *sql.Tx) error {
			if !valid() {
				return contract.ErrAborted
			}
			var err error
			deleted, err = deleteChatPeers(tx, chatID)
			return err
		}, func() {
			l.mu.Lock()
			defer l.mu.Unlock()
			for _, peer := range deleted {
				l.members.remove(listKey{chatID, peer.kind}, peer.peerID)
			}
		})
		if err != nil {
			return err
		}
		if len(deleted) < purgeBatchSize {
			return nil
		}
	}
}

func (l *Lists) write(ctx context.Context, op store.Op, apply func()) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	done := make(chan error, 1)
	if err := l.store.Write(op, func(err error) {
		if err == nil {
			apply()
		}
		done <- err
	}); err != nil {
		return err
	}
	// An accepted operation can commit after cancellation, so wait for its cache update.
	return <-done
}

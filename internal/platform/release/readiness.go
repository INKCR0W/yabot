package release

import (
	"context"
	"sync"
	"sync/atomic"
	"time"
)

const readyDelay = 60 * time.Second

// Readiness is the component that confirms a release on trial once it has proven to work.
type Readiness struct {
	manager   *Manager
	pollOnce  sync.Once
	firstPoll chan struct{}
	isReady   atomic.Bool
	done      chan struct{}
}

func NewReadiness(manager *Manager) *Readiness {
	return &Readiness{manager: manager, firstPoll: make(chan struct{}), done: make(chan struct{})}
}

func (*Readiness) Name() string { return "release" }

// Start must be called only once. Canceling ctx ends the wait for confirmation.
func (r *Readiness) Start(ctx context.Context) error {
	go r.run(ctx)
	return nil
}

// Stop only waits: the context given to Start must be canceled first.
func (r *Readiness) Stop(ctx context.Context) error {
	select {
	case <-r.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// PollSucceeded reports that Telegram answered a poll. It never blocks and may be called repeatedly and concurrently.
func (r *Readiness) PollSucceeded() {
	r.pollOnce.Do(func() { close(r.firstPoll) })
}

// Ready reports whether the program has run long enough after its first successful poll. It may be called concurrently.
func (r *Readiness) Ready() bool { return r.isReady.Load() }

func (r *Readiness) run(ctx context.Context) {
	defer close(r.done)
	select {
	case <-r.firstPoll:
	case <-ctx.Done():
		return
	}
	timer := time.NewTimer(readyDelay)
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-ctx.Done():
		return
	}
	if ctx.Err() != nil {
		return
	}
	r.manager.confirm()
	r.isReady.Store(true)
}

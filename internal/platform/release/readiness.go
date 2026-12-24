package release

import (
	"context"
	"sync"
	"sync/atomic"
	"time"
)

const (
	readyDelay     = 60 * time.Second
	updateInterval = time.Hour
)

type ReadinessDeps struct {
	Manager *Manager
	Updater *Updater // Nil turns update checks off.
	// Channel returns the channel to look for updates on. Updater needs it.
	Channel func() Channel
	// OnReady runs once when the program becomes ready, before any OnUpdate call. isConfirmed reports whether
	// that ended the trial of this release, and started is when Start was called. It must return immediately. Nil is allowed.
	OnReady func(isConfirmed bool, started time.Time)
	// OnUpdate receives each newer version once, and again after CheckNow. It must return immediately. Nil means that the version is only logged.
	OnUpdate func(version string)
}

// Readiness is the component that confirms a release on trial once it has proven to work, and then looks for updates.
type Readiness struct {
	deps      ReadinessDeps
	pollOnce  sync.Once
	firstPoll chan struct{}
	checkDue  chan struct{} // Holds at most one request.
	isReady   atomic.Bool
	done      chan struct{}
}

func NewReadiness(deps ReadinessDeps) *Readiness {
	return &Readiness{deps: deps, firstPoll: make(chan struct{}), checkDue: make(chan struct{}, 1), done: make(chan struct{})}
}

func (*Readiness) Name() string { return "release" }

// Start must be called only once. Canceling ctx ends the wait for confirmation and any update check.
func (r *Readiness) Start(ctx context.Context) error {
	go r.run(ctx, time.Now())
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

// CheckNow asks for an update check without waiting for the next period. A check that has not started yet
// serves every request made so far. It never blocks and may be called at any time and concurrently.
func (r *Readiness) CheckNow() {
	select {
	case r.checkDue <- struct{}{}:
	default:
	}
}

func (r *Readiness) run(ctx context.Context, started time.Time) {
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
	isConfirmed := r.deps.Manager.confirm()
	r.isReady.Store(true)
	if r.deps.OnReady != nil {
		r.deps.OnReady(isConfirmed, started)
	}
	if r.deps.Updater != nil {
		r.watchUpdates(ctx)
	}
}

func (r *Readiness) watchUpdates(ctx context.Context) {
	log := r.deps.Manager.deps.Log
	ticker := time.NewTicker(updateInterval)
	defer ticker.Stop()
	announced := map[string]bool{}
	r.CheckNow()
	for {
		select {
		case <-r.checkDue:
			clear(announced)
		case <-ticker.C:
		case <-ctx.Done():
			return
		}
		version, newer, err := r.deps.Updater.Latest(ctx, r.deps.Channel())
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			log.Info("update check failed", "error", err)
		} else if newer && !announced[version] {
			announced[version] = true
			log.Info("newer release available", "release", version)
			if r.deps.OnUpdate != nil {
				r.deps.OnUpdate(version)
			}
		}
	}
}

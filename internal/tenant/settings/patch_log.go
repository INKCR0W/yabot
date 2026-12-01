package settings

import (
	"context"
	"log/slog"
	"sync"
)

const maxPendingPatchLogs = 256

type patchLogEntry struct {
	ctx     context.Context
	chatID  int64
	feature string
	err     error
	level   slog.Level
}

type patchLogQueue struct {
	mu      sync.Mutex
	pending chan patchLogEntry
	running bool
	done    chan struct{}
}

// Stop seals the patch log queue, counts later logs as dropped, and waits for
// accepted logs to drain. If ctx ends first, Stop returns ctx.Err() while the
// worker continues draining before exiting.
// Wait for the store to stop before calling Stop if logs from pending write
// callbacks need to be retained.
func (r *Registry) Stop(ctx context.Context) error {
	q := &r.patchLogs
	q.mu.Lock()
	if q.done == nil {
		q.done = make(chan struct{})
		if !q.running {
			close(q.done)
		}
	}
	done, running := q.done, q.running
	q.mu.Unlock()
	if !running {
		return nil
	}
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (r *Registry) queuePatchLog(entry patchLogEntry) {
	q := &r.patchLogs
	q.mu.Lock()
	if q.done == nil {
		select {
		case q.pending <- entry:
			if !q.running {
				q.running = true
				go r.drainPatchLogs()
			}
			q.mu.Unlock()
			return
		default:
		}
	}
	q.mu.Unlock()
	if r.metrics.logsDropped != nil {
		r.metrics.logsDropped.Inc()
	}
}

func (r *Registry) drainPatchLogs() {
	q := &r.patchLogs
	for {
		q.mu.Lock()
		select {
		case entry := <-q.pending:
			q.mu.Unlock()
			message := "settings patch failed"
			if entry.level == slog.LevelInfo {
				message = "settings patch rejected"
			}
			r.log.Log(entry.ctx, entry.level, message, "chat_id", entry.chatID, "feature", entry.feature, "error", entry.err)
		default:
			// Serialize retirement with enqueue so a new entry always has a worker.
			q.running = false
			if q.done != nil {
				close(q.done)
			}
			q.mu.Unlock()
			return
		}
	}
}

package authz

import (
	"context"
	"log/slog"
	"sync"
)

const logQueueCapacity = 64

type logEntry struct {
	ctx     context.Context
	level   slog.Level
	message string
	args    []any
}

type logQueue struct {
	mu      sync.Mutex
	pending chan logEntry
	running bool
	done    chan struct{}
}

// Close stops log admission and waits for accepted logs to drain until ctx ends.
// The assembly layer must stop the sender first. Accepted logs continue draining after a timeout.
func (z *Authz) Close(ctx context.Context) error {
	q := &z.logs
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

func (z *Authz) queueLog(ctx context.Context, level slog.Level, message string, args ...any) {
	q := &z.logs
	if q.pending == nil {
		return
	}
	ctx = context.WithoutCancel(ctx)
	if !z.deps.Log.Enabled(ctx, level) {
		return
	}
	q.mu.Lock()
	if q.done != nil {
		q.mu.Unlock()
		z.count("yabot_authz_logs_dropped_total")
		return
	}
	entry := logEntry{ctx: ctx, level: level, message: message, args: args}
	select {
	case q.pending <- entry:
		if !q.running {
			q.running = true
			go z.drainLogs()
		}
		q.mu.Unlock()
	default:
		q.mu.Unlock()
		z.count("yabot_authz_logs_dropped_total")
	}
}

func (z *Authz) drainLogs() {
	q := &z.logs
	for {
		q.mu.Lock()
		select {
		case entry := <-q.pending:
			q.mu.Unlock()
			z.deps.Log.Log(entry.ctx, entry.level, entry.message, entry.args...)
		default:
			// Serialize retirement with enqueue so the next entry always has a worker.
			q.running = false
			if q.done != nil {
				close(q.done)
			}
			q.mu.Unlock()
			return
		}
	}
}

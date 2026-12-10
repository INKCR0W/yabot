package store

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/VictoriaMetrics/metrics"
)

const (
	checkpointPassive  = "PASSIVE"
	checkpointTruncate = "TRUNCATE"
	checkpointRestart  = "RESTART"
	// 64 MB of 4 KiB pages, matching journal_size_limit.
	walLimitPages       = 16384
	walOverLimitReports = 20
)

type checkpointMetrics struct {
	walPages     *metrics.Gauge
	walOverLimit *metrics.Gauge
	errors       *metrics.Counter
}

type checkpointResult struct {
	busy         int
	logPages     int
	checkpointed int
}

type checkpointState struct {
	lastStartedBatches uint64
	isWALEmpty         bool
	walSize            walSizeState
}

type walSizeState struct {
	lastPages int
	overLimit int
}

func (state walSizeState) isOverLimit() bool {
	return state.overLimit == walOverLimitReports
}

func observeWALSize(state walSizeState, pages, limit int, err error) (walSizeState, bool) {
	// SQLite reports -1 when the checkpoint could not sample the WAL.
	if err != nil || pages < 0 {
		return state, false
	}
	switch {
	case pages <= limit:
		state.overLimit = 0
	case state.overLimit < walOverLimitReports:
		state.overLimit++
	}
	state.lastPages = pages
	return state, true
}

func (s *Store) runCheckpoints(ctx context.Context) {
	defer close(s.checkpointDone)
	var ticks <-chan time.Time
	if s.hooks != nil {
		ticks = s.hooks.checkpointTicks
	}
	if ticks == nil {
		ticker := time.NewTicker(s.checkpointInterval)
		defer ticker.Stop()
		ticks = ticker.C
	}
	var state checkpointState
	for {
		select {
		case <-ctx.Done():
			return
		case _, ok := <-ticks:
			if !ok || ctx.Err() != nil {
				return
			}
			mode, result, err := s.checkpointTick(ctx, &state)
			if s.hooks != nil && s.hooks.afterCheckpointTick != nil {
				s.hooks.afterCheckpointTick(mode, result, err)
			}
		}
	}
}

func (s *Store) checkpointTick(ctx context.Context, state *checkpointState) (string, checkpointResult, error) {
	if state.isWALEmpty && s.startedBatches.Load() == state.lastStartedBatches {
		return "", checkpointResult{}, nil
	}

	mode, result, err := s.executeCheckpoint(ctx, state)
	// PASSIVE can report zero valid frames while the WAL file still holds rolled-back pages.
	state.isWALEmpty = err == nil && mode == checkpointTruncate && result.busy == 0 && result.logPages == 0
	s.recordCheckpointResult(&state.walSize, result.logPages, err)
	if err != nil && !errors.Is(err, ctx.Err()) {
		s.checkpointMetrics.errors.Inc()
		s.log.Error("store checkpoint failed", "mode", mode, "error", err)
	}
	return mode, result, err
}

func (s *Store) executeCheckpoint(ctx context.Context, state *checkpointState) (string, checkpointResult, error) {
	conn, err := s.checkpoint.Conn(ctx)
	if err != nil {
		return "", checkpointResult{}, err
	}
	defer func() {
		if closeErr := conn.Close(); closeErr != nil && !errors.Is(closeErr, sql.ErrConnDone) {
			s.log.Error("store failed to return checkpoint connection", "error", closeErr)
		}
	}()

	// Backup can occupy this connection while the writer keeps committing.
	mode := checkpointTruncate
	startedBatches := s.startedBatches.Load()
	if startedBatches != state.lastStartedBatches {
		mode = checkpointPassive
		// Steady writes rarely let the WAL wrap on its own, so make the next writer start over.
		if state.walSize.lastPages > s.walLimitPages {
			mode = checkpointRestart
		}
		state.lastStartedBatches = startedBatches
	}

	if s.hooks != nil && s.hooks.beforeCheckpoint != nil {
		if err := s.hooks.beforeCheckpoint(ctx, mode); err != nil {
			return mode, checkpointResult{}, err
		}
	}
	var result checkpointResult
	err = conn.QueryRowContext(ctx, "PRAGMA wal_checkpoint("+mode+")").
		Scan(&result.busy, &result.logPages, &result.checkpointed)
	return mode, result, err
}

func (s *Store) recordCheckpointResult(state *walSizeState, pages int, err error) {
	next, hasSample := observeWALSize(*state, pages, s.walLimitPages, err)
	if !hasSample {
		return
	}
	wasOver, isOver := state.isOverLimit(), next.isOverLimit()
	*state = next
	s.checkpointMetrics.walPages.Set(float64(pages))
	var overLimit float64
	if isOver {
		overLimit = 1
	}
	s.checkpointMetrics.walOverLimit.Set(overLimit)
	switch {
	case isOver && !wasOver:
		s.log.Warn("store WAL stays over its size limit", "wal_pages", pages)
	case !isOver && wasOver:
		s.log.Info("store WAL back within its size limit", "wal_pages", pages)
	}
}

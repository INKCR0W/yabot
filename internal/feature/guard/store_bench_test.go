package guard

import (
	"context"
	"testing"
	"time"

	"github.com/INKCR0W/yabot/internal/platform/obs"
	"github.com/INKCR0W/yabot/internal/platform/store"
	"github.com/VictoriaMetrics/metrics"
)

// BenchmarkSessionWriteBatch submits and waits for 64 session supersedes and closes per round,
// each writing a history row and a session upsert or delete. The writer may commit a round in several batches.
func BenchmarkSessionWriteBatch(b *testing.B) {
	const batch = 64
	ctx := context.Background()
	db, err := store.Open(ctx, store.Deps{
		Dir: b.TempDir(), CacheKiB: 8000, WriteQueue: 256, CheckpointInterval: time.Hour,
		BackupKeep: 1, Metrics: metrics.NewSet(), Health: obs.NewHealth(),
		Fatal: func(component string, err error) { b.Errorf("unexpected fatal error in %s: %v", component, err) },
	})
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() {
		if err := db.Stop(context.Background()); err != nil {
			b.Error(err)
		}
	})
	if err := db.Migrate(ctx, Migrations()); err != nil {
		b.Fatal(err)
	}
	if err := db.Start(ctx); err != nil {
		b.Fatal(err)
	}

	at := time.UnixMilli(1_700_000_000_000).UTC()
	writes := newSessionWrites(db)
	session := func(user int64, seq uint32) Session {
		return Session{Chat: -100, User: user, QueryID: "query", State: StatePresenting, RecvAt: at,
			PresentBy: at.Add(time.Second), Deadline: at.Add(time.Minute), Seq: seq, Mode: ModeQuery}
	}
	done := make(chan error, batch)
	b.ReportAllocs()
	for n := 0; b.Loop(); n++ {
		for i := range batch {
			user := int64(i/2 + 1)
			old, next := session(user, uint32(n)), session(user, uint32(n)+1)
			op := writes.supersedeOp(old, next, at)
			if i%2 == 1 {
				op = writes.closeOp(next, ResultApproved, at)
			}
			if err := db.Write(op, func(err error) { done <- err }); err != nil {
				b.Fatal(err)
			}
		}
		for range batch {
			if err := <-done; err != nil {
				b.Fatal(err)
			}
		}
	}
}

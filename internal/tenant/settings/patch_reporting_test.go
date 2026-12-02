package settings

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/INKCR0W/yabot/internal/platform/store"
	"github.com/VictoriaMetrics/metrics"
)

func TestCanceledPatchReportsWriterResultOnce(t *testing.T) {
	for _, tc := range []struct {
		name, setup, outcome string
		log                  string
		wantAudits           int
		wantRejection        error
		deny                 bool
	}{
		{name: "committed", outcome: "ok", wantAudits: 1},
		{
			name: "conflict", outcome: "conflict", log: `level=INFO msg="settings patch rejected"`,
			setup: `INSERT INTO chat_settings (chat_id, feature, version, rev, data, etag, updated_at)
				VALUES (1, 'sample', 1, 1, '{}', '"already-written"', 0)`,
		},
		{
			name: "unavailable chat", outcome: "rejected", log: `level=INFO msg="settings patch rejected"`,
			wantRejection: ErrChatUnavailable, deny: true,
		},
		{
			name: "batch aborted", outcome: "rejected", log: `level=INFO msg="settings patch rejected"`,
			wantRejection: store.ErrAborted,
			setup:         `CREATE TRIGGER fail_audit BEFORE INSERT ON settings_audit BEGIN SELECT RAISE(ROLLBACK, 'audit failed'); END`,
		},
		{
			name: "operation error", outcome: "error", log: `level=ERROR msg="settings patch failed"`,
			setup: `CREATE TRIGGER fail_audit BEFORE INSERT ON settings_audit BEGIN SELECT RAISE(ABORT, 'audit failed'); END`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				pause, opRan, resume := pauseWrite()
				defer resume()
				writerResult := make(chan error, 1)
				var logs bytes.Buffer
				var valid atomic.Bool
				valid.Store(true)
				set := metrics.NewSet()
				_, h, s := newSampleRegistry(t, func(d *Deps) {
					d.Log = slog.New(slog.NewTextHandler(&logs, nil))
					d.Metrics = set
					interceptWrite(1, func(st Store, op store.Op, done func(error)) error {
						valid.Store(!tc.deny)
						return st.Write(afterOp(op, pause), func(err error) {
							done(err)
							writerResult <- err
						})
					})(d)
				})
				if tc.setup != "" {
					privacyExec(t, s, tc.setup)
				}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				patch := parsePatch(t, `{"enabled":true}`)
				callerResult := make(chan error, 1)
				go func() {
					_, err := h.Patch(ctx, 1, Actor{}, patch, defaultETag, valid.Load)
					callerResult <- err
				}()
				<-opRan
				cancel()
				synctest.Wait()
				select {
				case err := <-callerResult:
					if !errors.Is(err, context.Canceled) {
						t.Fatalf("Patch = %v, want context.Canceled", err)
					}
				default:
					t.Fatal("Patch was still waiting for the writer")
				}

				resume()
				err := <-writerResult
				var opErr *store.OpError
				switch tc.outcome {
				case "ok":
					if err != nil || !h.Get(1).Enabled {
						t.Fatalf("writer result = %v, snapshot = %+v, want committed update", err, h.Get(1))
					}
				case "conflict":
					if !errors.Is(err, ErrConflict) {
						t.Fatalf("writer result = %v, want ErrConflict", err)
					}
				case "rejected":
					if !errors.Is(err, tc.wantRejection) {
						t.Fatalf("writer result = %v, want %v", err, tc.wantRejection)
					}
				case "error":
					if !errors.As(err, &opErr) || !strings.Contains(err.Error(), "audit failed") {
						t.Fatalf("writer result = %v, want audit OpError", err)
					}
				}
				synctest.Wait()
				for _, outcome := range []string{"ok", "invalid", "conflict", "rejected", "error"} {
					var want uint64
					if outcome == tc.outcome {
						want = 1
					}
					if got := set.GetOrCreateCounter(`yabot_settings_patch_total{outcome="` + outcome + `"}`).Get(); got != want {
						t.Errorf("%s Patch count = %d, want %d", outcome, got, want)
					}
				}
				if output := logs.String(); tc.log == "" {
					if output != "" {
						t.Errorf("committed Patch logs = %q, want no rejection or failure log", output)
					}
				} else if strings.Count(output, "\n") != 1 || !strings.Contains(output, tc.log) ||
					!strings.Contains(output, err.Error()) || strings.Contains(output, context.Canceled.Error()) {
					t.Errorf("Patch logs = %q, want one %q record with the writer error", output, tc.log)
				}
				if got := countRows(t, s, `SELECT count(*) FROM settings_audit`); got != tc.wantAudits {
					t.Errorf("audit rows = %d, want %d", got, tc.wantAudits)
				}
			})
		})
	}
}

func TestPatchFailureLoggingDoesNotBlockStoreWriter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pause, logging, resume := pauseWrite()
		defer resume()
		_, h, s := newSampleRegistry(t, func(d *Deps) {
			d.Log = slog.New(slog.NewTextHandler(patchLogWriter(func(p []byte) (int, error) {
				pause()
				return len(p), nil
			}), nil))
		})
		privacyExec(t, s, `CREATE TRIGGER fail_audit BEFORE INSERT ON settings_audit BEGIN SELECT RAISE(ABORT, 'audit failed'); END`)
		patch := startPublicPatch(t, h, 1, 42, `{"enabled":true}`, defaultETag)
		<-logging

		writerCompleted := make(chan error, 1)
		if err := s.Write(func(*sql.Tx) error { return nil }, func(err error) { writerCompleted <- err }); err != nil {
			t.Fatal(err)
		}
		requireFinished(t, "unrelated store Write", writerCompleted)
		resume()
		var opErr *store.OpError
		if err := <-patch; !errors.As(err, &opErr) {
			t.Fatalf("Patch = %v, want OpError", err)
		}
	})
}

func TestPatchReportsFullStoreQueueWithoutWaitingForLogs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		log, logs, logging, resumeLogs := blockedPatchLogger(nil)
		defer resumeLogs()
		set := metrics.NewSet()
		r, h, s := newSampleRegistry(t, func(d *Deps) {
			d.Metrics = set
			d.Log = log
		})
		rejectUnavailablePatch(t, h, 1)
		requirePatchLogStarted(t, logging)

		resumeWriter := holdStoreWriter(t, s)
		defer resumeWriter()
		completed := make(chan error, testStoreWriteQueueCapacity)
		for i := range testStoreWriteQueueCapacity {
			if err := s.Write(func(*sql.Tx) error { return nil }, func(err error) { completed <- err }); err != nil {
				t.Fatalf("fill store queue at write %d: %v", i+1, err)
			}
		}
		rejected := set.GetOrCreateCounter(`yabot_settings_patch_total{outcome="rejected"}`)
		before := rejected.Get()
		patch := startPublicPatch(t, h, 2, 42, `{"enabled":true}`, defaultETag)
		synctest.Wait()
		select {
		case err := <-patch:
			if !errors.Is(err, store.ErrBusy) {
				t.Fatalf("Patch with a full store queue = %v, want ErrBusy", err)
			}
		default:
			t.Fatal("Patch was still waiting with the store queue full and log sink blocked")
		}
		if got := rejected.Get() - before; got != 1 {
			t.Errorf("rejection count for the busy Patch = %d, want 1", got)
		}
		rejectUnavailablePatch(t, h, 3)

		resumeWriter()
		for range testStoreWriteQueueCapacity {
			if err := <-completed; err != nil {
				t.Fatalf("drain store queue: %v", err)
			}
		}
		synctest.Wait()
		if h.Get(2).Enabled {
			t.Error("busy Patch updated the settings snapshot")
		}
		resumeLogs()
		if err := r.Stop(t.Context()); err != nil {
			t.Fatal(err)
		}
		requirePatchLogOrder(t, logs, 1, 2, 3)
		if got := strings.Count(logs.String(), store.ErrBusy.Error()); got != 1 {
			t.Errorf("busy Patch logs = %d, want 1", got)
		}
		if got := rejected.Get() - before; got != 2 {
			t.Errorf("rejections after the busy and unavailable Patches = %d, want 2", got)
		}
	})
}

func TestPatchLoggingAtWarnKeepsErrorsDuringInfoFlood(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		log, logs, logging, resume := blockedPatchLogger(&slog.HandlerOptions{Level: slog.LevelWarn})
		defer resume()
		set := metrics.NewSet()
		r, h, s := newSampleRegistry(t, func(d *Deps) {
			d.Metrics = set
			d.Log = log
		})
		privacyExec(t, s, `CREATE TRIGGER fail_audit BEFORE INSERT ON settings_audit BEGIN SELECT RAISE(ABORT, 'audit failed'); END`)
		failPatch := func(chatID int64) {
			t.Helper()
			var opErr *store.OpError
			if err := <-startPublicPatch(t, h, chatID, 42, `{"enabled":true}`, defaultETag); !errors.As(err, &opErr) {
				t.Fatalf("Patch for chat %d = %v, want OpError", chatID, err)
			}
		}
		failPatch(1)
		requirePatchLogStarted(t, logging)
		const rejected = maxPendingPatchLogs + 1
		for i := range rejected {
			rejectUnavailablePatch(t, h, int64(i+3))
		}
		failPatch(2)
		resume()
		if err := r.Stop(t.Context()); err != nil {
			t.Fatal(err)
		}
		if got := set.GetOrCreateCounter("yabot_settings_logs_dropped_total").Get(); got != 0 {
			t.Errorf("dropped Patch logs = %d, want 0", got)
		}
		if got := set.GetOrCreateCounter(`yabot_settings_patch_total{outcome="rejected"}`).Get(); got != rejected {
			t.Errorf("rejected Patches = %d, want %d", got, rejected)
		}
		if got := set.GetOrCreateCounter(`yabot_settings_patch_total{outcome="error"}`).Get(); got != 2 {
			t.Errorf("failed Patches = %d, want 2", got)
		}
		requirePatchLogOrder(t, logs, 1, 2)
		if got := strings.Count(logs.String(), `"level":"ERROR"`); got != 2 {
			t.Errorf("ERROR Patch logs = %d, want 2", got)
		}
	})
}

func TestPatchCommitsWithFullLogQueue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const savedChat int64 = -1
		log, logs, logging, resume := blockedPatchLogger(nil)
		defer resume()
		set := metrics.NewSet()
		_, h, s := newSampleRegistry(t, func(d *Deps) {
			d.Metrics = set
			d.Log = log
		})
		privacyExec(t, s, `CREATE TRIGGER fail_audit BEFORE INSERT ON settings_audit
			WHEN NEW.chat_id > 0 BEGIN SELECT RAISE(ABORT, 'audit failed'); END`)
		patch := parsePatch(t, `{"enabled":true}`)
		save := func(chatID int64) error {
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			done := make(chan error, 1)
			go func() {
				_, err := h.Patch(ctx, chatID, Actor{}, patch, defaultETag, alwaysValid)
				done <- err
			}()
			select {
			case err := <-done:
				return err
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		reject := func(chatID int64) {
			t.Helper()
			var opErr *store.OpError
			if err := save(chatID); !errors.As(err, &opErr) {
				t.Fatalf("Patch for rejected chat %d = %v, want OpError", chatID, err)
			}
		}
		reject(1)
		requirePatchLogStarted(t, logging)
		want := []int64{1}
		for i := range 256 {
			chatID := int64(i + 2)
			reject(chatID)
			want = append(want, chatID)
		}

		if err := save(savedChat); err != nil {
			t.Fatalf("valid Patch with full log queue = %v, want success", err)
		}
		if !h.Get(savedChat).Enabled || !storedSample(t, s, savedChat).Enabled {
			t.Fatal("valid Patch did not update the snapshot and persisted settings")
		}
		if got := countRows(t, s, `SELECT count(*) FROM settings_audit WHERE chat_id = ?`, savedChat); got != 1 {
			t.Errorf("audit rows for saved chat = %d, want 1", got)
		}
		dropped := set.GetOrCreateCounter("yabot_settings_logs_dropped_total")
		if got := dropped.Get(); got != 0 {
			t.Fatalf("logs dropped before overflow = %d, want 0", got)
		}
		reject(258)
		if got := dropped.Get(); got != 1 {
			t.Errorf("logs dropped after overflow = %d, want 1", got)
		}
		resume()
		synctest.Wait()
		requirePatchLogOrder(t, logs, want...)
	})
}

type patchLogWriter func([]byte) (int, error)

func (w patchLogWriter) Write(p []byte) (int, error) { return w(p) }

func TestPatchOutcomeClassification(t *testing.T) {
	r := &Registry{}
	for _, tc := range []struct {
		name     string
		err      error
		expected bool
	}{
		{"canceled in writer", &store.OpError{Err: context.Canceled}, true},
		{"deadline in writer", &store.OpError{Err: context.DeadlineExceeded}, true},
		{"conflict in writer", &store.OpError{Err: ErrConflict}, true},
		{"operation failure", &store.OpError{Err: errors.New("audit failed")}, false},
		{"canceled before submit", context.Canceled, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := r.countPatch(tc.err); got != tc.expected {
				t.Fatalf("countPatch(%v) expected = %t, want %t", tc.err, got, tc.expected)
			}
		})
	}
}

func TestPatchRejectionsAreNotCountedAsErrors(t *testing.T) {
	set := metrics.NewSet()
	r := &Registry{metrics: newRegistryMetrics(set)}
	for _, err := range []error{context.Canceled, &store.OpError{Err: context.Canceled}, ErrUnknownFeature, store.ErrBusy} {
		r.countPatch(err)
	}
	r.countPatch(&store.OpError{Err: errors.New("audit failed")})
	for outcome, want := range map[string]uint64{"rejected": 4, "error": 1} {
		if got := set.GetOrCreateCounter(`yabot_settings_patch_total{outcome="` + outcome + `"}`).Get(); got != want {
			t.Errorf("outcome %s = %d, want %d", outcome, got, want)
		}
	}
}

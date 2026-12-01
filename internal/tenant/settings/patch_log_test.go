package settings

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/INKCR0W/yabot/internal/platform/store"
	"github.com/VictoriaMetrics/metrics"
)

func TestPatchLoggingRestartsAfterDrain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		log, logs, logging, resume := blockedPatchLogger(nil)
		defer resume()
		_, h, _ := newSampleRegistry(t, func(d *Deps) {
			d.Log = log
		})
		rejectUnavailablePatch(t, h, 1)
		requirePatchLogStarted(t, logging)
		rejectUnavailablePatch(t, h, 2)
		rejectUnavailablePatch(t, h, 3)
		resume()
		synctest.Wait()
		requirePatchLogOrder(t, logs, 1, 2, 3)

		rejectUnavailablePatch(t, h, 4)
		synctest.Wait()
		requirePatchLogOrder(t, logs, 1, 2, 3, 4)
	})
}

func TestPatchRejectionsDoNotWaitForLogging(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		log, logs, logging, resume := blockedPatchLogger(nil)
		defer resume()
		_, h, _ := newSampleRegistry(t, func(d *Deps) {
			d.Log = log
			interceptWrite(1, func(Store, store.Op, func(error)) error {
				t.Error("rejected Patch attempted to write to the store")
				return store.ErrBusy
			})(d)
		})
		for i, tc := range []struct {
			name, patch, etag string
			valid             func() bool
			want              error
		}{
			{name: "unavailable chat", patch: `{"enabled":true}`, etag: defaultETag, valid: func() bool { return false }, want: ErrChatUnavailable},
			{name: "invalid patch", patch: `{"enabled":"true"}`, etag: defaultETag, valid: alwaysValid, want: ErrInvalid},
			{name: "stale etag", patch: `{"enabled":true}`, etag: `"stale"`, valid: alwaysValid, want: ErrConflict},
		} {
			patch := parsePatch(t, tc.patch)
			result := make(chan error, 1)
			go func() {
				_, err := h.Patch(t.Context(), int64(i+1), Actor{}, patch, tc.etag, tc.valid)
				result <- err
			}()
			synctest.Wait()
			select {
			case err := <-result:
				if !errors.Is(err, tc.want) {
					t.Fatalf("%s: Patch = %v, want %v", tc.name, err, tc.want)
				}
			default:
				t.Fatalf("%s: Patch was still waiting with the log sink blocked", tc.name)
			}
			requirePatchLogStarted(t, logging)
		}
		resume()
		synctest.Wait()
		requirePatchLogOrder(t, logs, 1, 2, 3)
	})
}

func TestStopDrainsAcceptedPatchLogs(t *testing.T) {
	for _, tc := range []struct {
		name     string
		deadline bool
	}{
		{name: "stop waits for accepted logs to drain"},
		{name: "worker keeps draining after deadline", deadline: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				pauseFirst, firstLog, resumeFirst := pauseWrite()
				pauseLast, lastLog, resumeLast := pauseWrite()
				defer resumeFirst()
				defer resumeLast()
				var logs bytes.Buffer
				var writes atomic.Int32
				set := metrics.NewSet()
				r, h, _ := newSampleRegistry(t, func(d *Deps) {
					d.Metrics = set
					d.Log = slog.New(patchLogGate{
						Handler: slog.NewJSONHandler(&logs, nil),
						wait: func() {
							switch writes.Add(1) {
							case 1:
								pauseFirst()
							case 2:
								pauseLast()
							}
						},
					})
				})
				rejectUnavailablePatch(t, h, 1)
				requirePatchLogStarted(t, firstLog)
				rejectUnavailablePatch(t, h, 2)

				ctx := t.Context()
				if tc.deadline {
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(ctx, time.Second)
					defer cancel()
				}
				stopped := make(chan error, 1)
				go func() { stopped <- r.Stop(ctx) }()
				synctest.Wait()
				if len(stopped) != 0 {
					t.Fatal("Stop returned with the first log still blocked")
				}
				rejectUnavailablePatch(t, h, 3)
				if got := set.GetOrCreateCounter("yabot_settings_logs_dropped_total").Get(); got != 1 {
					t.Fatalf("logs dropped during Stop = %d, want 1", got)
				}
				if tc.deadline {
					<-ctx.Done()
					synctest.Wait()
					select {
					case err := <-stopped:
						if !errors.Is(err, context.DeadlineExceeded) {
							t.Fatalf("Stop = %v, want context.DeadlineExceeded", err)
						}
					default:
						t.Fatal("Stop was still waiting after the deadline")
					}
				}

				resumeFirst()
				requirePatchLogStarted(t, lastLog)
				if tc.deadline {
					go func() { stopped <- r.Stop(t.Context()) }()
					synctest.Wait()
				}
				if len(stopped) != 0 {
					t.Fatal("Stop returned with the last log still blocked")
				}
				resumeLast()
				requireFinished(t, "Stop", stopped)
				requirePatchLogOrder(t, &logs, 1, 2)
				go func() { stopped <- r.Stop(t.Context()) }()
				requireFinished(t, "repeated Stop", stopped)
			})
		})
	}
}

func TestConcurrentStopsWaitForPatchLogs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		log, logs, logging, resume := blockedPatchLogger(nil)
		defer resume()
		r, h, _ := newSampleRegistry(t, func(d *Deps) { d.Log = log })
		rejectUnavailablePatch(t, h, 1)
		requirePatchLogStarted(t, logging)
		rejectUnavailablePatch(t, h, 2)

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		startStop := func(name string) <-chan error {
			t.Helper()
			stopped := make(chan error, 1)
			go func() { stopped <- r.Stop(ctx) }()
			synctest.Wait()
			select {
			case err := <-stopped:
				t.Fatalf("%s returned %v with the log sink blocked", name, err)
			default:
			}
			return stopped
		}
		first, second := startStop("first Stop"), startStop("second Stop")

		resume()
		requireFinished(t, "first Stop", first)
		requireFinished(t, "second Stop", second)
		requirePatchLogOrder(t, logs, 1, 2)
	})
}

func TestStopDropsLatePatchLogs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pause, completing, resume := pauseWrite()
		defer resume()
		var logs bytes.Buffer
		set := metrics.NewSet()
		r, h, s := newSampleRegistry(t, func(d *Deps) {
			d.Log = slog.New(slog.NewJSONHandler(&logs, nil))
			d.Metrics = set
			interceptWrite(1, func(st Store, op store.Op, done func(error)) error {
				return st.Write(op, func(err error) {
					pause()
					done(err)
				})
			})(d)
		})
		privacyExec(t, s, `CREATE TRIGGER fail_audit BEFORE INSERT ON settings_audit BEGIN SELECT RAISE(ABORT, 'audit failed'); END`)
		result := startPublicPatch(t, h, 1, 42, `{"enabled":true}`, defaultETag)
		synctest.Wait()
		select {
		case <-completing:
		default:
			t.Fatal("Patch did not reach the store completion callback")
		}
		stopped := make(chan error, 1)
		go func() { stopped <- r.Stop(t.Context()) }()
		requireFinished(t, "Stop with a late store callback", stopped)

		dropped := set.GetOrCreateCounter("yabot_settings_logs_dropped_total")
		rejectUnavailablePatch(t, h, 2)
		if got := dropped.Get(); got != 1 {
			t.Errorf("logs dropped after a new Patch rejection = %d, want 1", got)
		}
		resume()
		synctest.Wait()
		select {
		case err := <-result:
			var opErr *store.OpError
			if !errors.As(err, &opErr) {
				t.Fatalf("Patch = %v, want OpError", err)
			}
		default:
			t.Fatal("Patch did not return after resuming the callback")
		}
		if got := dropped.Get(); got != 2 {
			t.Errorf("logs dropped after the late store callback = %d, want 2", got)
		}
		requirePatchLogOrder(t, &logs)
	})
}

func rejectUnavailablePatch(t *testing.T, h *Handle[sampleSettings], chatID int64) {
	t.Helper()
	result := make(chan error, 1)
	go func() {
		_, err := h.Patch(t.Context(), chatID, Actor{}, nil, defaultETag, func() bool { return false })
		result <- err
	}()
	synctest.Wait()
	select {
	case err := <-result:
		if !errors.Is(err, ErrChatUnavailable) {
			t.Fatalf("Patch for unavailable chat %d = %v, want ErrChatUnavailable", chatID, err)
		}
	default:
		t.Fatalf("Patch for unavailable chat %d was still waiting", chatID)
	}
}

func requirePatchLogStarted(t *testing.T, started <-chan struct{}) {
	t.Helper()
	synctest.Wait()
	select {
	case <-started:
	default:
		t.Fatal("Patch did not reach the log sink")
	}
}

func requirePatchLogOrder(t *testing.T, logs *bytes.Buffer, chatIDs ...int64) {
	t.Helper()
	d := json.NewDecoder(bytes.NewReader(logs.Bytes()))
	for i, chatID := range chatIDs {
		var log struct {
			ChatID int64 `json:"chat_id"`
		}
		if err := d.Decode(&log); err != nil {
			t.Fatalf("read Patch log %d for chat %d: %v", i+1, chatID, err)
		}
		if log.ChatID != chatID {
			t.Fatalf("Patch log %d chat_id = %d, want %d", i+1, log.ChatID, chatID)
		}
	}
	var next json.RawMessage
	if err := d.Decode(&next); !errors.Is(err, io.EOF) {
		t.Fatalf("unexpected Patch log after %d records: %s (decode error %v)", len(chatIDs), next, err)
	}
}

type patchLogGate struct {
	slog.Handler
	wait func()
}

func (g patchLogGate) Handle(ctx context.Context, record slog.Record) error {
	g.wait()
	return g.Handler.Handle(ctx, record)
}

func blockedPatchLogger(options *slog.HandlerOptions) (*slog.Logger, *bytes.Buffer, <-chan struct{}, func()) {
	started, release := make(chan struct{}), make(chan struct{})
	start := sync.OnceFunc(func() { close(started) })
	logs := new(bytes.Buffer)
	log := slog.New(patchLogGate{Handler: slog.NewJSONHandler(logs, options), wait: func() {
		start()
		<-release
	}})
	return log, logs, started, sync.OnceFunc(func() { close(release) })
}

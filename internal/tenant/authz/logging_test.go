package authz_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/VictoriaMetrics/metrics"
	"github.com/go-telegram/bot"

	"github.com/INKCR0W/yabot/internal/platform/sender"
	"github.com/INKCR0W/yabot/internal/tenant/authz"
)

type logWriterFunc func([]byte) (int, error)

func (f logWriterFunc) Write(p []byte) (int, error) { return f(p) }

func TestCloseWithLoggingDisabledDoesNotCountDrops(t *testing.T) {
	counters := metrics.NewSet()
	z := newAuthz(t, authz.Deps{
		Chats:    chatSnapshots{},
		Reporter: reporterFunc(func(id int64) { t.Errorf("unexpected stale report for %d", id) }),
		Sender: senderFunc(func(sender.Request) error {
			t.Error("unexpected sender request")
			return sender.ErrClosed
		}),
		Metrics: counters,
	})
	if err := z.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := z.Authorize(t.Context(), userID, chatID, "", authz.View); !errors.Is(err, authz.ErrForbidden) {
		t.Fatalf("Authorize returned %v, want forbidden", err)
	}
	assertCounter(t, counters, `yabot_authz_decisions_total{op="view",outcome="forbidden"}`, 1)
	assertCounter(t, counters, "yabot_authz_logs_dropped_total", 0)
}

func TestFilteredInfoLogsLeaveRoomForErrors(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		logging := make(chan struct{})
		releaseLog := make(chan struct{})
		markLogging := sync.OnceFunc(func() { close(logging) })
		unblock := sync.OnceFunc(func() { close(releaseLog) })
		defer unblock()
		var logs bytes.Buffer
		log := slog.New(slog.NewJSONHandler(logWriterFunc(func(p []byte) (int, error) {
			markLogging()
			<-releaseLog
			return logs.Write(p)
		}), &slog.HandlerOptions{Level: slog.LevelWarn}))
		counters := metrics.NewSet()
		z := newAuthz(t, authz.Deps{
			Chats:    chatSnapshots{},
			Reporter: reporterFunc(func(id int64) { t.Errorf("unexpected stale report for %d", id) }),
			Sender:   senderFunc(func(sender.Request) error { return sender.ErrInvalidRequest }),
			Log:      log,
			Metrics:  counters,
		})
		check := func(chat int64) {
			t.Helper()
			result := make(chan confirmation, 1)
			go func() {
				creator, anonymous, err := z.ConfirmOwner(t.Context(), userID, chat)
				result <- confirmation{creator, anonymous, err}
			}()
			checkConfirmation(t, result, confirmation{err: authz.ErrUnavailable})
		}
		check(1)
		receive(t, logging)

		const rejected = 256
		for range rejected {
			if _, err := z.Authorize(t.Context(), userID, chatID, "", authz.View); !errors.Is(err, authz.ErrForbidden) {
				t.Fatalf("Authorize = %v, want forbidden", err)
			}
		}
		check(2)
		assertCounter(t, counters, `yabot_authz_decisions_total{op="view",outcome="forbidden"}`, rejected)
		assertCounter(t, counters, `yabot_authz_owner_checks_total{outcome="enqueue_error"}`, 2)
		assertCounter(t, counters, "yabot_authz_logs_dropped_total", 0)

		unblock()
		if err := z.Close(t.Context()); err != nil {
			t.Fatal(err)
		}
		got := logs.String()
		if strings.Count(got, "\n") != 2 || strings.Count(got, `"level":"ERROR"`) != 2 ||
			!strings.Contains(got, `"chat_id":1,`) || !strings.Contains(got, `"chat_id":2,`) {
			t.Errorf("logs after Close = %q, want one ERROR each for chats 1 and 2", got)
		}
	})
}

func TestCloseDrainsSenderShutdownLog(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		requestStarted := make(chan struct{})
		client := &http.Client{Transport: transportFunc(func(req *http.Request) (*http.Response, error) {
			close(requestStarted)
			<-req.Context().Done()
			return nil, req.Context().Err()
		})}
		b, err := bot.New("123:fake-token", bot.WithSkipGetMe(), bot.WithHTTPClient(5*time.Second, client))
		if err != nil {
			t.Fatal(err)
		}
		s, err := sender.New(sender.Deps{
			Bot: b, Workers: 1, CapInteractive: 1, CapBackground: 1,
			MessageRPS: 25, MessageBurst: 1, MessageWorkers: 1, ChatQueue: 1, ClassWeights: [4]int{8, 4, 2, 1},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Start(t.Context()); err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := s.Stop(context.Background()); err != nil {
				t.Error(err)
			}
		}()

		logging := make(chan struct{})
		releaseLog := make(chan struct{})
		unblock := sync.OnceFunc(func() { close(releaseLog) })
		defer unblock()
		var logs bytes.Buffer
		log := slog.New(slog.NewJSONHandler(logWriterFunc(func(p []byte) (int, error) {
			close(logging)
			<-releaseLog
			return logs.Write(p)
		}), nil))
		z := newAuthz(t, authz.Deps{
			Chats: chatSnapshots{}, Sender: s, Log: log,
			Reporter: reporterFunc(func(id int64) { t.Errorf("unexpected stale report for %d", id) }),
		})

		check := startConfirmation(z, t.Context())
		receive(t, requestStarted)
		stopped := make(chan error, 1)
		go func() { stopped <- s.Stop(t.Context()) }()
		if err := receive(t, stopped); err != nil {
			t.Fatal(err)
		}
		checkConfirmation(t, check, confirmation{err: authz.ErrUnavailable})
		receive(t, logging)

		closed := make(chan error, 1)
		go func() { closed <- z.Close(t.Context()) }()
		synctest.Wait()
		if len(closed) != 0 {
			t.Error("Close returned while the shutdown log was blocked")
		}
		unblock()
		if err := receive(t, closed); err != nil {
			t.Fatal(err)
		}
		if got := logs.String(); !strings.Contains(got, `"level":"INFO"`) || !strings.Contains(got, `"outcome":"shutdown"`) {
			t.Errorf("logs after Close = %q, want an INFO log with shutdown outcome", got)
		}
	})
}

func TestCloseDeadlineWhileLoggerIsBlocked(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		logging := make(chan struct{})
		releaseLog := make(chan struct{})
		unblock := sync.OnceFunc(func() { close(releaseLog) })
		defer unblock()
		var written atomic.Uint64
		counters := metrics.NewSet()
		z := newAuthz(t, authz.Deps{
			Chats:    chatSnapshots{},
			Reporter: reporterFunc(func(id int64) { t.Errorf("unexpected stale report for %d", id) }),
			Sender: senderFunc(func(sender.Request) error {
				t.Error("unexpected sender request")
				return sender.ErrClosed
			}),
			Metrics: counters,
			Log: loggerFunc(func() {
				if written.Add(1) == 1 {
					close(logging)
				}
				<-releaseLog
			}),
		})
		checkEdit(t, startEdit(z, t.Context(), userID, chatID, ""), false, authz.ErrForbidden)
		receive(t, logging)
		checkEdit(t, startEdit(z, t.Context(), userID, chatID, ""), false, authz.ErrForbidden)
		baseline := authzGoroutines()

		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if err := z.Close(ctx); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("Close with blocked logger = %v, want deadline exceeded", err)
		}
		const rejected = 256
		for range rejected {
			checkEdit(t, startEdit(z, t.Context(), userID, chatID, ""), false, authz.ErrForbidden)
		}
		if err := z.Close(ctx); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("repeated Close with blocked logger = %v, want deadline exceeded", err)
		}
		synctest.Wait()
		assertCounter(t, counters, "yabot_authz_logs_dropped_total", rejected)
		if got := written.Load(); got != 1 {
			t.Errorf("logger entered %d times while blocked, want 1", got)
		}
		if additional := authzGoroutines() - baseline; additional > 1 {
			t.Errorf("%d additional goroutines while logger was blocked after Close, want at most 1", additional)
		}

		unblock()
		if err := z.Close(t.Context()); err != nil {
			t.Fatal(err)
		}
		if got := written.Load(); got != 2 {
			t.Errorf("logger entries after draining = %d, want 2", got)
		}
	})
}

// authzGoroutines counts goroutines running authz code, so goroutines the runtime or
// earlier tests start or finish meanwhile do not change the result.
func authzGoroutines() int {
	buf := make([]byte, 1<<20)
	for {
		n := runtime.Stack(buf, true)
		if n < len(buf) {
			buf = buf[:n]
			break
		}
		buf = make([]byte, 2*len(buf))
	}
	count := 0
	for _, stack := range strings.Split(string(buf), "\n\n") {
		if strings.Contains(stack, "/internal/tenant/authz.") {
			count++
		}
	}
	return count
}

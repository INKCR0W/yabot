package guard

import (
	"fmt"
	"io"
	"net/http"
	"path"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/INKCR0W/yabot/internal/platform/dispatch"
	"github.com/INKCR0W/yabot/internal/platform/scheduler"
	"github.com/INKCR0W/yabot/internal/platform/sender"
	"github.com/INKCR0W/yabot/internal/platform/store"
	"github.com/VictoriaMetrics/metrics"
	"github.com/go-telegram/bot"
)

// shiftedSender moves deadlines from the guard's fake clock onto the sender's clock.
type shiftedSender struct {
	*sender.Sender
	clock *scheduler.FakeClock
}

func (s *shiftedSender) shift(at time.Time) time.Time { return time.Now().Add(at.Sub(s.clock.Now())) }

func (s *shiftedSender) Enqueue(r sender.Request) error {
	if !r.Deadline.IsZero() {
		r.Deadline = s.shift(r.Deadline)
	}
	return s.Sender.Enqueue(r)
}

func (s *shiftedSender) WouldMiss(class sender.Class, chat int64, method string, by time.Time) bool {
	return s.Sender.WouldMiss(class, chat, method, s.shift(by))
}

type overloadGuard struct {
	*runtimeHarness
	db     *store.Store
	calls  chan chan struct{}
	missed *metrics.Counter
}

// newOverloadGuard runs the guard on a real sender with joinWorkers workers for join requests and the
// given present budget. Each first request takes call, or with call 0 waits on calls for the test to
// release it. With manualWrites, the test commits each write to db itself.
func newOverloadGuard(t *testing.T, joinWorkers int, call, budget time.Duration, manualWrites bool) *overloadGuard {
	t.Helper()
	g := &overloadGuard{db: newGuardTestStore(t), calls: make(chan chan struct{}, 8)}
	transport := flowTransport(func(req *http.Request) (*http.Response, error) {
		if err := req.Body.Close(); err != nil {
			return nil, err
		}
		if method := path.Base(req.URL.Path); method != p0Method {
			return nil, fmt.Errorf("unexpected Telegram request %s", method)
		}
		release := make(chan struct{})
		if call == 0 {
			g.calls <- release
		} else {
			time.AfterFunc(call, func() { close(release) })
		}
		select {
		case <-release:
		case <-req.Context().Done():
			return nil, req.Context().Err()
		}
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header),
			Body: io.NopCloser(strings.NewReader(`{"ok":true,"result":true}`))}, nil
	})
	upstream, err := bot.New("123456:fake", bot.WithSkipGetMe(), bot.WithServerURL("https://telegram.test"),
		bot.WithHTTPClient(guardTestWait, &http.Client{Transport: transport}))
	if err != nil {
		t.Fatal(err)
	}
	var outbound *sender.Sender
	shifted := &shiftedSender{}
	g.runtimeHarness = newRuntime(t, func(d *Deps, _ *dispatch.Deps) {
		d.PresentBudget = budget
		var err error
		outbound, err = sender.New(sender.Deps{Bot: upstream, Metrics: d.Metrics, Workers: joinWorkers + 1, ReservedDecision: 1,
			CapInteractive: 1, CapBackground: 1, MessageRPS: 30, MessageBurst: 10, MessageWorkers: 1,
			ClassWeights: [4]int{8, 4, 2, 1}, ChatQueue: 64})
		if err != nil {
			t.Fatal(err)
		}
		shifted.Sender = outbound
		d.Sender = shifted
		if !manualWrites {
			d.Store = g.db
		}
	})
	shifted.clock = g.clock
	if err := outbound.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	g.cleanup(outbound.Stop)
	g.missed = g.metrics.GetOrCreateCounter(`yabot_guard_missed_total{reason="would_miss"}`)
	return g
}

const overloadChat = -100200

func (g *overloadGuard) apply(user int64) {
	g.t.Helper()
	assertApplicationsAck(g.t, g.accept(overloadChat, user, user, fmt.Sprintf("query-%d", user)))
	g.flush(keyOf(overloadChat, user))
	synctest.Wait()
}

func TestOverloadedSenderMissesNewApplicationsBeforePersisting(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := newOverloadGuard(t, 1, 0, 8*time.Second, false)
		// The first call takes 2 seconds, so each turn on the one worker does too.
		g.apply(1)
		first := takeRuntime(t, g.calls)
		time.Sleep(2 * time.Second)
		close(first)
		g.apply(2)
		held := takeRuntime(t, g.calls)
		// The next two take 4 and 6 seconds: their turns of 2 and 4 seconds and their own call. A third
		// would take the whole 8-second budget.
		for user := int64(3); user <= 5; user++ {
			g.apply(user)
		}
		assertFlowEmpty(t, g.calls)
		if got := g.missed.Get(); got != 1 {
			t.Fatalf("applications missed for the backlog = %d, want 1", got)
		}
		if got := readGuardSessions(t, g.db); len(got) != 4 {
			t.Fatalf("sessions during overload = %d, want the 4 admitted", len(got))
		}

		close(held)
		for range 2 {
			close(takeRuntime(t, g.calls))
		}
		g.apply(6)
		close(takeRuntime(t, g.calls))
		synctest.Wait()
		if got := g.missed.Get(); got != 1 {
			t.Errorf("applications missed after recovery = %d, want 1", got)
		}
		if got := readGuardSessions(t, g.db); len(got) != 5 {
			t.Errorf("sessions after recovery = %d, want 5", len(got))
		}
	})
}

// After light traffic with slow calls, a burst committed together finds free workers and goes out at
// once, so none waits behind the others.
func TestShortBurstAfterLightTrafficIsNotMissed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// Twelve fit the shard's sixteen tickets. The budget leaves a tenth of a second over one call of
		// two seconds, less than a backlog of even one turn on twelve workers would add.
		const burst = 12
		g := newOverloadGuard(t, burst, 2*time.Second, 2100*time.Millisecond, true)
		receipt := g.accept(overloadChat, 1, 1, "query-1")
		commitFlowWrite(t, g.db, g.write())
		assertApplicationsAck(t, receipt)
		g.flush(keyOf(overloadChat, 1))
		time.Sleep(2 * time.Second)
		synctest.Wait()
		commitFlowWrite(t, g.db, g.write())
		var receipts []dispatch.Receipt
		var writes []runtimeWrite
		for user := int64(2); user <= burst+1; user++ {
			receipts = append(receipts, g.accept(overloadChat, user, user, fmt.Sprintf("query-%d", user)))
			writes = append(writes, g.write())
		}
		for _, w := range writes {
			commitFlowWrite(t, g.db, w)
		}
		assertApplicationsAck(t, receipts...)
		g.flush(keyOf(overloadChat, burst+1))
		time.Sleep(2 * time.Second)
		synctest.Wait()
		for range burst {
			commitFlowWrite(t, g.db, g.write())
		}
		closed := g.metrics.GetOrCreateCounter(`yabot_guard_closed_total{result="missed"}`).Get()
		if missed := g.missed.Get(); missed != 0 || closed != 0 {
			t.Errorf("burst applications missed = %d before and %d after persisting, want none", missed, closed)
		}
		if got := readGuardSessions(t, g.db); len(got) != burst+1 {
			t.Errorf("sessions = %d, want %d", len(got), burst+1)
		}
	})
}

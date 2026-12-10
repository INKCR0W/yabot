package guard

import (
	"context"
	"database/sql"
	"log/slog"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/INKCR0W/yabot/internal/platform/dispatch"
	"github.com/INKCR0W/yabot/internal/platform/httpx"
	"github.com/INKCR0W/yabot/internal/platform/i18n"
	"github.com/INKCR0W/yabot/internal/platform/janitor"
	"github.com/INKCR0W/yabot/internal/platform/miniapp/api"
	"github.com/INKCR0W/yabot/internal/platform/scheduler"
	"github.com/INKCR0W/yabot/internal/platform/sender"
	"github.com/INKCR0W/yabot/internal/platform/store"
	"github.com/INKCR0W/yabot/internal/platform/telegram"
	"github.com/INKCR0W/yabot/internal/tenant/chats"
	"github.com/INKCR0W/yabot/internal/tenant/notify"
	"github.com/INKCR0W/yabot/internal/verifier"
	"github.com/VictoriaMetrics/metrics"
	"github.com/go-telegram/bot/models"
)

const runtimeWait = 3 * time.Second
const runtimeBotToken = "guard-test-token"

type runtimeHarness struct {
	t          *testing.T
	g          *Guard
	dispatcher *dispatch.Dispatcher
	router     *dispatch.Router
	clock      *scheduler.FakeClock
	scheduler  *scheduler.Scheduler
	http       http.Handler
	metrics    *metrics.Set
	store      *runtimeStore
	sender     *runtimeSender
	writes     chan runtimeWrite
	sends      chan sender.Request
	reports    chan runtimeReport
	timers     chan time.Time
	ticks      []chan time.Time
}

type runtimeWrite struct {
	op   store.Op
	done func(error)
}

type runtimeFault struct {
	mu     sync.Mutex
	err    error
	panics bool
}

func (f *runtimeFault) failNext(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.err = err
}

func (f *runtimeFault) panicNext() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.panics = true
}

func (f *runtimeFault) take() error {
	f.mu.Lock()
	err, panics := f.err, f.panics
	f.err, f.panics = nil, false
	f.mu.Unlock()
	if panics {
		panic("injected dependency panic")
	}
	return err
}

type runtimeStore struct {
	runtimeFault
	writes chan runtimeWrite
}

func (*runtimeStore) Read() *sql.DB { panic("runtime store has no database") }

func (s *runtimeStore) Write(op store.Op, done func(error)) error {
	if err := s.take(); err != nil {
		return err
	}
	select {
	case s.writes <- runtimeWrite{op, done}:
		return nil
	default:
		return store.ErrBusy
	}
}

func (s *runtimeStore) WriteWait(ctx context.Context, op store.Op) error {
	settled := make(chan error, 1)
	if err := s.Write(op, func(err error) { settled <- err }); err != nil {
		return err
	}
	select {
	case err := <-settled:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

type runtimeSender struct {
	runtimeFault
	sends chan sender.Request
}

func (s *runtimeSender) Enqueue(req sender.Request) error {
	if err := s.take(); err != nil {
		return err
	}
	select {
	case s.sends <- req:
		return nil
	default:
		return sender.ErrBusy
	}
}

func (*runtimeSender) WouldMiss(sender.Class, int64, string, time.Time) bool { return false }
func (*runtimeSender) SetChatWeight(int64, float64, time.Time)               {}

type runtimeReport struct {
	kind            reportKind
	chat, migrateTo int64
}

type runtimeScheduler struct {
	*scheduler.Scheduler
	fired chan time.Time
}

func (s runtimeScheduler) At(at time.Time, k dispatch.Key, task dispatch.Task) {
	s.Scheduler.At(at, k, func(ctx context.Context, sh *dispatch.Shard) {
		task(ctx, sh)
		s.fired <- at
	})
}

type runtimeChats struct{ reports chan runtimeReport }

func (c runtimeChats) State(chat int64) (chats.ChatSnapshot, bool) {
	return chats.ChatSnapshot{ChatID: chat, State: chats.Active}, true
}

func (runtimeChats) Version() uint64 { return 0 }
func (runtimeChats) ChangesSince(uint64) ([]chats.Change, uint64, bool) {
	return nil, 0, false
}

func (c runtimeChats) ReportUnknown(chat int64) {
	c.reports <- runtimeReport{kind: reportUnknown, chat: chat}
}
func (c runtimeChats) ReportPermissionLost(chat int64) {
	c.reports <- runtimeReport{kind: reportPermissionLost, chat: chat}
}
func (c runtimeChats) ReportMigrated(chat, target int64) {
	c.reports <- runtimeReport{kind: reportMigrated, chat: chat, migrateTo: target}
}

type runtimeVerifier struct{ verifier.Verifier }

func (runtimeVerifier) Kind() string { return "test" }

type noticeSink func(notify.Notice)

func (f noticeSink) Send(n notify.Notice) { f(n) }

func newRuntime(t *testing.T, configure func(*Deps, *dispatch.Deps)) *runtimeHarness {
	t.Helper()
	r := &runtimeHarness{t: t, clock: scheduler.NewFakeClock(time.Unix(1_800_000_000, 0)), metrics: metrics.NewSet(),
		writes: make(chan runtimeWrite, 64), sends: make(chan sender.Request, 64), reports: make(chan runtimeReport, 64), timers: make(chan time.Time, 64)}
	r.store, r.sender = &runtimeStore{writes: r.writes}, &runtimeSender{sends: r.sends}
	var verifiers verifier.Registry
	if err := verifiers.Register(runtimeVerifier{}); err != nil {
		t.Fatal(err)
	}
	chatView := runtimeChats{reports: r.reports}
	d := Deps{Store: r.store, Sender: r.sender, Chats: chatView, Reporter: chatView, Settings: newGuardSettingsRegistry(t),
		Notifier:     noticeSink(func(notify.Notice) {}),
		UserLanguage: func(int64) string { return "" }, Catalog: i18n.New(i18n.Deps{}), Verifiers: &verifiers,
		Now: r.clock.Now, Skew: telegram.NewTimeSkew(nil, nil),
		Janitor: janitor.New(janitor.Deps{}), HistoryRetention: 30 * 24 * time.Hour,
		Metrics: r.metrics, PublicBaseURL: "https://guard.example/", HMACKey: make([]byte, 32), PresentBudget: 8 * time.Second, BacklogCutoff: 9 * time.Second,
		MaxActivePerChat: 100, MaxActiveTotal: 100, RaidWeight: .25}
	dispatchDeps := dispatch.Deps{Shards: 1, Inbox: 64, TicketsPerShard: 16, MailboxPerEntity: 4, Now: r.clock.Now, Metrics: r.metrics}
	catalog := d.Catalog.(*i18n.Catalog)
	server := httpx.New(httpx.Deps{Metrics: r.metrics, Now: r.clock.Now, IPBurst: 1000})
	var err error
	d.API, err = api.New(api.Deps{Server: server, BotToken: runtimeBotToken, Catalog: catalog,
		Now: r.clock.Now, MaxAge: 24 * time.Hour, UserRPS: 5, UserBurst: 1000,
		Log: slog.New(slog.DiscardHandler), Metrics: r.metrics})
	if err != nil {
		t.Fatal(err)
	}
	r.http = server.Handler()
	if configure != nil {
		configure(&d, &dispatchDeps)
	}
	if dispatchDeps.NewTicker == nil {
		r.ticks = make([]chan time.Time, dispatchDeps.Shards)
		for i := range r.ticks {
			r.ticks[i] = make(chan time.Time, 16)
		}
		dispatchDeps.NewTicker = func(i int, _ time.Duration) (<-chan time.Time, func()) { return r.ticks[i], nil }
	}
	r.dispatcher, err = dispatch.New(dispatchDeps)
	if err != nil {
		t.Fatal(err)
	}
	r.router = dispatch.NewRouter(r.dispatcher, dispatch.RouterDeps{Metrics: r.metrics})
	r.scheduler, err = scheduler.New(scheduler.Deps{Dispatcher: r.dispatcher, Clock: r.clock, Metrics: r.metrics})
	if err != nil {
		t.Fatal(err)
	}
	d.Dispatcher, d.Router = r.dispatcher, r.router
	if d.Scheduler == nil {
		d.Scheduler = runtimeScheduler{r.scheduler, r.timers}
	}
	r.g, err = New(d)
	if err != nil {
		t.Fatal(err)
	}
	d.Settings.Freeze()
	if err := r.dispatcher.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	r.cleanup(r.dispatcher.Stop)
	if err := r.scheduler.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	r.cleanup(r.scheduler.Stop)
	return r
}

func (r *runtimeHarness) cleanup(stop func(context.Context) error) {
	r.t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), runtimeWait)
		defer cancel()
		if err := stop(ctx); err != nil {
			r.t.Error(err)
		}
	})
}

func (r *runtimeHarness) accept(chat, user, updateID int64, query string) dispatch.Receipt {
	now := r.clock.Now()
	return r.router.Accept(&models.Update{ID: updateID, ChatJoinRequest: &models.ChatJoinRequest{
		Chat: models.Chat{ID: chat}, From: models.User{ID: user}, QueryID: query, Date: int(now.Unix()),
	}}, now)
}

func (r *runtimeHarness) write() runtimeWrite  { return takeRuntime(r.t, r.writes) }
func (r *runtimeHarness) send() sender.Request { return takeRuntime(r.t, r.sends) }

func (r *runtimeHarness) onShard(k dispatch.Key, fn func(*dispatch.Shard)) {
	r.t.Helper()
	done := make(chan struct{})
	if err := r.dispatcher.Submit(k, func(_ context.Context, sh *dispatch.Shard) {
		defer close(done)
		fn(sh)
	}); err != nil {
		r.t.Fatal(err)
	}
	takeRuntime(r.t, done)
}

func (r *runtimeHarness) flush(k dispatch.Key) { r.onShard(k, func(*dispatch.Shard) {}) }

func (r *runtimeHarness) advance(d time.Duration) {
	r.clock.Advance(d)
	for _, tick := range r.ticks {
		select {
		case tick <- r.clock.Now():
		case <-time.After(runtimeWait):
			r.t.Fatal("dispatcher tick was not consumed")
		}
	}
}

func takeRuntime[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(runtimeWait):
		t.Fatal("timed out waiting for runtime work")
		return *new(T)
	}
}

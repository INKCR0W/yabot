package sender

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"time"

	"github.com/VictoriaMetrics/metrics"
	"github.com/go-telegram/bot"
)

type Deps struct {
	Bot              *bot.Bot
	Log              *slog.Logger
	Metrics          *metrics.Set
	Workers          int
	ReservedDeadline int
	ReservedDecision int
	CapInteractive   int
	CapBackground    int
	// MessageRPS limits rate-limited methods (all but join requests, answerCallbackQuery and get* queries)
	// across all chats. The exempt methods are limited only by workers.
	MessageRPS   float64
	MessageBurst int
	// MessageWorkers is a separate pool for rate-limited methods, which Workers and its quotas do not cover.
	// Its class quotas follow the default main pool's proportions.
	MessageWorkers int
	ClassWeights   [4]int // Deadline, Decision, Interactive, Background.
	ChatQueue      int
	MaxRetries     int
}

type senderState uint8

const (
	senderCreated senderState = iota
	senderRunning
	senderStopping
	senderStopped
)

// Sender must be constructed with New and cannot be restarted after Stop.
type Sender struct {
	deps             Deps
	metrics          senderMetrics
	wake             chan struct{}
	done             chan struct{}
	healthPauseUntil atomic.Pointer[time.Time]

	mu            sync.Mutex
	state         senderState
	base          context.Context
	stopAt        time.Time
	stopWaiters   map[*stopWaiter]struct{}
	abort         bool
	others        scheduler
	messages      scheduler
	messageBucket tokenBucket
	chatBuckets   *chatBuckets
	gate          rateGate
	calls         map[*call]struct{}
	retries       retryHeap
	expireChats   map[classChat]struct{}
	completions   []completion
	// callTime averages Deadline calls on the main scheduler from dispatch to return; zero before the first.
	callTime    time.Duration
	globalPause bool
	pauseLogs   []bool

	loops                   uint64
	pauseScans              uint64
	fullPauseScans          uint64
	onDispatch              func(time.Time, *item)
	beforeAttempt           func(*item)
	beforeAttemptResultLock func()
	retryRandom             func(int64) int64
}

// scheduler is one of two independent schedulers: messages, which run every rate-limited method and spend
// message tokens, and others, which run join requests, answerCallbackQuery and get* queries.
// live counts the worker goroutines it started, including those still delivering a result.
type scheduler struct {
	queue *queue
	quota workerQuota
	live  int
	limit int
}

func (s *Sender) schedulerFor(entry *item) *scheduler {
	if entry.limited {
		return &s.messages
	}
	return &s.others
}

type classChat struct {
	class Class
	chat  int64
}

func New(deps Deps) (*Sender, error) {
	if err := validateDeps(deps); err != nil {
		return nil, err
	}
	if deps.Log == nil {
		deps.Log = slog.New(slog.DiscardHandler)
	}
	var weights [Background + 1]int
	copy(weights[Deadline:], deps.ClassWeights[:])
	return &Sender{
		deps:    deps,
		metrics: newSenderMetrics(deps.Metrics),
		wake:    make(chan struct{}, 1),
		done:    make(chan struct{}),
		others: scheduler{
			queue: newQueue(deps.ChatQueue, weights),
			quota: newWorkerQuota(deps.Workers, deps.ReservedDeadline, deps.ReservedDecision, deps.CapInteractive, deps.CapBackground),
			limit: deps.Workers,
		},
		messages: scheduler{
			queue: newQueue(deps.ChatQueue, weights),
			quota: newMessageQuota(deps.MessageWorkers),
			limit: deps.MessageWorkers,
		},
		chatBuckets: newChatBuckets(),
		calls:       make(map[*call]struct{}),
		expireChats: make(map[classChat]struct{}),
		stopWaiters: make(map[*stopWaiter]struct{}),
		retryRandom: rand.Int64N,
	}, nil
}

func validateDeps(deps Deps) error {
	switch {
	case deps.Bot == nil:
		return errors.New("sender: Bot is required")
	case deps.Workers < 1:
		return errors.New("sender: Workers must be positive")
	case deps.ReservedDeadline < 0 || deps.ReservedDecision < 0:
		return errors.New("sender: reserved worker counts must be nonnegative")
	case deps.ReservedDeadline >= deps.Workers || deps.ReservedDecision >= deps.Workers-deps.ReservedDeadline:
		return errors.New("sender: reservations must leave at least one shared worker")
	case !(deps.MessageRPS > 0) || math.IsInf(deps.MessageRPS, 1):
		return errors.New("sender: MessageRPS must be positive and finite")
	case deps.MessageBurst < 1:
		return errors.New("sender: MessageBurst must be positive")
	case deps.MessageWorkers < 1:
		return errors.New("sender: MessageWorkers must be positive")
	case deps.ChatQueue < 1:
		return errors.New("sender: ChatQueue must be positive")
	case deps.MaxRetries < 0:
		return errors.New("sender: MaxRetries must be nonnegative")
	}
	shared := deps.Workers - deps.ReservedDeadline - deps.ReservedDecision
	if deps.CapInteractive < 1 || deps.CapInteractive > shared {
		return fmt.Errorf("sender: CapInteractive must be between 1 and %d", shared)
	}
	if deps.CapBackground < 1 || deps.CapBackground > shared {
		return fmt.Errorf("sender: CapBackground must be between 1 and %d", shared)
	}
	for i, weight := range deps.ClassWeights {
		if weight < 1 {
			return fmt.Errorf("sender: %s class weight must be positive", Deadline+Class(i))
		}
	}
	return nil
}

func (*Sender) Name() string { return "sender" }

// HealthCheck reports an active global pause without waiting for the scheduler.
// The error text starts with "degraded:" and names the UTC resume time.
func (s *Sender) HealthCheck() error {
	now := time.Now()
	if until := s.healthPauseUntil.Load(); until != nil && now.Before(*until) {
		return fmt.Errorf("degraded: sender globally paused until %s", until.UTC().Format(time.RFC3339Nano))
	}
	return nil
}

// Start succeeds at most once. Cancellation of ctx does not stop the sender.
func (s *Sender) Start(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state != senderCreated {
		return errors.New("sender: cannot start an already started or stopped sender")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	s.base = context.WithoutCancel(ctx)
	s.messageBucket = newTokenBucket(s.deps.MessageRPS, s.deps.MessageBurst, time.Now())
	s.state = senderRunning
	go s.run()
	return nil
}

// Enqueue calls Done exactly once on success. Admission errors leave Done to the caller.
func (s *Sender) Enqueue(r Request) error {
	if err := validateRequest(r); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state != senderRunning {
		return ErrClosed
	}
	now := time.Now()
	method := classifyMethod(r.Method)
	entry := &item{request: r, method: method, limited: method.rateLimited(r.Method), enqueuedAt: now}
	if r.Class == Deadline && s.wouldMiss(now, entry) {
		s.metrics.countDrop(r.Class, "would_miss")
		return ErrWouldMiss
	}
	if err := s.schedulerFor(entry).queue.push(entry); err != nil {
		s.metrics.countDrop(r.Class, Busy.String())
		return err
	}
	if _, expires := s.pauseStatus(now, entry); expires {
		entry.expireOnAdmission = true
		s.expireChats[classChat{r.Class, r.ChatID}] = struct{}{}
	}
	s.setDepth(r.Class)
	s.signal()
	return nil
}

// WouldMiss predicts whether a request for the method would miss the deadline. Enqueue rejects only
// Deadline requests on this prediction.
func (s *Sender) WouldMiss(class Class, chatID int64, method string, deadline time.Time) bool {
	if !class.valid() || deadline.IsZero() {
		return false
	}
	kind := classifyMethod(method)
	entry := &item{request: Request{Class: class, ChatID: chatID, Deadline: deadline}, method: kind, limited: kind.rateLimited(method)}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.wouldMiss(time.Now(), entry)
}

// wouldMiss adds the backlog wait only for Deadline requests outside the message scheduler, whose pace
// the message limit sets.
// A message the backlog delays past its deadline expires in the queue instead, once it is its chat's head.
func (s *Sender) wouldMiss(now time.Time, entry *item) bool {
	r := entry.request
	wait := s.pauseWait(now, r.ChatID, entry.method)
	if r.Class == Deadline && !entry.limited {
		// The queue does not drain during a pause.
		wait += s.backlogWait(now, r.ChatID)
	}
	return !now.Add(wait).Before(r.Deadline)
}

func (s *Sender) pauseWait(now time.Time, chatID int64, method methodClass) time.Duration {
	if until, paused := s.gate.blockedUntil(now, chatID, method); paused {
		return until.Sub(now)
	}
	return 0
}

// backlogWait is the time the main scheduler takes to reach the chat's DRR turn among queued Deadline
// requests and finish its call: turns times the average call duration, over the workers Deadline has or
// can take now, plus one call.
// It is zero before any call has returned, as the average is, and while fewer Deadline requests wait
// than could take a worker right now, as those are only waiting to be dispatched.
func (s *Sender) backlogWait(now time.Time, chatID int64) time.Duration {
	others := &s.others
	free := min(others.limit-others.live, others.quota.room(Deadline))
	if others.queue.depth(Deadline) < free {
		return 0
	}
	// With no slot now, one opens when any worker returns.
	slots := max(1, others.quota.busy[Deadline]+free)
	// The request's own call must also end before its deadline.
	return time.Duration(others.queue.turns(Deadline, chatID, now)*float64(s.callTime)/float64(slots)) + s.callTime
}

// recordCallTime folds one Deadline call, from dispatch to return, into an average over about the last
// 16 calls.
func (s *Sender) recordCallTime(d time.Duration) {
	if s.callTime == 0 {
		s.callTime = max(d, 1)
		return
	}
	s.callTime = max(s.callTime+(d-s.callTime)/16, 1)
}

// SetChatWeight applies a temporary weight to the chat's Deadline requests.
func (s *Sender) SetChatWeight(chatID int64, w float64, until time.Time) {
	s.mu.Lock()
	valid := s.others.queue.setWeight(chatID, w, until)
	s.messages.queue.setWeight(chatID, w, until)
	s.mu.Unlock()
	if !valid {
		s.deps.Log.Warn("sender ignored invalid chat weight", "chat_id", chatID, "weight", w)
	}
}

func (s *Sender) signal() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *Sender) setDepth(class Class) {
	s.metrics.setDepth(class, s.others.queue.depth(class)+s.messages.queue.depth(class))
}

func (s *Sender) setBusy(class Class) {
	s.metrics.setBusy(class, s.others.quota.busy[class]+s.messages.quota.busy[class])
}

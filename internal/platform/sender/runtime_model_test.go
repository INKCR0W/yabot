package sender

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-telegram/bot"

	"github.com/INKCR0W/yabot/internal/platform/telegram"
)

const modelRuntimeRetries = 3

type modelRuntimeMethod struct {
	name    string
	scope   methodClass
	limited bool
}

type modelRuntimePlan struct {
	class    Class
	chat     int64
	method   modelRuntimeMethod
	arrival  time.Duration
	budget   time.Duration
	attempts [1 + modelRuntimeRetries]modelRuntimeAttempt
}

type modelRuntimeAttempt struct {
	delay      time.Duration
	outcome    int
	retryAfter int
}

type modelRuntimeTicket struct {
	admission  error
	started    int
	delivered  int
	ambiguous  bool
	lastResult Result
}

type modelRuntimeStart struct {
	at      time.Time
	class   Class
	chat    int64
	scope   methodClass
	limited bool
}

// A modelRuntimeResponse pauses only when it is a 429 with a positive duration.
type modelRuntimeResponse struct {
	modelRuntimeStart
	limited  bool
	duration time.Duration
}

type modelRuntimeTrace struct {
	mu sync.Mutex
	// active counts unlimited requests in flight; rate-limited ones share the message pool.
	active    [Background + 1]int
	messages  int
	starts    []modelRuntimeStart
	responses []modelRuntimeResponse
}

func TestSenderRuntimeRandomized(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const producers = 16
		rng := rand.New(rand.NewPCG(618040231, 3037))
		plans := make([][]modelRuntimePlan, producers)
		tickets := make([][]modelRuntimeTicket, producers)
		for i := range plans {
			plans[i] = make([]modelRuntimePlan, 168)
			tickets[i] = make([]modelRuntimeTicket, len(plans[i]))
			for j := range plans[i] {
				plans[i][j] = newModelRuntimePlan(rng)
			}
			slices.SortStableFunc(plans[i], func(a, b modelRuntimePlan) int {
				return cmp.Compare(a.arrival, b.arrival)
			})
		}
		stopAfter := 6300*time.Millisecond + time.Duration(rng.IntN(701))*time.Millisecond
		stopBudget := time.Duration(100+rng.IntN(651)) * time.Millisecond

		b, err := bot.New("0:fake", bot.WithSkipGetMe())
		if err != nil {
			t.Fatal(err)
		}
		deps := Deps{
			Bot: b, Workers: 16, ReservedDeadline: 6, ReservedDecision: 4,
			CapInteractive: 4, CapBackground: 4, MessageRPS: 20, MessageBurst: 3, MessageWorkers: 4,
			ClassWeights: [4]int{8, 4, 2, 1}, ChatQueue: 12, MaxRetries: modelRuntimeRetries,
		}
		s, err := New(deps)
		if err != nil {
			t.Fatal(err)
		}
		s.onDispatch = func(at time.Time, entry *item) {
			r := entry.request
			if !r.Deadline.IsZero() && !at.Before(r.Deadline) {
				t.Errorf("dispatch at %v reached deadline %v", at, r.Deadline)
			}
			if until, blocked := s.gate.blockedUntil(at, r.ChatID, classifyMethod(r.Method)); blocked {
				t.Errorf("dispatched %q for chat %d during pause until %v", r.Method, r.ChatID, until)
			}
			if entry.method.rateLimited() {
				busy := s.messages.quota.busy
				if total := busy[Deadline] + busy[Decision] + busy[Interactive] + busy[Background]; busy[r.Class] < 1 || total > deps.MessageWorkers {
					t.Errorf("message workers at dispatch: %v, want %s counted within %d", busy, r.Class, deps.MessageWorkers)
				}
				return
			}
			busy := s.others.quota.busy
			if busy[r.Class] < 1 {
				t.Errorf("no %s workers counted at dispatch: %v", r.Class, busy)
			}
			checkModelRuntimeConcurrency(t, deps, busy)
		}
		start := time.Now()
		if err := s.Start(t.Context()); err != nil {
			t.Fatal(err)
		}
		trace := &modelRuntimeTrace{}
		var submitting sync.WaitGroup
		for i, batch := range plans {
			submitting.Go(func() {
				for j, plan := range batch {
					time.Sleep(time.Until(start.Add(plan.arrival)))
					ticket := &tickets[i][j]
					r := trace.request(t, deps, plan, ticket, start)
					ticket.admission = s.Enqueue(r)
				}
			})
		}
		stopped := make(chan error, 1)
		go func() {
			time.Sleep(time.Until(start.Add(stopAfter)))
			ctx, cancel := context.WithTimeout(t.Context(), stopBudget)
			defer cancel()
			stopped <- s.Stop(ctx)
		}()
		submitting.Wait()
		if err := <-stopped; err != nil && !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("first Stop: %v", err)
		}
		if err := s.Stop(t.Context()); err != nil {
			t.Fatal(err)
		}

		trace.mu.Lock()
		defer trace.mu.Unlock()
		checkModelRuntimeResults(t, tickets, trace)
		checkModelRuntimeShutdown(t, trace.starts, start.Add(stopAfter), start.Add(stopAfter+stopBudget))
		checkModelRuntimePauses(t, trace.starts, trace.responses)
		// A token returned before the attempt is not a send, so the bucket is checked against attempts.
		var messages []time.Time
		for _, started := range trace.starts {
			if started.limited {
				messages = append(messages, started.at)
			}
		}
		checkModelRuntimeRate(t, deps.MessageRPS, deps.MessageBurst, messages)
	})
}

func newModelRuntimePlan(rng *rand.Rand) modelRuntimePlan {
	methods := [...]modelRuntimeMethod{
		{"sendChatJoinRequestWebApp", methodJoinRequest, false}, {"approveChatJoinRequest", methodJoinRequest, false},
		{"sendMessage", methodMessage, true}, {"editMessageText", methodMessage, true},
		{"getChat", methodQuery, false}, {"banChatMember", methodOther, true}, {"modelCustom", methodOther, true},
	}
	plan := modelRuntimePlan{
		class:   Class(1 + rng.IntN(int(Background))),
		chat:    int64(rng.IntN(79) - 39),
		method:  methods[rng.IntN(len(methods))],
		arrival: time.Duration(rng.IntN(8000)) * time.Millisecond,
	}
	if rng.IntN(4) == 0 {
		plan.chat = -1
	}
	if plan.class == Deadline || plan.class == Interactive || rng.IntN(2) == 0 {
		plan.budget = time.Duration(1+rng.IntN(5800)) * time.Millisecond
	}
	retryAfter := [...]int{0, 1, 2, 2, 3, 31}
	for i := range plan.attempts {
		plan.attempts[i] = modelRuntimeAttempt{
			delay:      time.Duration(rng.IntN(40)) * time.Millisecond,
			outcome:    rng.IntN(96),
			retryAfter: retryAfter[rng.IntN(len(retryAfter))],
		}
	}
	return plan
}

func (trace *modelRuntimeTrace) request(t *testing.T, deps Deps, plan modelRuntimePlan, ticket *modelRuntimeTicket, start time.Time) Request {
	var deadline time.Time
	if plan.budget > 0 {
		deadline = start.Add(plan.arrival + plan.budget)
	}
	return Request{
		Class: plan.class, ChatID: plan.chat, Method: plan.method.name, Deadline: deadline,
		Do: func(ctx context.Context, _ *bot.Bot) (err error) {
			at := time.Now()
			trace.mu.Lock()
			attempt := ticket.started
			ticket.started++
			message := plan.method.limited
			if message {
				trace.messages++
				if trace.messages > deps.MessageWorkers {
					t.Errorf("%d messages in flight, want at most %d", trace.messages, deps.MessageWorkers)
				}
			} else {
				trace.active[plan.class]++
			}
			active := trace.active
			trace.starts = append(trace.starts, modelRuntimeStart{at, plan.class, plan.chat, plan.method.scope, plan.method.limited})
			trace.mu.Unlock()

			defer func() {
				trace.mu.Lock()
				defer trace.mu.Unlock()
				if message {
					trace.messages--
				} else {
					trace.active[plan.class]--
				}
				outcome := telegram.Classify(err)
				var rateLimited *bot.TooManyRequestsError
				limited := errors.As(err, &rateLimited)
				if outcome.Class == telegram.Retry && !limited {
					ticket.ambiguous = true
				}
				trace.responses = append(trace.responses, modelRuntimeResponse{
					modelRuntimeStart{time.Now(), plan.class, plan.chat, plan.method.scope, plan.method.limited}, limited, outcome.RetryAfter,
				})
			}()
			checkModelRuntimeConcurrency(t, deps, active)
			if !deadline.IsZero() && !at.Before(deadline) {
				t.Errorf("%q for chat %d started at %v with deadline %v", plan.method.name, plan.chat, at, deadline)
			}
			if attempt >= len(plan.attempts) {
				t.Errorf("attempt %d exceeds limit", attempt+1)
				return errors.New("model attempt limit exceeded")
			}
			return plan.attempts[attempt].run(ctx, at.Sub(start))
		},
		Done: func(result Result) {
			trace.mu.Lock()
			defer trace.mu.Unlock()
			ticket.delivered++
			ticket.lastResult = result
		},
	}
}

func (a modelRuntimeAttempt) run(ctx context.Context, elapsed time.Duration) error {
	if a.delay > 0 {
		timer := time.NewTimer(a.delay)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
		}
	}
	switch a.outcome {
	case 0, 1, 2:
		retryAfter := a.retryAfter
		if elapsed < 4300*time.Millisecond {
			retryAfter = min(retryAfter, 2)
		}
		return &bot.TooManyRequestsError{RetryAfter: retryAfter}
	case 3, 4, 5:
		return context.DeadlineExceeded
	case 6:
		return &net.DNSError{Err: "model network failure", IsTimeout: true}
	case 7:
		return errors.New("error response from telegram for method model, 502 upstream unavailable")
	case 8, 9, 10:
		<-ctx.Done()
		return ctx.Err()
	case 11:
		panic("model request panic")
	case 12:
		return fmt.Errorf("%w, HIDE_REQUESTER_MISSING", bot.ErrorBadRequest)
	case 13:
		return bot.ErrorForbidden
	case 14:
		return fmt.Errorf("%w, CHAT_ADMIN_REQUIRED", bot.ErrorBadRequest)
	case 15:
		return &bot.MigrateError{MigrateToChatID: -9001}
	case 16:
		return errors.New("model fatal error")
	case 17:
		return bot.ErrorConflict
	case 18:
		return bot.ErrorUnauthorized
	default:
		return nil
	}
}

func checkModelRuntimeConcurrency(t *testing.T, deps Deps, active [Background + 1]int) {
	total := active[Deadline] + active[Decision] + active[Interactive] + active[Background]
	reserved := min(active[Deadline], deps.ReservedDeadline) + min(active[Decision], deps.ReservedDecision)
	shared := deps.Workers - deps.ReservedDeadline - deps.ReservedDecision
	if active[Interactive] > deps.CapInteractive || active[Background] > deps.CapBackground ||
		total-reserved > shared {
		t.Errorf("in-flight counts exceed worker limits: %v (shared usage %d, capacity %d)", active, total-reserved, shared)
	}
}

func checkModelRuntimeShutdown(t *testing.T, starts []modelRuntimeStart, stopping, cutoff time.Time) {
	for _, start := range starts {
		if start.at.After(cutoff) || (start.class >= Interactive && start.at.After(stopping)) {
			t.Errorf("%v attempt started during shutdown at %v (stop=%v, cutoff=%v)", start.class, start.at, stopping, cutoff)
		}
	}
}

func checkModelRuntimeResults(t *testing.T, tickets [][]modelRuntimeTicket, trace *modelRuntimeTrace) {
	var accepted, rejected, attempts, shutdowns, limited int
	for _, response := range trace.responses {
		if response.limited {
			limited++
		}
	}
	for i, batch := range tickets {
		for j, ticket := range batch {
			if err := ticket.admission; err != nil {
				rejected++
				if !errors.Is(err, ErrClosed) && !errors.Is(err, ErrBusy) && !errors.Is(err, ErrWouldMiss) {
					t.Errorf("request %d/%d admission: %v", i, j, err)
				}
				if ticket.delivered != 0 || ticket.started != 0 {
					t.Errorf("rejected request %d/%d ran %d attempts and delivered %d results", i, j, ticket.started, ticket.delivered)
				}
				continue
			}
			accepted++
			result := ticket.lastResult
			attempts += ticket.started
			if ticket.delivered != 1 || result.Attempts != ticket.started || result.Attempts > 1+modelRuntimeRetries {
				t.Errorf("request %d/%d: deliveries=%d, observed attempts=%d, result=%+v", i, j, ticket.delivered, ticket.started, result)
			}
			if result.Ambiguous != ticket.ambiguous {
				t.Errorf("request %d/%d: Ambiguous=%v, want %v", i, j, result.Ambiguous, ticket.ambiguous)
			}
			if result.Dropped != 0 && result.Outcome.Class != telegram.Retry {
				t.Errorf("request %d/%d: dropped result %+v", i, j, result)
			}
			if result.Dropped == Shutdown {
				shutdowns++
			}
		}
	}
	if accepted < 1000 || rejected == 0 || limited == 0 || shutdowns == 0 {
		t.Errorf("incomplete workload: accepted=%d, rejected=%d, attempts=%d, 429s=%d, shutdowns=%d",
			accepted, rejected, attempts, limited, shutdowns)
	}
	if trace.active != [Background + 1]int{} {
		t.Errorf("requests still active after Stop: %v", trace.active)
	}
	t.Logf("accepted=%d, rejected=%d, attempts=%d, 429s=%d, shutdowns=%d",
		accepted, rejected, attempts, limited, shutdowns)
}

func checkModelRuntimePauses(t *testing.T, starts []modelRuntimeStart, responses []modelRuntimeResponse) {
	slices.SortStableFunc(starts, func(a, b modelRuntimeStart) int { return a.at.Compare(b.at) })
	// Responses at the same instant may be recorded in either order; counting
	// other responses first and zero-delay 429s last predicts the fewest pauses,
	// so the check never demands a pause the sender may legitimately skip.
	rank := func(response modelRuntimeResponse) int {
		switch {
		case !response.limited:
			return 0
		case response.duration > 0:
			return 1
		}
		return 2
	}
	slices.SortStableFunc(responses, func(a, b modelRuntimeResponse) int {
		return cmp.Or(a.at.Compare(b.at), cmp.Compare(rank(a), rank(b)), cmp.Compare(a.duration, b.duration))
	})
	// A 429 pauses its chat for equally and less urgent methods.
	type chatScope struct {
		chat    int64
		urgency int
	}
	chatUntil := make(map[chatScope]time.Time)
	var methodUntil [methodClassCount]time.Time
	var history [methodClassCount][]modelRuntimeResponse
	var globalUntil time.Time
	for _, start := range starts {
		// Calls and responses at the same virtual instant may have started in either order.
		for len(responses) > 0 && responses[0].at.Before(start.at) {
			response := responses[0]
			responses = responses[1:]
			history[response.scope] = append(history[response.scope], response)
			if response.duration == 0 {
				continue
			}
			until := response.at.Add(response.duration)
			if response.chat == 0 && response.duration > 30*time.Second && globalUntil.Before(until) {
				globalUntil = until
			}
			if response.chat != 0 {
				for urgency := modelUrgency[response.scope]; urgency <= 2; urgency++ {
					if scope := (chatScope{response.chat, urgency}); chatUntil[scope].Before(until) {
						chatUntil[scope] = until
					}
				}
				// The window surely counts responses under 9.9 seconds old and may
				// count those under 10. Counting only the latter's other responses
				// predicts the fewest pauses.
				distinct := make(map[int64]struct{})
				longest := time.Duration(0)
				var results, limited int
				for _, event := range history[response.scope] {
					age := response.at.Sub(event.at)
					if age >= 10*time.Second || age >= 9900*time.Millisecond && event.limited {
						continue
					}
					results++
					if !event.limited {
						continue
					}
					limited++
					if event.chat != 0 {
						distinct[event.chat] = struct{}{}
						longest = max(longest, event.duration)
					}
				}
				if len(distinct) < 3 || limited*2 <= results {
					continue
				}
				until = response.at.Add(min(longest, 30*time.Second))
			}
			if methodUntil[response.scope].Before(until) {
				methodUntil[response.scope] = until
			}
		}
		chatPause := chatUntil[chatScope{start.chat, modelUrgency[start.scope]}]
		if start.at.Before(globalUntil) || start.at.Before(chatPause) || start.at.Before(methodUntil[start.scope]) {
			t.Errorf("Do for chat %d, method scope %v at %v violated 429 pause (global=%v, chat=%v, method=%v)",
				start.chat, start.scope, start.at, globalUntil, chatPause, methodUntil[start.scope])
		}
	}
}

func checkModelRuntimeRate(t *testing.T, rate float64, burst int, charged []time.Time) {
	for first, from := range charged {
		for offset, until := range charged[first:] {
			n := offset + 1
			allowed := float64(burst) + rate*until.Sub(from).Seconds()
			if float64(n) > allowed+1e-6 {
				t.Fatalf("charged %d tokens in %v, bucket permits %.6f", n, until.Sub(from), allowed)
			}
		}
	}
}

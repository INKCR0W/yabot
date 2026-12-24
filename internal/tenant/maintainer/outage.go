package maintainer

import (
	"context"
	"fmt"
	"log/slog"
	"strconv"
	"time"

	"github.com/go-telegram/bot"

	"github.com/INKCR0W/yabot/internal/platform/i18n"
	"github.com/INKCR0W/yabot/internal/platform/sender"
	"github.com/INKCR0W/yabot/internal/platform/telegram"
)

const (
	alertQueueSize = 64
	failureReset   = 10 * time.Minute
	failingCount   = 3
	failingAfter   = time.Minute
	channelAfter   = 5 * time.Minute

	eventFailing       = "failing"
	eventStatusChannel = "status_channel"
	eventRecovered     = "recovered"
)

// Kinds that ServiceResult has texts of their own for. Any other kind is a verifier.
const (
	AdCheck  = "ad_check"
	AdReview = "ad_review"
)

type serviceFailures struct {
	first       time.Time
	count       int
	incident    *incident // Non-nil while the service is failing.
	channelSent bool
}

// incident records who received the failure alerts. Only the alert goroutine touches it after
// creation, and it handles the recovery after every failure alert of the same incident.
type incident struct{ delivered []int64 }

type alertJob struct {
	event, kind string
	failures    int
	elapsed     time.Duration
	targets     []int64
	incident    *incident
}

// ServiceResult records an error (ok false) or a proof that the service works (ok true). It does not wait for alerts to
// be sent.
func (m *Maintainer) ServiceResult(kind string, ok bool) {
	for _, event := range m.recordResult(kind, ok) {
		m.deps.Log.Log(context.Background(), slog.LevelInfo, "maintainer alert dropped", "event", event, "kind", kind)
	}
}

// recordResult updates the state and queues alerts, returning the events of alerts dropped by a full queue.
func (m *Maintainer) recordResult(kind string, ok bool) (dropped []string) {
	now := m.deps.Now()
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.running {
		return nil
	}
	state := m.failures[kind]
	if ok {
		if state != nil && state.incident != nil {
			m.enqueueAlert(&dropped, alertJob{
				event: eventRecovered, kind: kind, incident: state.incident,
			})
		}
		delete(m.failures, kind)
		return dropped
	}
	if state == nil {
		state = &serviceFailures{}
		m.failures[kind] = state
	}
	if state.incident == nil && state.count > 0 && now.Sub(state.first) > failureReset {
		*state = serviceFailures{}
	}
	if state.count == 0 {
		state.first = now
	}
	state.count++
	elapsed := now.Sub(state.first)
	config := m.alerts.Load()
	if state.incident == nil && state.count >= failingCount && elapsed >= failingAfter {
		state.incident = &incident{}
		if config.maintainers {
			m.enqueueAlert(&dropped, alertJob{
				event: eventFailing, kind: kind, incident: state.incident, targets: m.deps.Maintainers,
				failures: state.count, elapsed: elapsed,
			})
		}
	}
	if state.incident != nil && !state.channelSent && elapsed >= channelAfter && config.channelID != 0 {
		state.channelSent = true
		m.enqueueAlert(&dropped, alertJob{
			event: eventStatusChannel, kind: kind, incident: state.incident, targets: []int64{config.channelID},
			failures: state.count, elapsed: elapsed,
		})
	}
	return dropped
}

// alertText renders the job for one recipient: maintainers get their own language, the status channel English.
func (m *Maintainer) alertText(job alertJob, target int64) string {
	lang := i18n.En
	if target > 0 {
		lang = i18n.Resolve(m.deps.UserLanguage(target))
	}
	key := "maintainer.alerts."
	if job.kind == AdCheck || job.kind == AdReview {
		key += job.kind + "_"
	}
	if job.event == eventRecovered {
		return m.deps.Catalog.T(lang, key+"recovered", i18n.Args{"kind": job.kind})
	}
	return m.deps.Catalog.T(lang, key+"failing", i18n.Args{
		"kind": job.kind, "failures": strconv.Itoa(job.failures), "elapsed": job.elapsed.Truncate(time.Second).String(),
	})
}

// enqueueAlert must be called with m.mu held so that alerts queue in the order of state changes.
func (m *Maintainer) enqueueAlert(dropped *[]string, job alertJob) {
	select {
	case m.queue <- job:
	default:
		m.countAlert(job.event, "dropped")
		*dropped = append(*dropped, job.event)
	}
}

func (m *Maintainer) runAlerts() {
	for {
		select {
		case <-m.stop:
			return
		case job := <-m.queue:
			targets := job.targets
			if job.event == eventRecovered {
				targets = job.incident.delivered
			}
			for _, target := range targets {
				if m.stopping() {
					return
				}
				if result := m.sendText(target, m.alertText(job, target)); !delivered(result) {
					m.countAlert(job.event, "failed")
					// The sender does not log every outcome, such as a maintainer who blocked the bot.
					m.deps.Log.Log(context.Background(), slog.LevelInfo, "maintainer alert not delivered",
						"event", job.event, "outcome", failureOutcome(result), "recipient", recipientKind(target))
					continue
				}
				m.countAlert(job.event, "sent")
				if job.event != eventRecovered {
					job.incident.delivered = append(job.incident.delivered, target)
				}
			}
		}
	}
}

func (m *Maintainer) countAlert(event, outcome string) {
	m.deps.Metrics.GetOrCreateCounter(
		fmt.Sprintf(`yabot_maintainer_alerts_total{event=%q,outcome=%q}`, event, outcome)).Inc()
}

// sendText sends plain text and waits for the result. Callers must not run on sender goroutines.
func (m *Maintainer) sendText(chatID int64, text string) sender.Result {
	return sender.Call(m.deps.Sender, sender.Request{
		Class: sender.Background, ChatID: chatID, Method: "sendMessage", NoRetry: true,
		Do: func(ctx context.Context, b *bot.Bot) error {
			_, err := b.SendMessage(ctx, &bot.SendMessageParams{ChatID: chatID, Text: text})
			return telegram.SafeError(err, b.Token())
		},
	})
}

// delivered relies on dropped results carrying a Retry outcome.
func delivered(result sender.Result) bool {
	return result.Outcome.Class == telegram.OK
}

func failureOutcome(result sender.Result) string {
	if result.Dropped != 0 {
		return result.Dropped.String()
	}
	return result.Outcome.Class.String()
}

func recipientKind(chatID int64) string {
	if chatID < 0 {
		return "status_channel"
	}
	return "maintainer"
}

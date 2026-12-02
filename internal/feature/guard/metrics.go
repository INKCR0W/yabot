package guard

import (
	"context"
	"log/slog"

	"github.com/INKCR0W/yabot/internal/platform/obs"
	"github.com/VictoriaMetrics/metrics"
)

type guardMetrics struct {
	set     *metrics.Set
	active  *metrics.Gauge
	latency *metrics.Histogram
}

func newGuardMetrics(set *metrics.Set, activeRaids func() float64) guardMetrics {
	m := guardMetrics{set: set}
	if set != nil {
		m.active = set.GetOrCreateGauge("yabot_guard_sessions_active", nil)
		m.latency = set.GetOrCreateHistogram("yabot_guard_present_latency_seconds")
		set.GetOrCreateGauge("yabot_guard_raid_active", activeRaids)
	}
	return m
}

func (m guardMetrics) addActive(delta float64) {
	if m.active != nil {
		m.active.Add(delta)
	}
}

func (m guardMetrics) count(name string) {
	if m.set != nil {
		m.set.GetOrCreateCounter(name).Inc()
	}
}

func metricLabel(name, key, value string) string { return name + "{" + key + `="` + value + `"}` }

func (m guardMetrics) labeled(name, key, value string) { m.count(metricLabel(name, key, value)) }

func (m guardMetrics) record(e metricEffect) bool {
	switch e.Name {
	case "yabot_guard_present_latency_seconds":
		if m.latency != nil {
			m.latency.Update(e.Duration.Seconds())
		}
		return false
	case "yabot_guard_closed_total":
		m.labeled(e.Name, "result", string(e.Result))
		return false
	case "yabot_dispatch_stale_updates_total":
		m.labeled(e.Name, "route", e.Reason)
	default:
		if e.Reason == "" {
			m.count(e.Name)
		} else {
			m.labeled(e.Name, "reason", e.Reason)
		}
	}
	return true
}

func (g *Guard) observe(s Session, reason string, level slog.Level, attrs ...any) {
	g.metrics.labeled("yabot_guard_events_total", "reason", reason)
	g.log(s, "guard event", level, append([]any{"reason", reason}, attrs...)...)
}

func (g *Guard) log(s Session, msg string, level slog.Level, attrs ...any) {
	g.deps.Log.Log(context.Background(), level, msg,
		append([]any{"chat_id", s.Chat, "user_id", s.User, "query", obs.QueryTag(s.QueryID), "update_id", s.UpdateID}, attrs...)...)
}

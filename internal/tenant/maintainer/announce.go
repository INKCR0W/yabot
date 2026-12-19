package maintainer

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"unicode/utf16"

	"github.com/INKCR0W/yabot/internal/platform/miniapp/api"
)

const maxAnnouncementUnits = 4096

// announcementProgress reflects the latest announcement of this process. Guarded by Maintainer.mu.
type announcementProgress struct {
	Running bool `json:"running"`
	Total   int  `json:"total"`
	Sent    int  `json:"sent"`
	Failed  int  `json:"failed"`
}

type announcementTarget struct {
	chatID int64
	owner  bool
}

func (m *Maintainer) announce(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Text string `json:"text"`
	}
	if err := api.DecodeJSON(r, &input); err != nil {
		m.badRequest(w, r)
		return
	}
	text := input.Text
	if units := utf16Len(text); units < 1 || units > maxAnnouncementUnits {
		m.badRequest(w, r)
		return
	}
	m.mu.Lock()
	switch {
	case !m.running:
		m.mu.Unlock()
		m.fail(w, r, http.StatusServiceUnavailable, api.CodeBusy, slog.LevelInfo, "reason", "stopped")
		return
	case m.isAnnouncing():
		m.mu.Unlock()
		m.fail(w, r, http.StatusConflict, api.CodeConflict, slog.LevelInfo)
		return
	}
	targets := m.announcementTargets()
	progress := &announcementProgress{Running: true, Total: len(targets)}
	m.announcement = progress
	m.mu.Unlock()

	go m.runAnnouncement(progress, text, targets)
	m.deps.API.WriteJSON(w, http.StatusAccepted, struct {
		OK bool `json:"ok"`
	}{OK: true})
}

// isAnnouncing must be called with m.mu held.
func (m *Maintainer) isAnnouncing() bool {
	return m.announcement != nil && m.announcement.Running
}

func utf16Len(text string) int {
	units := 0
	for _, r := range text {
		units += utf16.RuneLen(r)
	}
	return units
}

// announcementTargets lists the status channel, then each distinct owner of a present chat.
func (m *Maintainer) announcementTargets() []announcementTarget {
	var targets []announcementTarget
	if channelID := m.alerts.Load().channelID; channelID != 0 {
		targets = append(targets, announcementTarget{chatID: channelID})
	}
	seen := make(map[int64]bool)
	for _, ref := range m.deps.Chats.Present() {
		if ref.OwnerID != 0 && !seen[ref.OwnerID] {
			seen[ref.OwnerID] = true
			targets = append(targets, announcementTarget{chatID: ref.OwnerID, owner: true})
		}
	}
	return targets
}

func (m *Maintainer) runAnnouncement(progress *announcementProgress, text string, targets []announcementTarget) {
	for _, target := range targets {
		if m.stopping() {
			break
		}
		outcome := "sent"
		switch {
		case target.owner && len(m.deps.Chats.OwnedBy(target.chatID)) == 0:
			outcome = "skipped"
		case !delivered(m.sendText(target.chatID, text)):
			outcome = "failed"
		}
		m.deps.Metrics.GetOrCreateCounter(fmt.Sprintf(`yabot_maintainer_announcements_total{outcome=%q}`, outcome)).Inc()
		m.mu.Lock()
		if outcome == "sent" {
			progress.Sent++
		} else {
			progress.Failed++
		}
		m.mu.Unlock()
	}
	m.mu.Lock()
	progress.Running = false
	final := *progress
	m.mu.Unlock()
	m.deps.Log.Log(context.Background(), slog.LevelInfo, "announcement finished",
		"total", final.Total, "sent", final.Sent, "failed", final.Failed)
}

func (m *Maintainer) readAnnouncement(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	var progress *announcementProgress
	if m.announcement != nil {
		copied := *m.announcement
		progress = &copied
	}
	m.mu.Unlock()
	m.deps.API.WriteJSON(w, http.StatusOK, progress)
}

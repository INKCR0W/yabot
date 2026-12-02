package guard

import (
	"sync"
	"time"
)

const (
	raidWindowSeconds = 10
	raidWindow        = raidWindowSeconds * time.Second
	maxRaidRate       = 50
	raidSamples       = maxRaidRate*raidWindowSeconds + 1
)

type raidMeter struct {
	mu      sync.Mutex
	now     func() time.Time
	chats   map[int64]*raidChat
	sweptAt time.Time
}

type raidChat struct {
	times  []time.Time
	next   int
	latest time.Time
}

func newRaidMeter(now func() time.Time) *raidMeter {
	return &raidMeter{now: now, chats: make(map[int64]*raidChat)}
}

func (m *raidMeter) record(chatID int64, rate int) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	chat := m.chats[chatID]
	if chat == nil {
		chat = new(raidChat)
		m.chats[chatID] = chat
	}
	chat.latest = now
	if len(chat.times) < raidSamples {
		chat.times = append(chat.times, now)
	} else {
		chat.times[chat.next] = now
		chat.next = (chat.next + 1) % raidSamples
	}
	return chat.active(now, rate*raidWindowSeconds)
}

func (m *raidMeter) active(rate func(int64) int) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	count := 0
	for id, chat := range m.chats {
		if chat.active(now, rate(id)*raidWindowSeconds) {
			count++
		}
	}
	return count
}

func (m *raidMeter) isActive(chatID int64, rate int) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	chat := m.chats[chatID]
	return chat != nil && chat.active(m.now(), rate*raidWindowSeconds)
}

func (m *raidMeter) sweep() {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	if now.Sub(m.sweptAt) < raidWindow {
		return
	}
	m.sweptAt = now
	for chatID, chat := range m.chats {
		if now.Sub(chat.latest) >= raidWindow {
			delete(m.chats, chatID)
		}
	}
}

func (c *raidChat) active(now time.Time, threshold int) bool {
	n := len(c.times)
	if n <= threshold {
		return false
	}
	// The threshold is exceeded exactly while the threshold+1 newest events fit in the window.
	oldest := c.times[(c.next+n-threshold-1)%n]
	return now.Sub(oldest) < raidWindow
}

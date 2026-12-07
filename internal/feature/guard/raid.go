package guard

import (
	"sync"
	"time"
)

const (
	raidWindowSeconds = 10
	raidWindow        = raidWindowSeconds * time.Second
	raidQuietPeriod   = 10 * time.Minute
	maxRaidRate       = 50
	raidSamples       = maxRaidRate*raidWindowSeconds + 1
)

type raidMeter struct {
	mu      sync.Mutex
	now     func() time.Time
	chats   map[int64]*raidChat
	records map[int64]*raidRecord
	sweptAt time.Time
}

type raidChat struct {
	times  []time.Time
	next   int
	latest time.Time
}

type raidRecord struct {
	chatID                     int64
	startedAt, lastExceededAt  time.Time
	applications               int
	approved, declined, queued int
}

func newRaidMeter(now func() time.Time) *raidMeter {
	return &raidMeter{now: now, chats: make(map[int64]*raidChat), records: make(map[int64]*raidRecord)}
}

func (m *raidMeter) record(chatID int64, rate int) (raiding, started bool, ended *raidRecord) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	ended = m.takeExpired(chatID, now)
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
	threshold := rate * raidWindowSeconds
	raiding = chat.active(now, threshold)
	if record := m.records[chatID]; record != nil {
		record.applications++
		if raiding {
			record.lastExceededAt = now
		}
	} else if raiding {
		m.records[chatID] = &raidRecord{
			chatID: chatID, startedAt: now, lastExceededAt: now, applications: threshold + 1,
		}
		started = true
	}
	return raiding, started, ended
}

func (m *raidMeter) recordResult(chatID int64, result Result) *raidRecord {
	m.mu.Lock()
	defer m.mu.Unlock()
	ended := m.takeExpired(chatID, m.now())
	record := m.records[chatID]
	if record == nil {
		return ended
	}
	switch result {
	case ResultApproved:
		record.approved++
	case ResultDeclined:
		record.declined++
	case ResultQueued:
		record.queued++
	}
	return ended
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

func (m *raidMeter) sweep() []*raidRecord {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	if now.Sub(m.sweptAt) < raidWindow {
		return nil
	}
	m.sweptAt = now
	var ended []*raidRecord
	for chatID := range m.records {
		if record := m.takeExpired(chatID, now); record != nil {
			ended = append(ended, record)
		}
	}
	for chatID, chat := range m.chats {
		if now.Sub(chat.latest) >= raidWindow {
			delete(m.chats, chatID)
		}
	}
	return ended
}

func (m *raidMeter) takeExpired(chatID int64, now time.Time) *raidRecord {
	record := m.records[chatID]
	if record == nil || now.Sub(record.lastExceededAt) < raidQuietPeriod {
		return nil
	}
	delete(m.records, chatID)
	return record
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

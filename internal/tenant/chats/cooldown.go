package chats

import (
	"maps"
	"time"

	"github.com/INKCR0W/yabot/internal/platform/dispatch"
)

type onboardingCooldowns struct {
	// A zero expiry marks a send in flight.
	entries map[int64]time.Time
}

func (c *Chats) onboardingBlocked(sh *dispatch.Shard, chatID int64) bool {
	cooldowns := &c.local(sh).onboarding
	now := c.now()
	maps.DeleteFunc(cooldowns.entries, func(_ int64, until time.Time) bool {
		return !until.IsZero() && !now.Before(until)
	})
	_, blocked := cooldowns.entries[chatID]
	return blocked
}

func (c *onboardingCooldowns) reserve(chatID int64) {
	if c.entries == nil {
		c.entries = make(map[int64]time.Time)
	}
	c.entries[chatID] = time.Time{}
}

func (c *onboardingCooldowns) finish(chatID int64, permissionFailure bool, completedAt time.Time) {
	if permissionFailure {
		delete(c.entries, chatID)
		return
	}
	c.entries[chatID] = completedAt.Add(MessageCooldown)
}

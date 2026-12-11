package main

import (
	"context"

	"github.com/INKCR0W/yabot/internal/feature/guard"
)

// guardPurger breaks the construction cycle between chats, which needs guard as a purger,
// and guard, which needs chats. The guard is bound before anything starts.
type guardPurger struct{ guard *guard.Guard }

func (p *guardPurger) PurgeChat(ctx context.Context, chatID int64, valid func() bool) error {
	return p.guard.PurgeChat(ctx, chatID, valid)
}

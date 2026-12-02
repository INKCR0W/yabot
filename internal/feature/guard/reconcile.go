package guard

import (
	"context"

	"github.com/INKCR0W/yabot/internal/platform/dispatch"
	"github.com/INKCR0W/yabot/internal/tenant/chats"
)

func (g *Guard) reconcileChats(_ context.Context, sh *dispatch.Shard) {
	local := g.shards.Get(sh)
	if local.chatVersion == g.deps.Chats.Version() {
		return
	}
	changes, version, full := g.deps.Chats.ChangesSince(local.chatVersion)
	local.chatVersion = version
	if full {
		for chat := range local.byChat {
			if g.chatState(chat) == chats.Removed {
				g.deferChatRemoval(sh, local, chat)
			}
		}
		return
	}
	for _, change := range changes {
		if change.State == chats.Removed {
			g.deferChatRemoval(sh, local, change.ChatID)
		}
	}
}

func (g *Guard) deferChatRemoval(sh *dispatch.Shard, local *shardState, chat int64) {
	for user := range local.byChat[chat] {
		work := &eventWork{source: Session{Chat: chat, User: user}, event: event{Kind: eventChatRemoved}}
		sh.DeferInternal(keyOf(chat, user), g.item(work))
	}
}

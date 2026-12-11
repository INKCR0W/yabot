package guard

import (
	"context"

	"github.com/INKCR0W/yabot/internal/platform/dispatch"
	"github.com/INKCR0W/yabot/internal/tenant/chats"
)

func (g *Guard) reconcileChats(_ context.Context, sh *dispatch.Shard) {
	local := g.shards.Get(sh)
	version := g.deps.Chats.Version()
	if local.chatVersion == version {
		return
	}
	local.chatVersion = version
	for chat := range local.byChat {
		if g.chatState(chat) == chats.Removed {
			g.deferChatRemoval(sh, local, chat)
		}
	}
}

func (g *Guard) deferChatRemoval(sh *dispatch.Shard, local *shardState, chat int64) {
	for user := range local.byChat[chat] {
		work := &eventWork{source: Session{Chat: chat, User: user}, event: event{Kind: eventChatRemoved}}
		sh.DeferInternal(keyOf(chat, user), g.item(work))
	}
}

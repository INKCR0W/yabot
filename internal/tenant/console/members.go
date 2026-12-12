package console

import (
	"context"
	"net/http"
	"time"

	"github.com/go-telegram/bot"

	"github.com/INKCR0W/yabot/internal/platform/sender"
	"github.com/INKCR0W/yabot/internal/platform/telegram"
	"github.com/INKCR0W/yabot/internal/tenant/chats"
)

func (c *Console) readMembers(r *http.Request, chatID int64) (viewResponse, error) {
	deadline := time.Now().Add(5 * time.Second)
	ctx, cancel := context.WithDeadline(r.Context(), deadline)
	defer cancel()

	var count int
	result := sender.CallContext(ctx, c.deps.Sender, sender.Request{
		Class: sender.Interactive, ChatID: chatID, Method: "getChatMemberCount", Deadline: deadline, NoRetry: true,
		Do: func(ctx context.Context, b *bot.Bot) error {
			var err error
			count, err = b.GetChatMemberCount(ctx, &bot.GetChatMemberCountParams{ChatID: chatID})
			return telegram.SafeError(err, b.Token())
		},
	})
	if err := lookupError(result); err != nil {
		return nil, err
	}
	return func(chats.ChatSnapshot) any {
		return struct {
			Count int `json:"count"`
		}{count}
	}, nil
}

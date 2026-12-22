package console

import (
	"context"
	"net/http"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"

	"github.com/INKCR0W/yabot/internal/platform/sender"
	"github.com/INKCR0W/yabot/internal/platform/telegram"
	"github.com/INKCR0W/yabot/internal/tenant/authz"
	"github.com/INKCR0W/yabot/internal/tenant/peerlist"
)

func (c *Console) readMembers(r *http.Request, chatID int64, _ authz.Grant) (viewResponse, error) {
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
	return func(authz.Grant) any {
		return struct {
			Count int `json:"count"`
		}{count}
	}, nil
}

// readAdmins lists the administrators to pick from, without the owner and bots.
func (c *Console) readAdmins(r *http.Request, chatID int64, _ authz.Grant) (viewResponse, error) {
	deadline := time.Now().Add(5 * time.Second)
	ctx, cancel := context.WithDeadline(r.Context(), deadline)
	defer cancel()

	var found []models.ChatMember
	result := sender.CallContext(ctx, c.deps.Sender, sender.Request{
		Class: sender.Interactive, ChatID: chatID, Method: "getChatAdministrators", Deadline: deadline, NoRetry: true,
		Do: func(ctx context.Context, b *bot.Bot) error {
			var err error
			found, err = b.GetChatAdministrators(ctx, &bot.GetChatAdministratorsParams{ChatID: chatID})
			return telegram.SafeError(err, b.Token())
		},
	})
	lookup := peerlist.NameResult{Result: result}
	c.reportMigration(chatID, []peerlist.NameResult{lookup})
	if !lookup.Found() {
		return nil, errPeerLookupFailed
	}
	admins := []peerlist.NamedPeer{}
	for _, member := range found {
		if a := member.Administrator; a != nil && !a.User.IsBot {
			name := peerlist.UserName(&a.User)
			admins = append(admins, peerlist.NamedPeer{
				ID: a.User.ID, Name: name.Name, Username: name.Username,
			})
		}
	}
	return func(authz.Grant) any {
		return struct {
			Admins []peerlist.NamedPeer `json:"admins"`
		}{admins}
	}, nil
}

package ads

import (
	"context"
	"sync"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"

	"github.com/a0love/yabot/internal/platform/sender"
	"github.com/a0love/yabot/internal/platform/telegram"
	"github.com/a0love/yabot/internal/tenant/peerlist"
)

const (
	keepTitles = 10 * time.Minute // Creators can change a title.
	maxTitles  = 1000
)

// titles remembers the titles of sticker sets, since members send the same few sets over and over.
type titles struct {
	mu    sync.Mutex
	bySet map[string]title
}

type title struct {
	text      string
	expiresAt time.Time
}

func (t *titles) get(set string, now time.Time) (string, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	found, ok := t.bySet[set]
	return found.text, ok && now.Before(found.expiresAt)
}

func (t *titles) put(set, text string, now time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.bySet == nil || len(t.bySet) >= maxTitles {
		t.bySet = make(map[string]title)
	}
	t.bySet[set] = title{text, now.Add(keepTitles)}
}

// titleOf returns the title of a sticker set, or "" if Telegram does not tell it in time.
func (a *Ads) titleOf(ctx context.Context, set string, senderID int64) string {
	if text, ok := a.titles.get(set, a.deps.Now()); ok {
		return text
	}
	ctx, cancel := context.WithTimeout(ctx, peerlist.NameTimeout)
	defer cancel()
	deadline, _ := ctx.Deadline()
	var found *models.StickerSet
	result := sender.CallContext(ctx, a.deps.Sender, sender.Request{
		// The sender, not the group, is what a 429 pauses.
		Class: sender.Background, ChatID: senderID, Method: "getStickerSet", Deadline: deadline, NoRetry: true,
		Do: func(ctx context.Context, b *bot.Bot) error {
			var err error
			found, err = b.GetStickerSet(ctx, &bot.GetStickerSetParams{Name: set})
			return telegram.SafeError(err, b.Token())
		},
	})
	if result.Outcome.Class != telegram.OK {
		a.countOutcome("sticker", "error")
		return ""
	}
	a.countOutcome("sticker", "found")
	a.titles.put(set, found.Title, a.deps.Now())
	return found.Title
}

package ads

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"

	"github.com/INKCR0W/yabot/internal/platform/classifier"
	"github.com/INKCR0W/yabot/internal/platform/dispatch"
	"github.com/INKCR0W/yabot/internal/platform/sender"
	"github.com/INKCR0W/yabot/internal/platform/telegram"
	"github.com/INKCR0W/yabot/internal/tenant/chats"
	"github.com/INKCR0W/yabot/internal/tenant/erasure"
)

const (
	// maxInFlight stays far below the dispatch tickets, so a slow service cannot hold up join requests.
	maxInFlight   = 256
	checkTimeout  = time.Minute
	bioTimeout    = 5 * time.Second
	recordTimeout = 2 * time.Second
)

type kind string

const (
	normal kind = "normal"
	ad     kind = "ad"
	adult  kind = "adult"
	unsure kind = "unsure"
)

type source string

const (
	byModel  source = "model"
	byReview source = "review"
)

// job is a message on its way through a check, with the state of its chat and sender when it arrived.
type job struct {
	message
	epoch uint64
	mark  erasure.Mark
}

func (a *Ads) handleMessage(_ context.Context, sh *dispatch.Shard, u *models.Update, _ time.Time, _ dispatch.Ack) {
	k := keyOf(u.Message.Chat.ID, u.Message.From.ID)
	if a.shards.Get(sh)[k] == passed {
		return
	}
	chat, _ := a.deps.Chats.State(k.A)
	j := job{message: messageOf(u.Message), epoch: chat.MemberEpoch, mark: a.deps.Erasure.Mark()}
	item := dispatch.Item{
		Name:  messageRoute,
		Run:   func(_ context.Context, sh *dispatch.Shard) { a.start(sh, k, j) },
		Abort: func(error) { a.drop("shutdown") },
	}
	if !sh.Defer(k, item) {
		a.drop("sender_busy")
	}
}

func (a *Ads) start(sh *dispatch.Shard, k dispatch.Key, j job) {
	cfg := a.settings.Get(k.A)
	// Things may have changed while the message waited behind earlier ones of the same member.
	if !cfg.Enabled || a.shards.Get(sh)[k] == passed {
		return
	}
	if !a.begin() {
		a.drop("overload")
		return
	}
	ticket, ok := sh.AdmitDeferrable()
	if !ok {
		a.end()
		a.drop("overload")
		return
	}
	sh.Hold(k)
	go func() {
		progress := 0
		defer a.end()
		defer ticket.Complete(func(_ context.Context, sh *dispatch.Shard) {
			if progress > 0 && a.isCurrent(j) {
				a.advance(sh, k, progress)
			}
			sh.Release(k)
		})
		defer func() {
			if value := recover(); value != nil {
				a.deps.Log.Error(fmt.Sprintf("ad check panicked (%T)\n%s", value, debug.Stack()), "chat_id", k.A)
			}
		}()
		progress = a.check(j, cfg)
	}()
}

func (a *Ads) begin() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.ctx.Err() != nil || a.inFlight >= maxInFlight {
		return false
	}
	a.inFlight++
	a.checks.Add(1)
	return true
}

func (a *Ads) end() {
	a.mu.Lock()
	a.inFlight--
	a.mu.Unlock()
	a.checks.Done()
}

// check returns how far the message brings its sender toward passing. Advertisements bring nothing: otherwise a few of
// them would end the checks while they are only recorded or deleted.
func (a *Ads) check(j job, cfg adSettings) int {
	ctx, cancel := context.WithTimeout(a.ctx, checkTimeout)
	defer cancel()
	result, err := a.deps.Classifier.Check(ctx, j.text)
	if err != nil {
		a.failed(ctx, "check", err)
		return 0
	}
	a.deps.ServiceResult("ad_check", true)
	by := byModel
	if kindOf(result, cfg) != normal {
		// A message does not tell whether its sender is an administrator.
		member, err := a.deps.Members.Member(ctx, j.userID, j.chatID)
		if err != nil {
			a.countOutcome("check", "unknown_sender")
			return 0
		}
		if member.Admin {
			a.countOutcome("check", "admin")
			return passed
		}
		if result.Ad == classifier.Unsure && cfg.Review {
			reviewed, err := a.deps.Classifier.Review(ctx, j.text, j.name, a.bio(ctx, j.userID), func() bool {
				// The sender may have deleted their data, or the owner may have turned reviews off, during the wait.
				now := a.settings.Get(j.chatID)
				return now.Enabled && now.Review && a.isCurrent(j)
			})
			if err != nil {
				a.failed(ctx, "review", err)
			} else {
				a.deps.ServiceResult("ad_review", true)
				result, by = reviewed, byReview
				a.countOutcome("review", string(reviewed.Ad))
			}
		}
	}
	found := kindOf(result, cfg)
	a.countOutcome("check", string(found))
	if found != normal {
		done := a.act(j, found)
		a.record(j, found, by, done)
	}
	if found == normal || found == unsure {
		return 1
	}
	return 0
}

func kindOf(result classifier.Result, cfg adSettings) kind {
	switch {
	case result.Ad == classifier.Yes:
		return ad
	case result.Adult && cfg.OnAdult != allow:
		return adult
	case result.Ad == classifier.Unsure:
		return unsure
	default:
		return normal
	}
}

// bio is empty when the lookup fails, which leaves the review with the message and the name.
func (a *Ads) bio(ctx context.Context, userID int64) string {
	ctx, cancel := context.WithTimeout(ctx, bioTimeout)
	defer cancel()
	deadline, _ := ctx.Deadline()
	var info *models.ChatFullInfo
	result := sender.CallContext(ctx, a.deps.Sender, sender.Request{
		// The user, not the group, is what a 429 pauses.
		Class: sender.Background, ChatID: userID, Method: "getChat", Deadline: deadline, NoRetry: true,
		Do: func(ctx context.Context, b *bot.Bot) error {
			var err error
			info, err = b.GetChat(ctx, &bot.GetChatParams{ChatID: userID})
			return telegram.SafeError(err, b.Token())
		},
	})
	if result.Outcome.Class != telegram.OK || info == nil {
		return ""
	}
	return info.Bio
}

func (a *Ads) record(j job, found kind, by source, done handled) {
	// What was found is recorded even if the program is stopping.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(a.ctx), recordTimeout)
	defer cancel()
	err := a.deps.Store.WriteWait(ctx, insertRecord(record{
		message: j.message, kind: found, source: by, handled: done,
	}, func() bool { return a.isCurrent(j) }))
	if err != nil {
		a.countWriteError("records")
		a.deps.Log.Warn("ad record may not have been written", "chat_id", j.chatID, "error", err)
	}
}

// isCurrent reports whether data about the message may still be stored: the sender must not have deleted their data.
func (a *Ads) isCurrent(j job) bool {
	_, ok := a.chatOf(j)
	return ok && a.deps.Erasure.Clean(j.userID, j.mark)
}

// chatOf returns false when the bot has left the group since the message arrived.
func (a *Ads) chatOf(j job) (chats.ChatSnapshot, bool) {
	chat, ok := a.deps.Chats.State(j.chatID)
	return chat, ok && (chat.State == chats.Active || chat.State == chats.Degraded) && chat.MemberEpoch == j.epoch
}

// failed must not log the message or the sender.
func (a *Ads) failed(ctx context.Context, step string, err error) {
	switch {
	case ctx.Err() != nil || errors.Is(err, classifier.ErrStale):
		a.countOutcome(step, "canceled")
	case errors.Is(err, classifier.ErrReviewDisabled):
		a.countOutcome(step, "disabled")
	default:
		a.countOutcome(step, "error")
		a.deps.ServiceResult("ad_"+step, false)
		a.deps.Log.LogAttrs(ctx, slog.LevelInfo, "classifier request failed", slog.String("step", step), slog.Any("error", err))
	}
}

func (a *Ads) countOutcome(step, outcome string) {
	a.count(fmt.Sprintf(`yabot_ads_%ss_total{outcome=%q}`, step, outcome))
}

func (a *Ads) drop(reason string) {
	a.count(fmt.Sprintf(`yabot_ads_dropped_total{reason=%q}`, reason))
}

func (a *Ads) countWriteError(table string) {
	a.count(fmt.Sprintf(`yabot_ads_write_errors_total{table=%q}`, table))
}

package ads

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/go-telegram/bot/models"

	"github.com/a0love/yabot/internal/platform/classifier"
	"github.com/a0love/yabot/internal/platform/dispatch"
	"github.com/a0love/yabot/internal/platform/sender"
	"github.com/a0love/yabot/internal/tenant/chats"
	"github.com/a0love/yabot/internal/tenant/erasure"
	"github.com/a0love/yabot/internal/tenant/peerlist"
)

const (
	// maxInFlight stays far below the dispatch tickets, so a slow service cannot hold up join requests.
	maxInFlight   = 256
	checkTimeout  = time.Minute
	recordTimeout = 2 * time.Second

	maxPinnedRunes = 200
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
	m := messageIn(u)
	k := keyOf(m.Chat.ID, m.From.ID)
	if a.isExempt(sh, k) {
		return
	}
	chat, _ := a.deps.Chats.State(k.A)
	j := job{message: messageOf(m), epoch: chat.MemberEpoch, mark: a.deps.Erasure.Mark()}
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
	if !cfg.Enabled || a.isExempt(sh, k) {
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
		defer a.end()
		defer ticket.Complete(func(_ context.Context, sh *dispatch.Shard) { sh.Release(k) })
		defer func() {
			if value := recover(); value != nil {
				a.deps.Log.Error(fmt.Sprintf("ad check panicked (%T)\n%s", value, debug.Stack()), "chat_id", k.A)
			}
		}()
		a.check(j, cfg)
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

func (a *Ads) check(j job, cfg adSettings) {
	ctx, cancel := context.WithTimeout(a.ctx, checkTimeout)
	defer cancel()
	if j.content == stickerTitle {
		if j.text = a.titleOf(ctx, j.text, j.userID); j.text == "" {
			return
		}
	}
	m := classifier.Message{Text: j.text, Name: j.name}
	result, ok := a.ask(ctx, m)
	if !ok {
		return
	}
	info := sync.OnceValue(func() *models.ChatFullInfo {
		return peerlist.LookupChat(ctx, a.deps.Sender, sender.Background, j.userID)
	})
	by, canLook := byModel, cfg.Review
	if kindOf(result, cfg) != normal || result.Profile {
		// A message does not tell whether its sender is an administrator.
		member, err := a.deps.Members.Member(ctx, j.userID, j.chatID)
		if err != nil {
			a.countOutcome("check", "unknown_sender")
			return
		}
		if member.Admin {
			a.countOutcome("check", "admin")
			return
		}
		if cfg.Review && result.Ad != classifier.Yes && (result.Ad == classifier.Unsure || result.Profile) {
			judged, reviewed, isPartial, ok := a.review(ctx, j, m, result.Profile, info)
			if ok {
				m, result, by = judged, reviewed, byReview
			}
			hasProfile := m.Bio != "" || m.Channel != ""
			if hasProfile {
				a.rememberProfile(j, info(), kindOf(result, cfg), isPartial, false)
			}
			// After a failed review, the same requests would only fail again. That includes a review with the profile that the
			// AI had asked for.
			canLook = ok && !hasProfile && !result.Profile
		}
		if by == byModel && result.Ad != classifier.Yes && result.Profile {
			if m.Bio = bioOf(info()); m.Bio != "" {
				if withBio, ok := a.ask(ctx, m); ok {
					result = withBio
				}
			}
		}
	}
	if canLook && kindOf(result, cfg) == normal {
		if judged, reviewed, ok := a.lookAtProfile(ctx, j, cfg, m, info); ok {
			m, result, by = judged, reviewed, byReview
		}
	}
	found := kindOf(result, cfg)
	a.countOutcome("check", string(found))
	if found == normal {
		return
	}
	r := record{message: j.message, channel: m.Channel, kind: found, part: classifier.Text, source: by, handled: a.act(j, found)}
	if found != adult {
		r.part = result.Part
	}
	if a.repeatsName(ctx, r) {
		return
	}
	r.bio = bioOf(info())
	a.record(j, r)
}

// review asks the AI, and returns the message with all that was judged. Most messages are judged without the profile, which
// ordinary members fill with links too. needsProfile is what the local model says; the AI can still notice that the text
// sends its readers there. isPartial is that of the profile.
func (a *Ads) review(ctx context.Context, j job, m classifier.Message, needsProfile bool, info func() *models.ChatFullInfo) (
	judged classifier.Message, result classifier.Result, isPartial, ok bool) {
	if needsProfile {
		m.Bio, m.Channel, isPartial = a.profile(ctx, info())
	}
	result, ok = a.askAI(ctx, j, m)
	if !ok || needsProfile || !result.Profile || result.Ad == classifier.Yes {
		return m, result, isPartial, ok
	}
	full := m
	if full.Bio, full.Channel, isPartial = a.profile(ctx, info()); full.Bio != "" || full.Channel != "" {
		if withProfile, ok := a.askAI(ctx, j, full); ok {
			return full, withProfile, isPartial, true
		}
	}
	return m, result, isPartial, true
}

func (a *Ads) askAI(ctx context.Context, j job, m classifier.Message) (classifier.Result, bool) {
	result, err := a.deps.Classifier.Review(ctx, m, func() bool {
		// The sender may have deleted their data, or the owner may have turned reviews off, during the wait.
		now := a.settings.Get(j.chatID)
		return now.Enabled && now.Review && a.isCurrent(j)
	})
	if err != nil {
		a.failed(ctx, "review", err)
		return classifier.Result{}, false
	}
	a.deps.ServiceResult("ad_review", true)
	a.countOutcome("review", string(result.Ad))
	return result, true
}

func (a *Ads) ask(ctx context.Context, m classifier.Message) (classifier.Result, bool) {
	result, err := a.deps.Classifier.Check(ctx, m)
	if err != nil {
		a.failed(ctx, "check", err)
		return classifier.Result{}, false
	}
	a.deps.ServiceResult("ad_check", true)
	return result, true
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

// profile returns the bio, and the title, description and newest pinned message of the channel shown on the profile,
// one per line. isPartial reports that only the title of the channel could be found out.
func (a *Ads) profile(ctx context.Context, info *models.ChatFullInfo) (bio, channel string, isPartial bool) {
	if info == nil {
		a.countOutcome("profile", "error")
		return "", "", false
	}
	if shown := info.PersonalChat; shown != nil {
		lines := []string{shown.Title}
		found := peerlist.LookupChat(ctx, a.deps.Sender, sender.Background, shown.ID)
		if isPartial = found == nil; !isPartial {
			lines = append(lines, found.Description)
			if found.PinnedMessage != nil {
				lines = append(lines, truncate(textOf(found.PinnedMessage), maxPinnedRunes))
			}
		}
		for i, line := range lines {
			lines[i] = oneLine(line)
		}
		channel = strings.Join(slices.DeleteFunc(lines, func(line string) bool { return line == "" }), "\n")
	}
	if info.Bio == "" && channel == "" {
		a.countOutcome("profile", "empty")
	} else {
		a.countOutcome("profile", "found")
	}
	return info.Bio, channel, isPartial
}

func oneLine(text string) string { return strings.Join(strings.Fields(text), " ") }

func bioOf(info *models.ChatFullInfo) string {
	if info == nil {
		return ""
	}
	return info.Bio
}

func (a *Ads) record(j job, r record) {
	// What was found is recorded even if the program is stopping.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(a.ctx), recordTimeout)
	defer cancel()
	err := a.deps.Store.WriteWait(ctx, insertRecord(r, func() bool { return a.isCurrent(j) }))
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

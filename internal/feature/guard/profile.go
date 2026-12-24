package guard

import (
	"context"
	"errors"
	"log/slog"

	"github.com/INKCR0W/yabot/internal/platform/classifier"
	"github.com/INKCR0W/yabot/internal/platform/sender"
	"github.com/INKCR0W/yabot/internal/tenant/chats"
	"github.com/INKCR0W/yabot/internal/tenant/erasure"
	"github.com/INKCR0W/yabot/internal/tenant/peerlist"
)

type Classifier interface {
	Check(ctx context.Context, m classifier.Message) (classifier.Result, error)
	Review(ctx context.Context, m classifier.Message, valid func() bool) (classifier.Result, error)
}

// adReason tells whether the applicant's name or bio is an advertisement. It is empty if not, and also if that stays
// unclear or a service fails: the applicant has passed verification. mark is from when they submitted it.
func (g *Guard) adReason(ctx context.Context, s Session, mark erasure.Mark) Reason {
	isOn := func() bool {
		state := g.chatState(s.Chat)
		return state != chats.Removed && Decision(g.chatSettings(s.Chat, state).OnAdProfile) != DecisionApprove
	}
	if g.deps.Classifier == nil || !isOn() {
		return ""
	}
	m := classifier.Message{Name: s.Name}
	if info := peerlist.LookupUser(ctx, g.deps.Sender, sender.Interactive, s.User); info != nil {
		m.Name, m.Bio = peerlist.ChatName(info).Name, info.Bio
	}
	result, err := g.deps.Classifier.Check(ctx, m)
	g.countResult(ctx, "check", result, err)
	if err == nil && result.Ad == classifier.Unsure {
		result, err = g.deps.Classifier.Review(ctx, m, func() bool { return isOn() && g.deps.Erasure.Clean(s.User, mark) })
		g.countResult(ctx, "review", result, err)
	}
	switch {
	case err != nil || result.Ad != classifier.Yes:
		return ""
	case result.Part == classifier.Name:
		return ReasonAdName
	case result.Part == classifier.Bio:
		return ReasonAdBio
	default:
		return ""
	}
}

// countResult must not log the name or the bio.
func (g *Guard) countResult(ctx context.Context, step string, result classifier.Result, err error) {
	outcome := string(result.Ad)
	switch {
	case err == nil:
		g.reportService("ad_"+step, true)
	case ctx.Err() != nil || errors.Is(err, classifier.ErrStale):
		outcome = "canceled"
	case errors.Is(err, classifier.ErrReviewDisabled):
		outcome = "disabled"
	default:
		outcome = "error"
		g.reportService("ad_"+step, false)
		g.deps.Log.LogAttrs(ctx, slog.LevelInfo, "classifier request failed", slog.String("step", step), slog.Any("error", err))
	}
	g.metrics.labeled("yabot_guard_profile_"+step+"s_total", "outcome", outcome)
}

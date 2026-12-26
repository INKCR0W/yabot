package ads

import (
	"context"
	"hash/maphash"
	"maps"
	"sync"
	"time"

	"github.com/go-telegram/bot/models"

	"github.com/a0love/yabot/internal/platform/classifier"
	"github.com/a0love/yabot/internal/platform/dispatch"
)

const (
	lookInterval = 24 * time.Hour
	maxLooks     = 4 // At a time. In a flood, Telegram would soon refuse all lookups.
	maxLookedAt  = 50_000
)

// looks remembers when the profile of a sender was last looked at. Of what it said, only a hash may be kept.
type looks struct {
	running chan struct{}
	seed    maphash.Seed

	mu       sync.Mutex
	bySender map[dispatch.Key]look
}

type look struct {
	at     time.Time
	judged uint64 // Hash of the profile that is not judged again, or zero.
}

func (l *looks) get(k dispatch.Key) look {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.bySender[k]
}

// put asks valid under the lock, so that a deletion either prevents the entry or finds it.
func (l *looks) put(k dispatch.Key, latest look, valid func() bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !valid() {
		return
	}
	if l.bySender == nil || len(l.bySender) >= maxLookedAt {
		l.bySender = make(map[dispatch.Key]look)
	}
	l.bySender[k] = latest
}

func (l *looks) forget(k dispatch.Key) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.bySender, k)
}

func (l *looks) forgetAll(matches func(dispatch.Key) bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	maps.DeleteFunc(l.bySender, func(k dispatch.Key, _ look) bool { return matches(k) })
}

func (l *looks) hash(profile classifier.Message) uint64 { return maphash.Comparable(l.seed, profile) }

// lookAtProfile judges the profile of someone whose message is normal, and like review returns all that was judged. Some
// write nothing but greetings and advertise in their bio or channel. It looks once a day whatever they write, since members
// send greetings too.
func (a *Ads) lookAtProfile(ctx context.Context, j job, cfg adSettings, m classifier.Message, info func() *models.ChatFullInfo) (
	judged classifier.Message, result classifier.Result, ok bool) {
	last := a.looks.get(keyOf(j.chatID, j.userID))
	if a.deps.Now().Sub(last.at) < lookInterval {
		return m, result, false
	}
	select {
	case a.looks.running <- struct{}{}:
		defer func() { <-a.looks.running }()
	default:
		a.countOutcome("daily_profile", "busy")
		return m, result, false
	}
	outcome := a.screenProfile(ctx, j, cfg, last.judged, info)
	isPartial := false
	if outcome == suspicious {
		outcome = "error"
		if judged, result, isPartial, ok = a.review(ctx, j, m, true, info); ok {
			outcome = string(kindOf(result, cfg))
		}
	}
	a.countOutcome("daily_profile", outcome)
	a.rememberProfile(j, info(), kind(outcome), isPartial, true)
	return judged, result, ok
}

// suspicious is the outcome of a screening that leaves the verdict to the AI.
const suspicious = "suspicious"

// screenProfile finds out without the AI whether a profile needs it. last is the hash of the one that is not judged again.
func (a *Ads) screenProfile(ctx context.Context, j job, cfg adSettings, last uint64, info func() *models.ChatFullInfo) string {
	if info() == nil {
		return "error"
	}
	profile := profileOf(info())
	if profile == (classifier.Message{}) {
		return "empty"
	}
	if a.looks.hash(profile) == last {
		return "unchanged"
	}
	result, ok := a.ask(ctx, profile)
	if !ok {
		return "error"
	}
	if result.Ad == classifier.No {
		return string(normal)
	}
	member, err := a.deps.Members.Member(ctx, j.userID, j.chatID)
	switch {
	case err != nil:
		return "unknown_sender"
	case member.Admin:
		return "admin"
	case cfg.OnAd == recordOnly && a.repeatsBio(ctx, j.message, profile.Bio): // All it could add is the same record.
		return "repeated"
	default:
		return suspicious
	}
}

// rememberProfile is called after every look, and after a message was judged together with the profile. The last verdict
// decides whether the profile is judged again before it changes. After normal and unsure it is not: the AI does not always
// say the same, so asking every day would add up its mistakes. After anything else it is, so that a group that deletes or
// bans can do so again. An outcome without a verdict leaves that as it was.
func (a *Ads) rememberProfile(j job, info *models.ChatFullInfo, outcome kind, isPartial, isLook bool) {
	k := keyOf(j.chatID, j.userID)
	latest := a.looks.get(k)
	isSettled := outcome == normal || outcome == unsure
	if isLook || isSettled {
		latest.at = a.deps.Now()
	}
	switch {
	case isSettled && !isPartial:
		latest.judged = a.looks.hash(profileOf(info))
	case isSettled || outcome == ad || outcome == adult:
		latest.judged = 0
	}
	a.looks.put(k, latest, func() bool { return a.isCurrent(j) })
}

// profileOf returns the parts of a profile that take no further lookup, as a message that says nothing else.
func profileOf(info *models.ChatFullInfo) classifier.Message {
	m := classifier.Message{Bio: info.Bio}
	if info.PersonalChat != nil {
		m.Channel = oneLine(info.PersonalChat.Title)
	}
	return m
}

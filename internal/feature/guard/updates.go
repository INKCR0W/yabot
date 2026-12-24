package guard

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/INKCR0W/yabot/internal/platform/dispatch"
	"github.com/INKCR0W/yabot/internal/platform/sender"
	"github.com/INKCR0W/yabot/internal/tenant/chats"
	"github.com/INKCR0W/yabot/internal/tenant/peerlist"
	"github.com/go-telegram/bot/models"
)

func (g *Guard) handleApplication(_ context.Context, sh *dispatch.Shard, u *models.Update, recvAt time.Time, ack dispatch.Ack) {
	req := u.ChatJoinRequest
	applicant := peerlist.UserName(&req.From)
	s := Session{Chat: req.Chat.ID, User: req.From.ID, Name: applicant.Name, Username: applicant.Username, QueryID: req.QueryID,
		UpdateID: u.ID, ReqDate: int64(req.Date), RecvAt: recvAt}
	if _, ok := dispatch.OrderOf(u); !ok || s.Chat == 0 || s.User <= 0 || s.UpdateID <= 0 || s.ReqDate <= 0 {
		g.observe(s, "invalid_update", slog.LevelError)
		ack.Done(dispatch.Permanent(errors.New("guard: invalid join request update")))
		return
	}
	w := &eventWork{source: s, ack: ack, viaLink: req.InviteLink != nil, lang: req.From.LanguageCode, userChatID: req.UserChatID}
	w.primaryLink = w.viaLink && req.InviteLink.IsPrimary
	if !sh.Defer(keyOf(s.Chat, s.User), g.item(w)) {
		g.observe(s, "mailbox_full", slog.LevelInfo)
		w.answer(dispatch.ErrBusy)
	}
}

func (g *Guard) isBlacklisted(chatID, userID int64) bool {
	return g.deps.Blacklisted != nil && g.deps.Blacklisted(chatID, userID)
}

// DeclineBlacklisted declines the user's undecided application in the chat, if any. Call it once the blacklist entry
// is visible to Deps.Blacklisted. It returns without waiting; a full or stopped dispatcher only logs.
func (g *Guard) DeclineBlacklisted(chatID, userID int64) {
	k := keyOf(chatID, userID)
	work := &eventWork{source: Session{Chat: chatID, User: userID}, event: event{Kind: eventBlacklisted}}
	err := g.deps.Dispatcher.Submit(k, func(_ context.Context, sh *dispatch.Shard) { sh.DeferInternal(k, g.item(work)) })
	if err != nil {
		g.observe(work.source, "blacklist_decline_dropped", slog.LevelError)
	}
}

func (g *Guard) runApplication(sh *dispatch.Shard, k dispatch.Key, local *shardState, w *eventWork, now time.Time) {
	if w.source.QueryID == "" {
		// Without a query YaBot can only message the applicant, and only where it is the assigned join request bot.
		if chat, ok := g.deps.Chats.State(w.source.Chat); ok && chat.GuardAssigned {
			w.source.Mode, w.source.QueryID, w.source.UserChatID = ModePrivate, newPrivateQueryID(), w.userChatID
			g.observe(w.source, "private_application", slog.LevelInfo, "via_link", w.viaLink, "primary_link", w.primaryLink)
		}
	}
	s := w.source
	in := application{chat: s.Chat, user: s.User, name: s.Name, username: s.Username, queryID: s.QueryID, mode: s.Mode, userChatID: w.userChatID,
		order: s.Order(), recvAt: s.RecvAt, now: now, presentBudget: g.deps.PresentBudget, backlogCutoff: g.deps.BacklogCutoff,
		viaLink: w.viaLink, primaryLink: w.primaryLink}
	if s.QueryID != "" {
		if current, ok := local.sessions[k]; ok {
			in.active = &current.Session
		}
		if recent, ok := local.recent.get(k, now); ok {
			in.recentOrder, in.declinedAt, in.cooldownNotified = &recent.Order, recent.DeclinedAt, recent.CooldownNotified
		}
	}
	handedOff := false
	defer func() {
		if !handedOff {
			g.releaseClaim(w)
		}
	}()
	var raidStarted bool
	var raidEnded *raidRecord
	result := decideApplication(in, applicationQueries{
		chatState: func() chats.ChatState {
			w.chatState = g.chatState(s.Chat)
			return w.chatState
		},
		age:        func() time.Duration { return g.deps.Skew.Age(s.RecvAt, s.ReqDate) },
		settings:   func() Settings { return g.chatSettings(s.Chat, w.chatState) },
		raidActive: func(rate int) bool { return g.raid.isActive(s.Chat, rate) },
		recordRaid: func(rate int) bool {
			var raiding bool
			raiding, raidStarted, raidEnded = g.raid.record(s.Chat, rate)
			if raiding {
				g.deps.Sender.SetChatWeight(s.Chat, g.deps.RaidWeight, now.Add(raidWindow))
			}
			return raiding
		},
		isBlacklisted: func() bool { return g.isBlacklisted(s.Chat, s.User) },
		reserveChat: func() bool {
			w.claim.chat = g.quota.takeChat(s.Chat)
			return w.claim.chat
		},
		reserveGlobal: func() bool {
			w.claim.total = g.quota.takeTotal()
			return w.claim.total
		},
		wouldMiss: func(by time.Time) bool {
			target, method := s.Chat, p0Method
			if s.Mode == ModePrivate {
				target, method = s.UserChatID, sendMessageMethod
			}
			return g.deps.Sender.WouldMiss(sender.Deadline, target, method, by)
		},
	})
	g.sendRaidSummary(raidEnded)
	if raidStarted {
		g.sendNotice(s.Chat, noticeRaidStarted, nil)
	}
	if result.outcome == applicationCreate {
		handedOff = g.apply(sh, k, local, w, result.effects[0].Persist.Session, result.effects, now)
		return
	}
	g.releaseClaim(w)
	g.finishApplication(sh, k, local, w, result, now)
}

func (g *Guard) chatState(chat int64) chats.ChatState {
	if snapshot, ok := g.deps.Chats.State(chat); ok {
		return snapshot.State
	}
	return chats.NoRecord
}

func (g *Guard) chatSettings(chat int64, state chats.ChatState) Settings {
	if state == chats.NoRecord || state == chats.Onboarding {
		// Zero is not a Telegram chat ID, so this reads the registered defaults.
		chat = 0
	}
	return g.settings.Get(chat)
}

func (g *Guard) finishApplication(sh *dispatch.Shard, k dispatch.Key, local *shardState, w *eventWork, r applicationResult, now time.Time) {
	if r.outcome == applicationMissed || r.outcome == applicationDirectQueue || r.outcome == applicationUnassigned {
		local.recent.advance(k, w.source.Order(), w.source.RecvAt, now)
	}
	g.executeEffects(sh, k, w, r.effects, r.outcome == applicationDirectQueue)
	w.answer(nil)
}

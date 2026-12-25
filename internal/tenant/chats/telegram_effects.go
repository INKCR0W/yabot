package chats

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"

	"github.com/INKCR0W/yabot/internal/platform/dispatch"
	"github.com/INKCR0W/yabot/internal/platform/i18n"
	"github.com/INKCR0W/yabot/internal/platform/sender"
	"github.com/INKCR0W/yabot/internal/platform/telegram"
	"github.com/INKCR0W/yabot/internal/tenant/notify"
)

type probeDelivery struct {
	chats  *Chats
	key    dispatch.Key
	ticket dispatch.Ticket
	result ProbeFinished
	bans   []int64

	// waiting counts the unfinished requests of a parallel Probe. A sequential Probe leaves it zero.
	parallel bool
	waiting  atomic.Int32
}

func (c *Chats) sendProbe(k dispatch.Key, ticket dispatch.Ticket, request ProbeRequest) {
	p := &probeDelivery{chats: c, key: k, ticket: ticket, result: ProbeFinished{Request: request}}
	// Page views favor latency. Other Probes stop early to avoid needless calls.
	if request.Trigger == ProbeViewed {
		p.parallel = true
		p.waiting.Store(3)
		p.getChat()
		p.getMember()
		p.getAdmins()
		return
	}
	p.getChat()
}

// join drops what a sequential Probe would not have asked for once every parallel request is done.
func (p *probeDelivery) join() {
	if p.waiting.Add(-1) != 0 {
		return
	}
	state, _ := p.result.Member.Membership.state()
	switch {
	case !probeOK(p.result.Chat.Result):
		p.result.Member, p.result.Admins = ProbeMember{}, ProbeAdmins{}
		p.complete()
	case !probeOK(p.result.Member.Result) || !state.isPresent():
		p.result.Admins = ProbeAdmins{}
		p.complete()
	default:
		p.finishAdmins()
	}
}

func (p *probeDelivery) finishAdmins() {
	if probeOK(p.result.Admins.Result) && p.chats.observeAdmins != nil {
		p.chats.observeAdmins(p.key.A, p.bans, p.result.Request.Erasure, func() bool {
			chat, ok := p.chats.State(p.key.A)
			return ok && chat.State.isPresent() && chat.MemberEpoch == p.result.Request.MemberEpoch
		})
	}
	p.complete()
}

func (p *probeDelivery) complete() {
	p.chats.completeEvent(p.ticket, p.key, p.result)
}

func (p *probeDelivery) getChat() {
	var detail ProbeChat
	p.chats.enqueueTelegram(sender.Request{
		Class: sender.Background, ChatID: p.key.A, Method: "getChat",
		Do: func(ctx context.Context, b *bot.Bot) error {
			chat, err := b.GetChat(ctx, &bot.GetChatParams{ChatID: p.key.A})
			if err != nil {
				return telegram.SafeError(err, b.Token())
			}
			if chat == nil {
				return errors.New("getChat returned no chat")
			}
			detail = ProbeChat{
				Type: chat.Type, Title: chat.Title, JoinByRequest: chat.JoinByRequest,
				GuardVisible:  chat.GuardBot != nil,
				GuardAssigned: chat.GuardBot != nil && chat.GuardBot.ID == p.chats.botID,
			}
			return nil
		},
	}, func(result sender.Result) {
		detail.Result = result
		p.result.Chat = detail
		if p.parallel {
			p.join()
			return
		}
		if !probeOK(result) {
			p.complete()
			return
		}
		p.getMember()
	}, func(result sender.Result) {
		p.result.Chat = ProbeChat{Result: result}
		p.complete()
	})
}

func (p *probeDelivery) getMember() {
	var membership Membership
	p.chats.enqueueTelegram(sender.Request{
		Class: sender.Background, ChatID: p.key.A, Method: "getChatMember",
		Do: func(ctx context.Context, b *bot.Bot) error {
			member, err := b.GetChatMember(ctx, &bot.GetChatMemberParams{ChatID: p.key.A, UserID: p.chats.botID})
			if err != nil {
				return telegram.SafeError(err, b.Token())
			}
			if member == nil {
				return errors.New("getChatMember returned no member")
			}
			membership = MembershipOf(*member)
			return nil
		},
	}, func(result sender.Result) {
		p.result.Member = ProbeMember{Result: result, Membership: membership}
		if p.parallel {
			p.join()
			return
		}
		state, _ := membership.state()
		if !probeOK(result) || !state.isPresent() {
			p.complete()
			return
		}
		p.getAdmins()
	}, func(result sender.Result) {
		p.result.Member = ProbeMember{Result: result}
		p.complete()
	})
}

func (p *probeDelivery) getAdmins() {
	var creatorID int64
	var bans []int64
	p.chats.enqueueTelegram(sender.Request{
		Class: sender.Background, ChatID: p.key.A, Method: "getChatAdministrators",
		Do: func(ctx context.Context, b *bot.Bot) error {
			admins, err := b.GetChatAdministrators(ctx, &bot.GetChatAdministratorsParams{ChatID: p.key.A})
			if err != nil {
				return telegram.SafeError(err, b.Token())
			}
			if admins == nil {
				return errors.New("getChatAdministrators returned no administrator list")
			}
			creatorID, bans = 0, nil // The sender may call Do again.
			for _, admin := range admins {
				if admin.Type != models.ChatMemberTypeOwner {
					if a := admin.Administrator; a != nil && a.CanRestrictMembers && !a.User.IsBot {
						bans = append(bans, a.User.ID)
					}
					continue
				}
				if admin.Owner == nil || admin.Owner.User == nil || admin.Owner.User.ID == 0 {
					return errors.New("getChatAdministrators returned a creator without a user ID")
				}
				if creatorID == 0 {
					creatorID = admin.Owner.User.ID
				}
			}
			return nil
		},
	}, func(result sender.Result) {
		p.result.Admins = ProbeAdmins{Result: result, CreatorID: creatorID}
		p.bans = bans
		if p.parallel {
			p.join()
			return
		}
		p.finishAdmins()
	}, func(result sender.Result) {
		p.result.Admins = ProbeAdmins{Result: result}
		p.complete()
	})
}

const (
	errIdleLeaveCanceled  chatError = "idle chat leave canceled before execution"
	errPurgeLeaveCanceled chatError = "chat purge leave canceled before execution"
)

type leaveFlight struct {
	chatID int64
	epoch  uint64
}

func (s *shardState) updateLeaveFlights(flight leaveFlight, delta int) {
	remaining := s.leaves[flight] + delta
	if remaining == 0 {
		delete(s.leaves, flight)
	} else {
		s.leaves[flight] = remaining
	}
}

func (c *Chats) sendLeave(sh *dispatch.Shard, k dispatch.Key, ticket dispatch.Ticket, effect LeaveChat) bool {
	local := c.local(sh)
	flight := leaveFlight{chatID: k.A, epoch: effect.Membership.Epoch}
	trackFlight := effect.Source == LeavePurge || effect.Source == LeaveIdle
	done := func(result sender.Result) {
		ticket.Complete(func(_ context.Context, sh *dispatch.Shard) {
			work := &eventWork{
				event: LeaveFinished{Source: effect.Source, Membership: effect.Membership, FactVersion: effect.FactVersion, Result: result},
			}
			if trackFlight {
				work.reply = func(error) { local.updateLeaveFlights(flight, -1) }
			}
			c.enqueueInternalWork(sh, k, work)
			if effect.Source == LeaveRejected && hasLeft(result) && result.Outcome.Class != telegram.OK {
				c.enqueueMigrationResult(sh, k, result)
				c.observeMetric(k.A, Metric{Kind: LeaveOutcome, Outcome: result.Outcome})
			}
		})
	}
	request := telegramRequest(sender.Request{
		Class: sender.Background, ChatID: k.A, Method: "leaveChat",
		NoRetry: trackFlight,
		Do: func(ctx context.Context, b *bot.Bot) error {
			if effect.Source == LeavePurge {
				snapshot, _ := c.State(k.A)
				if !canLeaveForPurge(snapshot.State, snapshot.PurgeRequested) || snapshot.MemberEpoch != effect.Membership.Epoch {
					return &telegram.Error{Outcome: telegram.Outcome{Class: telegram.Unknown}, Err: errPurgeLeaveCanceled}
				}
			}
			if effect.Source == LeaveIdle && !c.canExecuteIdleLeave(k.A, effect) {
				// There is no Telegram outcome for a request canceled locally.
				return &telegram.Error{Outcome: telegram.Outcome{Class: telegram.Unknown}, Err: errIdleLeaveCanceled}
			}
			return leaveChat(ctx, b, k.A)
		},
	}, done, done)
	if err := c.submitTelegram(request); err != nil {
		if effect.Source == LeaveRejected && errors.Is(err, sender.ErrBusy) {
			c.count(`yabot_chats_overload_total{source="sender_queue"}`)
			return false
		}
		request.Done(sender.RejectedResult(err))
	}
	if trackFlight {
		local.updateLeaveFlights(flight, 1)
	}
	return true
}

func leaveChat(ctx context.Context, b *bot.Bot, chatID int64) error {
	left, err := b.LeaveChat(ctx, &bot.LeaveChatParams{ChatID: chatID})
	if err == nil && !left {
		return errors.New("leaveChat returned false")
	}
	return telegram.SafeError(err, b.Token())
}

func (c *Chats) canExecuteIdleLeave(chatID int64, effect LeaveChat) bool {
	entry, exists := c.view.lookup(chatID)
	return exists && entry.snapshot.MemberEpoch == effect.Membership.Epoch && entry.factVersion == effect.FactVersion &&
		entry.snapshot.State.canLeaveIdle() && !entry.snapshot.EverActive
}

func (c *Chats) sendOnboarding(sh *dispatch.Shard, k dispatch.Key, ticket dispatch.Ticket, effect OnboardingMessage) {
	c.local(sh).onboarding.reserve(k.A)
	done := func(result sender.Result) {
		completedAt := c.now()
		ticket.Complete(func(_ context.Context, sh *dispatch.Shard) {
			c.enqueueMigrationResult(sh, k, result)
			c.local(sh).onboarding.finish(k.A, result.Outcome.Class == telegram.Permission, completedAt)
			c.observeDelivery(k.A, "onboarding", result)
		})
	}
	c.enqueueTelegram(sender.Request{
		Class: sender.Background, ChatID: k.A, Method: "sendMessage", NoRetry: true,
		Do: func(ctx context.Context, b *bot.Bot) error {
			message := c.onboardingParams(k.A, effect)
			_, err := b.SendMessage(ctx, &message)
			return telegram.SafeError(err, b.Token())
		},
	}, done, done)
}

func (c *Chats) onboardingParams(chatID int64, effect OnboardingMessage) bot.SendMessageParams {
	lang := i18n.Resolve(effect.Language)
	guardKey := "chats.onboarding.guard_unknown"
	if effect.GuardKnown {
		guardKey = "chats.onboarding.guard_unassigned"
		if effect.GuardAssigned {
			guardKey = "chats.onboarding.guard_assigned"
		}
	}
	parts := []string{
		c.catalog.HTML(lang, "chats.onboarding.intro", nil),
		c.catalog.HTML(lang, guardKey, nil),
	}
	if effect.JoinByRequest {
		parts = append(parts, c.catalog.HTML(lang, "chats.onboarding.join_by_request", nil))
	}
	buttons := [][]models.InlineKeyboardButton{{{
		Text: c.catalog.T(lang, "chats.buttons.settings", nil),
		URL:  "https://t.me/" + c.botUsername + "?startapp=c" + strconv.FormatInt(chatID, 10),
	}}}
	if effect.NeedsInviteUsers {
		parts = append(parts, c.rightsText(lang, "chats.onboarding.missing_invite", nil))
		buttons = append(buttons, []models.InlineKeyboardButton{c.inviteButton(lang)})
	} else {
		parts = append(parts, c.catalog.HTML(lang, "chats.onboarding.has_invite", nil))
	}
	return bot.SendMessageParams{
		ChatID: chatID, Text: strings.Join(parts, "\n\n"), ParseMode: models.ParseModeHTML,
		ReplyMarkup: models.InlineKeyboardMarkup{InlineKeyboard: buttons}, DisableNotification: true,
	}
}

func (c *Chats) notifyPermissionLost(record Record) {
	if record.Type == models.ChatTypeChannel {
		return
	}
	const cooldown = 24 * time.Hour
	lang := i18n.Resolve(c.userLanguage(record.OwnerID))
	c.notifier.Send(notify.Notice{
		ChatID: record.ChatID, OwnerID: record.OwnerID, Kind: "permission_lost", Cooldown: cooldown,
		Text:    c.rightsText(lang, "chats.downgrade.group", i18n.Args{"title": record.Title}),
		Buttons: [][]models.InlineKeyboardButton{{c.inviteButton(lang)}},
	})
}

// rightsText is a text that asks for the rights in the link of inviteButton.
func (c *Chats) rightsText(lang, key string, args i18n.Args) string {
	text := c.catalog.HTML(lang, key, args)
	if c.asksToDelete {
		text += "\n\n" + c.catalog.HTML(lang, "chats.onboarding.delete_right", nil)
	}
	return text
}

func (c *Chats) inviteButton(lang string) models.InlineKeyboardButton {
	rights := "invite_users+restrict_members"
	if c.asksToDelete {
		rights += "+delete_messages"
	}
	return models.InlineKeyboardButton{
		Text: c.catalog.T(lang, "chats.buttons.grant_invite", nil), URL: "https://t.me/" + c.botUsername + "?startgroup&admin=" + rights,
	}
}

func (c *Chats) enqueueMigrationResult(sh *dispatch.Shard, k dispatch.Key, result sender.Result) {
	if result.Dropped == 0 && result.Outcome.Class == telegram.Migrated {
		c.enqueueInternal(sh, k, MigrationReported{To: result.Outcome.MigrateTo})
	}
}

func (c *Chats) enqueueTelegram(request sender.Request, done, failure func(sender.Result)) {
	request = telegramRequest(request, done, failure)
	if err := c.submitTelegram(request); err != nil {
		request.Done(sender.RejectedResult(err))
	}
}

func telegramRequest(request sender.Request, done, failure func(sender.Result)) sender.Request {
	// A panic while chaining requests still has to return the caller's ticket.
	request.Done = func(result sender.Result) {
		returned := false
		defer func() {
			if !returned {
				recover()
				failure(telegramCallbackFailure("telegram completion callback panicked"))
			}
		}()
		done(result)
		returned = true
	}
	return request
}

func (c *Chats) submitTelegram(request sender.Request) error {
	returned := false
	defer func() {
		if !returned {
			recover()
			request.Done(telegramCallbackFailure("telegram enqueue panicked"))
		}
	}()
	err := c.sender.Enqueue(request)
	returned = true
	return err
}

func telegramCallbackFailure(message string) sender.Result {
	return sender.Result{Outcome: telegram.Outcome{Class: telegram.Fatal}, Err: errors.New(message)}
}

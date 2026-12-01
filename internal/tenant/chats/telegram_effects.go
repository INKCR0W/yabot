package chats

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"

	"github.com/INKCR0W/yabot/internal/platform/dispatch"
	"github.com/INKCR0W/yabot/internal/platform/i18n"
	"github.com/INKCR0W/yabot/internal/platform/sender"
	"github.com/INKCR0W/yabot/internal/platform/telegram"
)

type periodicProbeGate struct {
	interval time.Duration
	mu       sync.Mutex
	next     time.Time
	queued   *periodicProbePermit
}

type periodicProbePermit struct{ gate *periodicProbeGate }

func (g *periodicProbeGate) reserve(now time.Time) *periodicProbePermit {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.queued != nil || now.Before(g.next) {
		return nil
	}
	// A queued request owns the permit until the sender first runs or drops it.
	g.queued = &periodicProbePermit{gate: g}
	return g.queued
}

func (p *periodicProbePermit) started(now time.Time) {
	p.finish(now.Add(p.gate.interval))
}

func (p *periodicProbePermit) finish(next time.Time) {
	if p == nil {
		return
	}
	g := p.gate
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.queued == p {
		g.queued = nil
		g.next = next
	}
}

type probeDelivery struct {
	chats  *Chats
	key    dispatch.Key
	ticket dispatch.Ticket
	result ProbeFinished
	permit *periodicProbePermit
}

func (c *Chats) sendProbe(k dispatch.Key, ticket dispatch.Ticket, request ProbeRequest, permit *periodicProbePermit) {
	p := probeDelivery{chats: c, key: k, ticket: ticket, result: ProbeFinished{Request: request}, permit: permit}
	p.getChat()
}

func (p *probeDelivery) complete() {
	p.chats.completeEvent(p.ticket, p.key, p.result)
}

func (p *probeDelivery) getChat() {
	var detail ProbeChat
	p.chats.enqueueTelegram(sender.Request{
		Class: sender.Background, ChatID: p.key.A, Method: "getChat",
		Do: func(ctx context.Context, b *bot.Bot) error {
			if p.permit != nil {
				p.permit.started(p.chats.now())
			}
			chat, err := b.GetChat(ctx, &bot.GetChatParams{ChatID: p.key.A})
			if err != nil {
				return safeTelegramError(err, b.Token())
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
		p.permit.finish(time.Time{})
		detail.Result = result
		p.result.Chat = detail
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
				return safeTelegramError(err, b.Token())
			}
			if member == nil {
				return errors.New("getChatMember returned no member")
			}
			membership = MembershipOf(*member)
			return nil
		},
	}, func(result sender.Result) {
		p.result.Member = ProbeMember{Result: result, Membership: membership}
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
	p.chats.enqueueTelegram(sender.Request{
		Class: sender.Background, ChatID: p.key.A, Method: "getChatAdministrators",
		Do: func(ctx context.Context, b *bot.Bot) error {
			admins, err := b.GetChatAdministrators(ctx, &bot.GetChatAdministratorsParams{ChatID: p.key.A})
			if err != nil {
				return safeTelegramError(err, b.Token())
			}
			if admins == nil {
				return errors.New("getChatAdministrators returned no administrator list")
			}
			for _, admin := range admins {
				if admin.Type != models.ChatMemberTypeOwner {
					continue
				}
				if admin.Owner == nil || admin.Owner.User == nil || admin.Owner.User.ID == 0 {
					return errors.New("getChatAdministrators returned a creator without a user ID")
				}
				creatorID = admin.Owner.User.ID
				break
			}
			return nil
		},
	}, func(result sender.Result) {
		p.result.Admins = ProbeAdmins{Result: result, CreatorID: creatorID}
		p.complete()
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
		NoRetry: effect.Source == LeavePurge || effect.Source == LeaveIdle,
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
		reason := sender.Busy
		if effect.Source == LeavePurge && errors.Is(err, sender.ErrClosed) {
			reason = sender.Shutdown
		}
		request.Done(sender.DroppedResult(reason, err))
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
	return safeTelegramError(err, b.Token())
}

func (c *Chats) canExecuteIdleLeave(chatID int64, effect LeaveChat) bool {
	entry, exists := c.view.lookup(chatID)
	return exists && entry.snapshot.MemberEpoch == effect.Membership.Epoch && entry.factVersion == effect.FactVersion &&
		entry.snapshot.State.canLeaveIdle() && !entry.snapshot.EverActive
}

func (c *Chats) sendOnboarding(sh *dispatch.Shard, k dispatch.Key, ticket dispatch.Ticket, effect OnboardingMessage) {
	c.local(sh).onboarding.reserve(k.A)
	c.sendChatMessage(k.A, func() bot.SendMessageParams {
		return c.onboardingParams(k.A, effect)
	}, func(result sender.Result) {
		completedAt := c.now()
		ticket.Complete(func(_ context.Context, sh *dispatch.Shard) {
			c.enqueueMigrationResult(sh, k, result)
			next := c.local(sh).onboarding.finish(k.A, result.Outcome.Class == telegram.Permission, completedAt)
			c.queueOnboarding(sh, k, next)
			c.observeDelivery(k.A, "onboarding", result)
		})
	})
}

func (c *Chats) onboardingParams(chatID int64, effect OnboardingMessage) bot.SendMessageParams {
	lang := i18n.Resolve(c.general.Get(chatID).Language, effect.Language.Actor)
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
		parts = append(parts, c.catalog.HTML(lang, "chats.onboarding.missing_invite", nil))
		buttons = append(buttons, []models.InlineKeyboardButton{c.inviteButton(lang)})
	} else {
		parts = append(parts, c.catalog.HTML(lang, "chats.onboarding.has_invite", nil))
	}
	return bot.SendMessageParams{
		ChatID: chatID, Text: strings.Join(parts, "\n\n"), ParseMode: models.ParseModeHTML,
		ReplyMarkup: models.InlineKeyboardMarkup{InlineKeyboard: buttons}, DisableNotification: true,
	}
}

func (c *Chats) sendDowngrade(k dispatch.Key, ticket dispatch.Ticket, effect DowngradeMessage) {
	c.sendChatMessage(k.A, func() bot.SendMessageParams {
		lang := i18n.Resolve(c.general.Get(k.A).Language, effect.Language.Actor)
		return bot.SendMessageParams{
			ChatID: k.A, Text: c.catalog.HTML(lang, "chats.downgrade.notice", nil), ParseMode: models.ParseModeHTML,
			ReplyMarkup: models.InlineKeyboardMarkup{InlineKeyboard: [][]models.InlineKeyboardButton{{c.inviteButton(lang)}}}, DisableNotification: true,
		}
	}, func(result sender.Result) {
		ticket.Complete(func(_ context.Context, sh *dispatch.Shard) {
			c.enqueueMigrationResult(sh, k, result)
			c.observeDelivery(k.A, "downgrade", result)
		})
	})
}

func (c *Chats) inviteButton(lang string) models.InlineKeyboardButton {
	return models.InlineKeyboardButton{
		Text: c.catalog.T(lang, "chats.buttons.grant_invite", nil),
		URL:  "https://t.me/" + c.botUsername + "?startgroup&admin=invite_users",
	}
}

func (c *Chats) enqueueMigrationResult(sh *dispatch.Shard, k dispatch.Key, result sender.Result) {
	if result.Dropped == 0 && result.Outcome.Class == telegram.Migrated {
		c.enqueueInternal(sh, k, MigrationReported{To: result.Outcome.MigrateTo})
	}
}

func (c *Chats) sendChatMessage(chatID int64, params func() bot.SendMessageParams, done func(sender.Result)) {
	c.enqueueTelegram(sender.Request{
		Class: sender.Background, ChatID: chatID, Method: "sendMessage", NoRetry: true,
		Do: func(ctx context.Context, b *bot.Bot) error {
			message := params()
			_, err := b.SendMessage(ctx, &message)
			return safeTelegramError(err, b.Token())
		},
	}, func(result sender.Result) {
		if result.Dropped == sender.Busy && errors.Is(result.Err, sender.ErrClosed) {
			result.Dropped = sender.Shutdown
		}
		done(result)
	}, done)
}

func (c *Chats) enqueueTelegram(request sender.Request, done, failure func(sender.Result)) {
	request = telegramRequest(request, done, failure)
	if err := c.submitTelegram(request); err != nil {
		request.Done(sender.DroppedResult(sender.Busy, err))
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

func safeTelegramError(err error, token string) error {
	if err == nil {
		return nil
	}
	outcome := telegram.Classify(err)
	if description := telegramErrorDescription(err); description != "" {
		if token != "" {
			escaped := url.QueryEscape(token)
			description = strings.NewReplacer(token, "***", url.PathEscape(token), "***", escaped, "***",
				strings.ReplaceAll(escaped, "%3A", "%3a"), "***").Replace(description)
		}
		return &telegram.Error{Outcome: outcome, Err: errors.New(description)}
	}
	cause := err
	for inner := errors.Unwrap(cause); inner != nil; inner = errors.Unwrap(cause) {
		cause = inner
	}
	return &telegram.Error{Outcome: outcome, Err: fmt.Errorf("telegram request failed (%s, %T)", outcome.Class, cause)}
}

func telegramErrorDescription(err error) string {
	// SDK API errors have a known sentinel or structured rate-limit or migration data.
	for cause := err; cause != nil; cause = errors.Unwrap(cause) {
		switch failure := cause.(type) {
		case *bot.TooManyRequestsError:
			description, _ := strings.CutPrefix(failure.Message, bot.ErrorTooManyRequests.Error()+", ")
			return description
		case *bot.MigrateError:
			description, _ := strings.CutPrefix(failure.Message, bot.ErrorBadRequest.Error()+": ")
			return description
		}
		switch sentinel := errors.Unwrap(cause); sentinel {
		case bot.ErrorBadRequest, bot.ErrorUnauthorized, bot.ErrorForbidden, bot.ErrorNotFound, bot.ErrorConflict:
			description, _ := strings.CutPrefix(cause.Error(), sentinel.Error()+", ")
			return description
		}
	}
	return ""
}

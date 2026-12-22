package console

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/go-telegram/bot/models"

	"github.com/INKCR0W/yabot/internal/platform/miniapp/api"
	"github.com/INKCR0W/yabot/internal/tenant/authz"
	"github.com/INKCR0W/yabot/internal/tenant/chats"
)

func (c *Console) claimChat(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	identity, _ := api.IdentityFrom(ctx)
	userID := identity.UserID
	if !c.claimByUser.Allow(userID, c.claimWindow()) {
		c.rejectClaim(w, r, 0, "user_rate_limited", errRateLimited)
		return
	}
	chatID, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		c.rejectClaim(w, r, 0, "bad_request", errBadRequest)
		return
	}
	var request *struct{}
	if err := api.DecodeJSON(r, &request); err != nil {
		c.rejectClaim(w, r, chatID, "bad_request", fmt.Errorf("%w: %w", errBadRequest, err))
		return
	}
	if request == nil {
		c.rejectClaim(w, r, chatID, "bad_request", errBadRequest)
		return
	}
	chat, ok := c.deps.Chats.State(chatID)
	if !ok || chat.Type == models.ChatTypeChannel ||
		(chat.State != chats.Onboarding && chat.State != chats.Active && chat.State != chats.Degraded) {
		c.rejectClaim(w, r, chatID, "chat_forbidden", authz.ErrForbidden)
		return
	}
	if !c.claimRequests.Allow(chatID, c.claimWindow()) {
		c.rejectClaim(w, r, chatID, "chat_request_rate_limited", errRateLimited)
		return
	}
	token, err := c.deps.Chats.ClaimToken(userID, chatID)
	if err != nil {
		c.rejectClaim(w, r, chatID, "token_failed", err)
		return
	}
	creator, _, err := c.deps.Authz.ConfirmOwner(ctx, userID, chatID)
	if err != nil {
		c.rejectClaim(w, r, chatID, "confirmation_failed", err)
		return
	}
	if !creator {
		c.rejectClaim(w, r, chatID, "not_creator", authz.ErrForbidden)
		return
	}
	if !c.claimSubmissions.Allow(chatID, c.claimWindow()) {
		c.rejectClaim(w, r, chatID, "chat_submission_rate_limited", errRateLimited)
		return
	}
	if err := c.deps.Chats.SetOwner(ctx, chatID, userID, token); err != nil {
		c.rejectClaim(w, r, chatID, "set_owner_failed", err)
		return
	}
	response, err := c.loadView(r, chatID, authz.View, c.chatDetail, false)
	if err != nil {
		if errors.Is(err, authz.ErrBotNotAdmin) {
			c.countClaim("bot_not_admin")
			c.writeAuthzError(w, r, chatID, err)
			return
		}
		c.rejectClaim(w, r, chatID, "view_failed", err)
		return
	}
	c.countClaim("ok")
	c.deps.API.WriteJSON(w, http.StatusOK, response)
}

func (c *Console) claimWindow() time.Time {
	// Whole-minute steps refill the entire budget at each boundary using elapsed process time.
	elapsed := c.deps.Now().Sub(c.claimWindowOrigin)
	return c.claimWindowOrigin.Add(elapsed.Truncate(time.Minute))
}

func (c *Console) rejectClaim(w http.ResponseWriter, r *http.Request, chatID int64, outcome string, err error) {
	c.countClaim(outcome)
	c.writeError(w, r, chatID, err, nil)
}

func (c *Console) countClaim(outcome string) {
	c.deps.Metrics.GetOrCreateCounter(`yabot_console_claim_total{outcome=` + strconv.Quote(outcome) + `}`).Inc()
}

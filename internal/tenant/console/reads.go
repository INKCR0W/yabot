package console

import (
	"context"
	"net/http"
	"strconv"
	"time"

	"github.com/go-telegram/bot/models"

	"github.com/INKCR0W/yabot/internal/platform/miniapp/api"
	"github.com/INKCR0W/yabot/internal/tenant/authz"
	"github.com/INKCR0W/yabot/internal/tenant/chats"
	"github.com/INKCR0W/yabot/internal/tenant/contract"
)

type chatListEntry struct {
	ID            int64           `json:"id"`
	Title         string          `json:"title"`
	Type          models.ChatType `json:"type"`
	State         chats.ChatState `json:"state"`
	GuardAssigned bool            `json:"guard_assigned"`
}

type chatDetails struct {
	ID            int64           `json:"id"`
	Title         string          `json:"title"`
	State         chats.ChatState `json:"state"`
	BotRights     map[string]bool `json:"bot_rights"`
	GuardAssigned bool            `json:"guard_assigned"`
	Summaries     []summary       `json:"summaries"`
	BlockedTotal  int64           `json:"blocked_total"`
	BlockedToday  int64           `json:"blocked_today"`
	Verifying     int             `json:"verifying"`
	AdsToday      *int64          `json:"ads_today,omitempty"`
	Role          role            `json:"role"`
}

type role string

const (
	roleOwner   role = "owner"
	roleManager role = "manager"
)

type summary struct {
	Feature string   `json:"feature"`
	Title   string   `json:"title"`
	Lines   []string `json:"lines"`
}

func (c *Console) listChats(w http.ResponseWriter, r *http.Request) {
	identity, _ := api.IdentityFrom(r.Context())
	refs := c.deps.Authz.ChatsOf(identity.UserID)
	ids := make([]int64, len(refs))
	for i, ref := range refs {
		ids[i] = ref.ID
	}
	isMaintainer := c.deps.Maintainer(identity.UserID)
	c.deps.API.WriteJSON(w, http.StatusOK, struct {
		Chats      []chatListEntry `json:"chats"`
		Shared     []chatListEntry `json:"shared"`
		Maintainer bool            `json:"maintainer"`
		Classifier bool            `json:"classifier,omitempty"`
		Language   string          `json:"language"`
		Stats      *contract.Stats `json:"stats,omitempty"`
	}{
		Chats: listEntries(refs), Shared: listEntries(c.deps.Authz.SharedWith(identity.UserID)),
		Maintainer: isMaintainer, Classifier: isMaintainer && c.deps.HasClassifier,
		Language: c.deps.Prefs.Language(identity.UserID), Stats: c.listStats(r, ids),
	})
}

func listEntries(refs []authz.ChatRef) []chatListEntry {
	entries := make([]chatListEntry, len(refs))
	for i, ref := range refs {
		entries[i] = chatListEntry{ID: ref.ID, Title: ref.Title, Type: ref.Type, State: ref.State, GuardAssigned: ref.GuardAssigned}
	}
	return entries
}

func (c *Console) listStats(r *http.Request, ids []int64) *contract.Stats {
	if len(ids) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(r.Context(), time.Second)
	defer cancel()
	stats, err := c.deps.Stats.WeeklyStats(ctx, ids)
	if err != nil {
		c.logError(r, 0, err, classifyError(err), "operation", "weekly_stats")
		return nil
	}
	return &stats
}

type viewResponse func(authz.Grant) any

type viewReader func(*http.Request, int64, authz.Grant) (viewResponse, error)

func (c *Console) withView(op authz.Op, read viewReader) http.HandlerFunc {
	return c.serveView(op, read, false)
}

// With refresh set, chats rechecks facts that Telegram does not push before the answer.
func (c *Console) serveView(op authz.Op, read viewReader, refresh bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		chatID, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if err != nil {
			c.writeError(w, r, 0, errBadRequest, nil)
			return
		}
		response, err := c.loadView(r, chatID, op, read, refresh)
		if err != nil {
			c.writeAuthzError(w, r, chatID, err)
			return
		}
		c.deps.API.WriteJSON(w, http.StatusOK, response)
	}
}

func (c *Console) loadView(r *http.Request, chatID int64, op authz.Op, read viewReader, refresh bool) (any, error) {
	ctx := r.Context()
	identity, _ := api.IdentityFrom(ctx)
	grant, err := c.deps.Authz.Authorize(ctx, identity.UserID, chatID, "", op)
	if err != nil {
		return nil, err
	}
	buildResponse, readErr := read(r, chatID, grant)
	// Recheck even after a failed read so that a caller who lost access learns nothing from the outcome.
	if grant, err = c.deps.Authz.Recheck(ctx, identity.UserID, chatID, op, grant.Basis); err != nil {
		return nil, err
	}
	if readErr != nil {
		return nil, readErr
	}
	if refresh {
		c.deps.Chats.RefreshForView(ctx, chatID)
		// The Probe may have changed the owner or state, so authorize the refreshed snapshot.
		if grant, err = c.deps.Authz.Recheck(ctx, identity.UserID, chatID, op, grant.Basis); err != nil {
			return nil, err
		}
	}
	return buildResponse(grant), nil
}

func (c *Console) chatDetail(r *http.Request, chatID int64, grant authz.Grant) (viewResponse, error) {
	total, today, err := c.deps.Stats.Blocked(r.Context(), chatID)
	if err != nil {
		return nil, err
	}
	verifying := c.deps.Stats.Verifying(chatID)
	var adsToday *int64
	if c.deps.Ads != nil {
		count, err := c.deps.Ads.AdsToday(r.Context(), chatID)
		if err != nil {
			return nil, err
		}
		adsToday = &count
	}
	lang := api.RequestLanguage(r)
	userRole, summarizers := roleOwner, c.deps.Summarizers
	if grant.Manager() {
		userRole, summarizers = roleManager, nil
	}
	summaries := make([]summary, 0, len(summarizers))
	for _, summarizer := range summarizers {
		value, present := summarizer.Summary(r.Context(), chatID, lang)
		if present {
			lines := append(make([]string, 0, len(value.Lines)), value.Lines...)
			summaries = append(summaries, summary{Feature: value.Feature, Title: value.Title, Lines: lines})
		}
	}
	return func(grant authz.Grant) any {
		chat := grant.Chat
		return chatDetails{
			ID: chat.ChatID, Title: chat.Title, State: chat.State, BotRights: botRights(chat.BotRights),
			GuardAssigned: chat.GuardAssigned, Summaries: summaries,
			BlockedTotal: total, BlockedToday: today, Verifying: verifying, AdsToday: adsToday, Role: userRole,
		}
	}, nil
}

func botRights(rights chats.BotRights) map[string]bool {
	return map[string]bool{
		"manage_chat":      rights&chats.ManageChat != 0,
		"delete_messages":  rights&chats.DeleteMessages != 0,
		"restrict_members": rights&chats.RestrictMembers != 0,
		"invite_users":     rights&chats.InviteUsers != 0,
		"pin_messages":     rights&chats.PinMessages != 0,
		"promote_members":  rights&chats.PromoteMembers != 0,
		"change_info":      rights&chats.ChangeInfo != 0,
	}
}

func (c *Console) chatSettings(r *http.Request, chatID int64, _ authz.Grant) (viewResponse, error) {
	schema := c.deps.Settings.Render(chatID, api.RequestLanguage(r))
	return func(authz.Grant) any { return schema }, nil
}

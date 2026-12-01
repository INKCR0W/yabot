package console

import (
	"context"
	"fmt"
	"net/http"
	"strconv"

	"github.com/go-telegram/bot/models"

	"github.com/INKCR0W/yabot/internal/platform/i18n"
	"github.com/INKCR0W/yabot/internal/platform/miniapp/api"
	"github.com/INKCR0W/yabot/internal/platform/miniapp/initdata"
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
}

type summary struct {
	Feature string   `json:"feature"`
	Title   string   `json:"title"`
	Lines   []string `json:"lines"`
}

type summaryPanic struct {
	index          int
	summarizerType string
}

func (summaryPanic) Error() string { return "console: summary callback panicked" }

func (c *Console) listChats(w http.ResponseWriter, r *http.Request) {
	identity, _ := api.IdentityFrom(r.Context())
	refs := c.deps.Authz.ChatsOf(identity.UserID)
	entries := make([]chatListEntry, 0, len(refs))
	for _, ref := range refs {
		entries = append(entries, chatListEntry(ref))
	}
	c.deps.API.WriteJSON(w, http.StatusOK, struct {
		Chats []chatListEntry `json:"chats"`
	}{Chats: entries})
}

type viewResponse func(chats.ChatSnapshot) any

type viewReader func(context.Context, int64, initdata.Identity) (viewResponse, error)

func (c *Console) withView(read viewReader) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		identity, _ := api.IdentityFrom(r.Context())
		chatID, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if err != nil {
			c.writeError(w, r, 0, errBadRequest, nil)
			return
		}
		response, err := c.loadView(r.Context(), identity, chatID, read)
		if err != nil {
			c.writeAuthzError(w, r, chatID, err)
			return
		}
		c.deps.API.WriteJSON(w, http.StatusOK, response)
	}
}

func (c *Console) loadView(ctx context.Context, identity initdata.Identity, chatID int64, read viewReader) (any, error) {
	const group = ""
	if _, err := c.deps.Authz.Authorize(ctx, identity.UserID, chatID, group, authz.View); err != nil {
		return nil, err
	}
	buildResponse, err := read(ctx, chatID, identity)
	if err != nil {
		return nil, err
	}
	chat, err := c.recheckView(ctx, identity.UserID, chatID, group)
	if err != nil {
		return nil, err
	}
	return buildResponse(chat), nil
}

func (c *Console) recheckView(ctx context.Context, userID, chatID int64, group string) (chats.ChatSnapshot, error) {
	if _, err := c.deps.Authz.Authorize(ctx, userID, chatID, group, authz.View); err != nil {
		return chats.ChatSnapshot{}, err
	}
	chat, ok := c.deps.Chats.State(chatID)
	if !ok || chat.OwnerID == 0 || chat.OwnerID != userID {
		return chats.ChatSnapshot{}, viewSnapshotError{authz.ErrForbidden}
	}
	switch chat.State {
	case chats.Active, chats.Degraded:
		return chat, nil
	case chats.Onboarding:
		return chats.ChatSnapshot{}, viewSnapshotError{authz.ErrBotNotAdmin}
	default:
		return chats.ChatSnapshot{}, viewSnapshotError{authz.ErrForbidden}
	}
}

func (c *Console) chatDetail(ctx context.Context, chatID int64, identity initdata.Identity) (viewResponse, error) {
	lang := i18n.Resolve(identity.Lang)
	summaries := make([]summary, 0, len(c.deps.Summarizers))
	for index, summarizer := range c.deps.Summarizers {
		value, present, err := readSummary(ctx, summarizer, chatID, lang, index)
		if err != nil {
			return nil, err
		}
		if present {
			lines := append(make([]string, 0, len(value.Lines)), value.Lines...)
			summaries = append(summaries, summary{Feature: value.Feature, Title: value.Title, Lines: lines})
		}
	}
	return func(chat chats.ChatSnapshot) any {
		return chatDetails{
			ID: chat.ChatID, Title: chat.Title, State: chat.State, BotRights: botRights(chat.BotRights),
			GuardAssigned: chat.GuardAssigned, Summaries: summaries,
		}
	}, nil
}

func readSummary(ctx context.Context, summarizer contract.Summarizer, chatID int64, lang string, index int) (_ contract.Summary, _ bool, err error) {
	completed := false
	defer func() {
		if !completed {
			recover()
			err = summaryPanic{index: index, summarizerType: fmt.Sprintf("%T", summarizer)}
		}
	}()
	value, present := summarizer.Summary(ctx, chatID, lang)
	completed = true
	return value, present, nil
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

func (c *Console) chatSettings(_ context.Context, chatID int64, identity initdata.Identity) (viewResponse, error) {
	schema := c.deps.Settings.Render(chatID, i18n.Resolve(identity.Lang))
	return func(chats.ChatSnapshot) any { return schema }, nil
}

func (c *Console) privacy(w http.ResponseWriter, _ *http.Request) {
	c.deps.API.WriteJSON(w, http.StatusOK, struct {
		PolicyURL string   `json:"policy_url"`
		Data      []string `json:"data"`
	}{PolicyURL: c.deps.PolicyURL, Data: c.deps.Data})
}

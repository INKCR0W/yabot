package console

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/INKCR0W/yabot/internal/platform/i18n"
	"github.com/INKCR0W/yabot/internal/platform/miniapp/api"
	"github.com/INKCR0W/yabot/internal/tenant/authz"
	"github.com/INKCR0W/yabot/internal/tenant/chats"
	"github.com/INKCR0W/yabot/internal/tenant/settings"
)

// Leave time to report a stalled write before the HTTP write deadline.
const purgeRequestTimeout = 12 * time.Second

func (c *Console) patchSettings(w http.ResponseWriter, r *http.Request) {
	chatID, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		c.writeError(w, r, 0, errBadRequest, nil)
		return
	}
	feature := r.PathValue("feature")
	group, ok := c.deps.Settings.PermGroup(feature)
	if !ok {
		c.writeError(w, r, chatID, settings.ErrUnknownFeature, nil)
		return
	}
	ifMatch := strings.Join(r.Header.Values("If-Match"), ",")
	if strings.TrimSpace(ifMatch) == "" {
		c.writeError(w, r, chatID, errBadRequest, nil)
		return
	}
	var patch map[string]json.RawMessage
	if err := api.DecodeJSON(r, &patch); err != nil {
		c.writeError(w, r, chatID, fmt.Errorf("%w: %w", errBadRequest, err), nil)
		return
	}
	if patch == nil {
		c.writeError(w, r, chatID, errBadRequest, nil)
		return
	}
	ctx := r.Context()
	identity, _ := api.IdentityFrom(ctx)
	valid := c.editValidity(chatID, identity.UserID)
	mark := c.deps.Erasure.Mark()
	grant, err := c.deps.Authz.Authorize(ctx, identity.UserID, chatID, group, authz.Edit)
	if err != nil {
		c.writeAuthzError(w, r, chatID, err)
		return
	}
	actor := settings.Actor{UserID: identity.UserID, Public: grant.Public, Erasure: mark}
	result, err := c.deps.Settings.Patch(ctx, feature, chatID, actor, patch, ifMatch, valid)
	if err != nil {
		var fields map[string]settings.LocalizedFieldResult
		if errors.Is(err, settings.ErrInvalid) {
			fields = c.deps.Settings.LocalizeFields(i18n.Resolve(identity.Lang), result)
		}
		c.writeError(w, r, chatID, err, fields)
		return
	}
	c.deps.API.WriteJSON(w, http.StatusOK, result)
}

// Take the membership epoch before live authorization so a rejoin invalidates an in-flight edit.
func (c *Console) editValidity(chatID, userID int64) func() bool {
	before, exists := c.deps.Chats.State(chatID)
	return func() bool {
		current, ok := c.deps.Chats.State(chatID)
		return exists && ok && current.MemberEpoch == before.MemberEpoch && current.OwnerID == userID &&
			(current.State == chats.Active || current.State == chats.Degraded)
	}
}

func (c *Console) purgeChat(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), purgeRequestTimeout)
	defer cancel()
	chatID, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		c.writeError(w, r, 0, errBadRequest, nil)
		return
	}
	var request map[string]*string
	if err := api.DecodeJSON(r, &request); err != nil {
		c.writeError(w, r, chatID, fmt.Errorf("%w: %w", errBadRequest, err), nil)
		return
	}
	confirm := request["confirm"]
	if len(request) != 1 || confirm == nil {
		c.writeError(w, r, chatID, errBadRequest, nil)
		return
	}
	identity, _ := api.IdentityFrom(ctx)
	before, _ := c.deps.Chats.State(chatID)
	if _, err := c.deps.Authz.Authorize(ctx, identity.UserID, chatID, "", authz.Edit); err != nil {
		c.writeAuthzError(w, r, chatID, err)
		return
	}
	chat, ok := c.deps.Chats.State(chatID)
	if !ok || chat.MemberEpoch != before.MemberEpoch {
		c.writeError(w, r, chatID, chats.ErrMembershipChanged, nil)
		return
	}
	if chat.OwnerID != identity.UserID {
		c.writeError(w, r, chatID, chats.ErrForbidden, nil)
		return
	}
	if chat.State != chats.Active && chat.State != chats.Degraded && chat.State != chats.Removed {
		c.writeError(w, r, chatID, chats.ErrForbidden, nil)
		return
	}
	if *confirm != chat.Title {
		c.writeError(w, r, chatID, errBadRequest, nil)
		return
	}
	if err := c.deps.Chats.Purge(ctx, chatID, identity.UserID, before.MemberEpoch); err != nil {
		c.writeError(w, r, chatID, err, nil)
		return
	}
	c.writeOK(w, http.StatusAccepted)
}

func (c *Console) deleteUser(w http.ResponseWriter, r *http.Request) {
	var request map[string]bool
	if err := api.DecodeJSON(r, &request); err != nil {
		c.writeError(w, r, 0, fmt.Errorf("%w: %w", errBadRequest, err), nil)
		return
	}
	if len(request) != 1 || !request["confirm"] {
		c.writeError(w, r, 0, errBadRequest, nil)
		return
	}
	ctx := context.WithoutCancel(r.Context())
	identity, _ := api.IdentityFrom(ctx)
	end := c.deps.Erasure.Begin(identity.UserID)
	defer end()
	for _, eraser := range c.deps.UserErasers {
		if err := eraser.DeleteUser(ctx, identity.UserID); err != nil {
			c.writeEraseError(w, r, eraser, err)
			return
		}
	}
	c.writeOK(w, http.StatusOK)
}

func (c *Console) writeOK(w http.ResponseWriter, status int) {
	c.deps.API.WriteJSON(w, status, struct {
		OK bool `json:"ok"`
	}{OK: true})
}

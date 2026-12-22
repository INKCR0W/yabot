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
	"github.com/INKCR0W/yabot/internal/tenant/access"
	"github.com/INKCR0W/yabot/internal/tenant/authz"
	"github.com/INKCR0W/yabot/internal/tenant/chats"
	"github.com/INKCR0W/yabot/internal/tenant/moderation"
	"github.com/INKCR0W/yabot/internal/tenant/peerlist"
	"github.com/INKCR0W/yabot/internal/tenant/settings"
)

// Leave time to report a stalled operation before the HTTP write deadline.
const slowRequestTimeout = 12 * time.Second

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
	mark := c.deps.Erasure.Mark()
	grant, err := c.deps.Authz.Authorize(ctx, identity.UserID, chatID, group, authz.Edit)
	if err != nil {
		c.writeAuthzError(w, r, chatID, err)
		return
	}
	actor := settings.Actor{UserID: identity.UserID, Public: grant.Public, Erasure: mark}
	result, err := c.deps.Settings.Patch(ctx, feature, chatID, actor, patch, ifMatch,
		c.validity(ctx, chatID, identity.UserID, authz.Edit, grant))
	if err != nil {
		var fields map[string]settings.LocalizedFieldResult
		if errors.Is(err, settings.ErrInvalid) {
			fields = c.deps.Settings.LocalizeFields(i18n.Resolve(identity.Lang), result)
		}
		c.writeError(w, r, chatID, err, fields)
		return
	}
	if feature == access.Feature {
		c.deps.Chats.RefreshAdmins(ctx, chatID) // Otherwise administrators wait for the next Probe.
	}
	c.deps.API.WriteJSON(w, http.StatusOK, result)
}

// copySettings needs View on the source chat in the path and Edit on the target chat in the body.
func (c *Console) copySettings(w http.ResponseWriter, r *http.Request) {
	fromChat, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		c.writeError(w, r, 0, errBadRequest, nil)
		return
	}
	var request struct {
		To int64 `json:"to"`
	}
	if err := api.DecodeJSON(r, &request); err != nil {
		c.writeError(w, r, fromChat, fmt.Errorf("%w: %w", errBadRequest, err), nil)
		return
	}
	if request.To == 0 || request.To == fromChat {
		c.writeError(w, r, fromChat, errBadRequest, nil)
		return
	}
	ctx := r.Context()
	identity, _ := api.IdentityFrom(ctx)
	source, err := c.deps.Authz.Authorize(ctx, identity.UserID, fromChat, "", authz.View)
	if err != nil {
		c.writeAuthzError(w, r, fromChat, err)
		return
	}
	mark := c.deps.Erasure.Mark()
	grant, err := c.deps.Authz.Authorize(ctx, identity.UserID, request.To, "", authz.Edit)
	if err != nil {
		c.writeAuthzError(w, r, request.To, err)
		return
	}
	sourceValid := c.validity(ctx, fromChat, identity.UserID, authz.View, source)
	targetValid := c.validity(ctx, request.To, identity.UserID, authz.Edit, grant)
	// The source may have changed hands during the live check of the target.
	valid := func() bool { return sourceValid() && targetValid() }
	actor := settings.Actor{UserID: identity.UserID, Public: grant.Public, Erasure: mark}
	if err := c.deps.Settings.Copy(ctx, fromChat, request.To, actor, valid); err != nil {
		c.writeError(w, r, request.To, err, nil)
		return
	}
	c.writeOK(w, http.StatusOK)
}

func (c *Console) banUser(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), slowRequestTimeout)
	defer cancel()
	chatID, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		c.writeError(w, r, 0, errBadRequest, nil)
		return
	}
	userID, err := strconv.ParseInt(r.PathValue("user_id"), 10, 64)
	if err != nil || userID <= 0 || userID > peerlist.MaxPeerID {
		c.writeError(w, r, chatID, errBadRequest, nil)
		return
	}
	identity, _ := api.IdentityFrom(ctx)
	grant, err := c.deps.Authz.Authorize(ctx, identity.UserID, chatID, "", authz.Moderate)
	if err != nil {
		c.writeAuthzError(w, r, chatID, err)
		return
	}
	outcome, err := c.deps.Moderation.Ban(ctx, chatID, grant.Chat.Type, userID,
		c.validity(ctx, chatID, identity.UserID, authz.Moderate, grant))
	if err != nil {
		c.writeError(w, r, chatID, err, nil)
		return
	}
	c.deps.API.WriteJSON(w, http.StatusOK, struct {
		Outcome moderation.Outcome `json:"outcome"`
	}{outcome})
}

// validity reports whether what Authorize saw still holds, including that the bot did not leave since.
func (c *Console) validity(ctx context.Context, chatID, userID int64, op authz.Op, grant authz.Grant) func() bool {
	return func() bool {
		current, err := c.deps.Authz.Recheck(ctx, userID, chatID, op, grant.Basis)
		return err == nil && current.Chat.MemberEpoch == grant.Chat.MemberEpoch
	}
}

func (c *Console) purgeChat(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), slowRequestTimeout)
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

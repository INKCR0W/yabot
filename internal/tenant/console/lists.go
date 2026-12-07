package console

import (
	"net/http"
	"net/url"
	"strconv"

	"github.com/INKCR0W/yabot/internal/platform/miniapp/api"
	"github.com/INKCR0W/yabot/internal/tenant/authz"
	"github.com/INKCR0W/yabot/internal/tenant/chats"
	"github.com/INKCR0W/yabot/internal/tenant/peerlist"
)

type peerListEntry struct {
	ID       int64  `json:"id"`
	Name     string `json:"name"`
	Username string `json:"username"`
	AddedAt  int64  `json:"added_at"`
}

type peerPreview struct {
	ID       int64  `json:"id"`
	Name     string `json:"name"`
	Username string `json:"username"`
}

type peerListPage struct {
	Entries []peerListEntry `json:"entries"`
	Next    *int64          `json:"next"`
}

func (c *Console) readList(kind peerlist.Kind) viewReader {
	return func(r *http.Request, chatID int64) (viewResponse, error) {
		after, err := parseListAfter(r.URL.RawQuery)
		if err != nil {
			return nil, err
		}
		entries, next, more, err := c.deps.Lists.Page(r.Context(), kind, chatID, after)
		if err != nil {
			return nil, err
		}
		lookups := make([]peerlist.NameLookup, len(entries))
		for i, entry := range entries {
			lookups[i] = peerlist.MemberLookup(chatID, entry.PeerID)
		}
		names := peerlist.LookupNames(r.Context(), c.deps.Sender, lookups)
		page := peerListPage{Entries: make([]peerListEntry, 0, len(entries))}
		for i, entry := range entries {
			page.Entries = append(page.Entries, peerListEntry{
				ID: entry.PeerID, Name: names[i].Name, Username: names[i].Username, AddedAt: entry.AddedAt.Unix(),
			})
		}
		if more {
			page.Next = &next
		}
		return func(chats.ChatSnapshot) any { return page }, nil
	}
}

func (c *Console) previewPeer(r *http.Request, chatID int64) (viewResponse, error) {
	userID, err := strconv.ParseInt(r.PathValue("user_id"), 10, 64)
	if err != nil || userID <= 0 || userID > peerlist.MaxPeerID {
		return nil, errBadRequest
	}
	found := peerlist.LookupNames(r.Context(), c.deps.Sender,
		[]peerlist.NameLookup{peerlist.MemberLookup(chatID, userID)})[0]
	switch {
	case found.Missing():
		return nil, errPeerNotFound
	case !found.Found():
		return nil, errPeerLookupFailed
	}
	preview := peerPreview{ID: userID, Name: found.Name, Username: found.Username}
	return func(chats.ChatSnapshot) any { return preview }, nil
}

func parseListAfter(rawQuery string) (int64, error) {
	query, err := url.ParseQuery(rawQuery)
	if err != nil {
		return 0, errBadRequest
	}
	if !query.Has("after") {
		return 0, nil
	}
	after, err := strconv.ParseInt(query.Get("after"), 10, 64)
	if err != nil || after <= 0 {
		return 0, errBadRequest
	}
	return after, nil
}

func (c *Console) editList(kind peerlist.Kind) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		chatID, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if err != nil {
			c.writeError(w, r, 0, errBadRequest, nil)
			return
		}
		peerID, err := strconv.ParseInt(r.PathValue("user_id"), 10, 64)
		if err != nil || peerID <= 0 || peerID > peerlist.MaxPeerID {
			c.writeError(w, r, chatID, errBadRequest, nil)
			return
		}
		ctx := r.Context()
		identity, _ := api.IdentityFrom(ctx)
		valid := c.editValidity(chatID, identity.UserID)
		if _, err := c.deps.Authz.Authorize(ctx, identity.UserID, chatID, "", authz.Edit); err != nil {
			c.writeAuthzError(w, r, chatID, err)
			return
		}
		if r.Method == http.MethodPut {
			err = c.deps.Lists.Add(ctx, kind, chatID, peerID, valid)
		} else {
			_, err = c.deps.Lists.Remove(ctx, kind, chatID, peerID, valid)
		}
		if err != nil {
			c.writeError(w, r, chatID, err, nil)
			return
		}
		c.writeOK(w, http.StatusOK)
	}
}

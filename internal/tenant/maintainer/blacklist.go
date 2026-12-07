package maintainer

import (
	"math"
	"net/http"
	"net/url"
	"strconv"

	"github.com/INKCR0W/yabot/internal/tenant/peerlist"
)

type blacklistEntry struct {
	ID       int64  `json:"id"`
	Title    string `json:"title"`
	Name     string `json:"name"`
	Username string `json:"username"`
	AddedAt  int64  `json:"added_at"`
}

type blacklistPage struct {
	Entries []blacklistEntry `json:"entries"`
	Next    *int64           `json:"next"`
}

func (m *Maintainer) readBlacklist(w http.ResponseWriter, r *http.Request) {
	after, ok := parseAfter(r.URL.RawQuery)
	if !ok {
		m.badRequest(w, r)
		return
	}
	entries, next, more, err := m.deps.Lists.Page(r.Context(), peerlist.Blacklist, peerlist.Global, after)
	if err != nil {
		m.storeFailure(w, r, err)
		return
	}
	var lookups []peerlist.NameLookup
	for _, entry := range entries {
		if entry.PeerID > 0 {
			lookups = append(lookups, chatLookup(entry.PeerID))
		}
	}
	names := peerlist.LookupNames(r.Context(), m.deps.Sender, lookups)
	page := blacklistPage{Entries: make([]blacklistEntry, 0, len(entries))}
	for _, entry := range entries {
		item := blacklistEntry{ID: entry.PeerID, Title: m.chatTitle(entry.PeerID), AddedAt: entry.AddedAt.Unix()}
		if entry.PeerID > 0 {
			item.Name, item.Username = names[0].Name, names[0].Username
			names = names[1:]
		}
		page.Entries = append(page.Entries, item)
	}
	if more {
		page.Next = &next
	}
	m.deps.API.WriteJSON(w, http.StatusOK, page)
}

func parseAfter(rawQuery string) (int64, bool) {
	query, err := url.ParseQuery(rawQuery)
	if err != nil {
		return 0, false
	}
	if !query.Has("after") {
		return math.MinInt64, true
	}
	after, err := strconv.ParseInt(query.Get("after"), 10, 64)
	return after, err == nil && after != 0
}

func (m *Maintainer) editBlacklist(w http.ResponseWriter, r *http.Request) {
	id, ok := parseID(r.PathValue("id"))
	if !ok {
		m.badRequest(w, r)
		return
	}
	ctx := r.Context()
	var err error
	if r.Method == http.MethodPut {
		err = m.deps.Lists.Add(ctx, peerlist.Blacklist, peerlist.Global, id, nil)
		if err == nil && id < 0 {
			m.deps.Chats.Evict(id)
		}
	} else {
		_, err = m.deps.Lists.Remove(ctx, peerlist.Blacklist, peerlist.Global, id, nil)
	}
	if err != nil {
		m.storeFailure(w, r, err)
		return
	}
	m.deps.API.WriteJSON(w, http.StatusOK, struct {
		OK bool `json:"ok"`
	}{OK: true})
}

func parseID(value string) (int64, bool) {
	id, err := strconv.ParseInt(value, 10, 64)
	return id, err == nil && id != 0 && id >= -peerlist.MaxPeerID && id <= peerlist.MaxPeerID
}

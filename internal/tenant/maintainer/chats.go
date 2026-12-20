package maintainer

import (
	"log/slog"
	"net/http"

	"github.com/go-telegram/bot/models"

	"github.com/INKCR0W/yabot/internal/platform/miniapp/api"
	"github.com/INKCR0W/yabot/internal/tenant/chats"
)

type chatEntry struct {
	ID            int64           `json:"id"`
	Title         string          `json:"title"`
	Type          models.ChatType `json:"type"`
	State         chats.ChatState `json:"state"`
	GuardAssigned bool            `json:"guard_assigned"`
	OwnerKnown    bool            `json:"owner_known"`
}

func (m *Maintainer) listChats(w http.ResponseWriter, r *http.Request) {
	refs := m.deps.Chats.Present()
	entries := make([]chatEntry, 0, len(refs))
	for _, ref := range refs {
		entries = append(entries, chatEntry{
			ID: ref.ID, Title: ref.Title, Type: ref.Type, State: ref.State,
			GuardAssigned: ref.GuardAssigned, OwnerKnown: ref.OwnerID != 0,
		})
	}
	m.deps.API.WriteJSON(w, http.StatusOK, struct {
		Chats []chatEntry `json:"chats"`
	}{Chats: entries})
}

func (m *Maintainer) readSettings(w http.ResponseWriter, r *http.Request) {
	id, ok := parseID(r.PathValue("id"))
	if !ok {
		m.badRequest(w, r)
		return
	}
	chat, ok := m.deps.Chats.State(id)
	if !ok || chat.Type == models.ChatTypeChannel || chat.State == chats.Removed || chat.State == chats.NoRecord {
		m.fail(w, r, http.StatusNotFound, api.CodeNotFound, slog.LevelInfo)
		return
	}
	m.deps.API.WriteJSON(w, http.StatusOK, m.deps.Settings.Render(id, api.RequestLanguage(r)))
}

func (m *Maintainer) chatTitle(id int64) string {
	if chat, ok := m.deps.Chats.State(id); ok {
		return chat.Title
	}
	return ""
}

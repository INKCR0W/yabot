package maintainer

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strings"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"

	"github.com/INKCR0W/yabot/internal/platform/miniapp/api"
	"github.com/INKCR0W/yabot/internal/tenant/peerlist"
)

type peerPreview struct {
	ID       int64  `json:"id"`
	Name     string `json:"name"`
	Username string `json:"username"`
	Type     string `json:"type"`
}

// chatLookup is for blacklisted users, whose private chat ID equals the user ID.
func chatLookup(userID int64) peerlist.NameLookup {
	return peerlist.NameLookup{ChatID: userID, Method: "getChat", Fetch: func(ctx context.Context, b *bot.Bot) (peerlist.PeerName, error) {
		chat, err := fetchChat(ctx, b, userID)
		if err != nil {
			return peerlist.PeerName{}, err
		}
		return peerlist.ChatName(chat), nil
	}}
}

func fetchChat(ctx context.Context, b *bot.Bot, target any) (*models.ChatFullInfo, error) {
	chat, err := b.GetChat(ctx, &bot.GetChatParams{ChatID: target})
	if err != nil {
		return nil, err
	}
	if chat == nil || chat.ID == 0 {
		return nil, errors.New("getChat returned no chat ID")
	}
	return chat, nil
}

func (m *Maintainer) previewPeer(w http.ResponseWriter, r *http.Request) {
	ref := r.PathValue("ref")
	var target any
	if strings.HasPrefix(ref, "@") && len(ref) > 1 {
		target = ref
	} else if id, ok := parseID(ref); ok {
		target = id
	} else {
		m.badRequest(w, r)
		return
	}
	requestChatID, _ := target.(int64)
	var chat *models.ChatFullInfo
	found := peerlist.PreviewName(r.Context(), m.deps.Sender, peerlist.NameLookup{
		ChatID: requestChatID, Method: "getChat",
		Fetch: func(ctx context.Context, b *bot.Bot) (peerlist.PeerName, error) {
			var err error
			if chat, err = fetchChat(ctx, b, target); err != nil {
				return peerlist.PeerName{}, err
			}
			return peerlist.ChatName(chat), nil
		},
	})
	switch {
	case found.Missing():
		m.fail(w, r, http.StatusNotFound, api.CodeNotFound, slog.LevelInfo)
		return
	case !found.Found():
		m.fail(w, r, http.StatusServiceUnavailable, api.CodeBusy, slog.LevelInfo,
			"method", "getChat", "reason", found.Result.Outcome.Class.String())
		return
	}
	m.deps.API.WriteJSON(w, http.StatusOK, peerPreview{
		ID: chat.ID, Name: found.Name, Username: found.Username, Type: peerType(chat.Type),
	})
}

func peerType(chatType models.ChatType) string {
	switch chatType {
	case models.ChatTypePrivate:
		return "user"
	case models.ChatTypeChannel:
		return "channel"
	default:
		return "group"
	}
}

type peerName struct {
	ID       int64  `json:"id"`
	Name     string `json:"name"`
	Username string `json:"username"`
}

// readNames looks up only users on the global blacklist, so the endpoint cannot be used to read the name of an
// arbitrary user. Other IDs get empty names.
func (m *Maintainer) readNames(w http.ResponseWriter, r *http.Request) {
	ids, ok := peerlist.ParseNameIDs(r.URL.RawQuery)
	if !ok {
		m.badRequest(w, r)
		return
	}
	var known []int64
	var lookups []peerlist.NameLookup
	for _, id := range ids {
		if m.deps.Lists.Listed(peerlist.Blacklist, peerlist.Global, id) {
			known = append(known, id)
			lookups = append(lookups, chatLookup(id))
		}
	}
	found := peerlist.LookupNames(r.Context(), m.deps.Sender, lookups)
	names := make([]peerName, len(ids))
	for i, id := range ids {
		names[i] = peerName{ID: id}
		if at := slices.Index(known, id); at >= 0 {
			names[i].Name, names[i].Username = found[at].Name, found[at].Username
		}
	}
	m.deps.API.WriteJSON(w, http.StatusOK, struct {
		Names []peerName `json:"names"`
	}{names})
}

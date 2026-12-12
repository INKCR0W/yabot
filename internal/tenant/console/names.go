package console

import (
	"net/http"

	"github.com/INKCR0W/yabot/internal/tenant/chats"
	"github.com/INKCR0W/yabot/internal/tenant/peerlist"
)

// readNames looks up only users that appear on this chat's lists or in its applications, so the endpoint cannot
// be used to read the name of an arbitrary user. Other IDs get empty names.
func (c *Console) readNames(r *http.Request, chatID int64) (viewResponse, error) {
	ids, ok := peerlist.ParseNameIDs(r.URL.RawQuery)
	if !ok {
		return nil, errBadRequest
	}
	var known, unlisted []int64
	for _, id := range ids {
		if c.deps.Lists.Listed(peerlist.Blacklist, chatID, id) || c.deps.Lists.Listed(peerlist.Operators, chatID, id) {
			known = append(known, id)
		} else {
			unlisted = append(unlisted, id)
		}
	}
	if len(unlisted) > 0 {
		applicants, err := c.deps.Applications.Applicants(r.Context(), chatID, unlisted)
		if err != nil {
			return nil, err
		}
		known = append(known, applicants...)
	}
	lookups := make([]peerlist.NameLookup, len(known))
	for i, id := range known {
		lookups[i] = peerlist.MemberLookup(chatID, id)
	}
	found := peerlist.LookupNames(r.Context(), c.deps.Sender, lookups)
	names := peerlist.OrderedNames(ids, known, found)
	return func(chats.ChatSnapshot) any {
		return struct {
			Names []peerlist.NamedPeer `json:"names"`
		}{names}
	}, nil
}

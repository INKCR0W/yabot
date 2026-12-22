package console

import (
	"net/http"
	"slices"

	"github.com/INKCR0W/yabot/internal/platform/telegram"
	"github.com/INKCR0W/yabot/internal/tenant/authz"
	"github.com/INKCR0W/yabot/internal/tenant/peerlist"
)

// readNames looks up only users that appear on this chat's lists or in its applications, so the endpoint cannot
// be used to read the name of an arbitrary user. Other IDs get empty names.
func (c *Console) readNames(r *http.Request, chatID int64, grant authz.Grant) (viewResponse, error) {
	ids, ok := peerlist.ParseNameIDs(r.URL.RawQuery)
	if !ok {
		return nil, errBadRequest
	}
	kinds := []peerlist.Kind{peerlist.Blacklist}
	if !grant.Manager() { // An answer would tell a manager who is on the allowlists.
		kinds = append(kinds, peerlist.Operators, peerlist.Managers)
	}
	var known, unlisted []int64
	for _, id := range ids {
		if slices.ContainsFunc(kinds, func(kind peerlist.Kind) bool { return c.deps.Lists.Listed(kind, chatID, id) }) {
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
	c.reportMigration(chatID, found)
	names := peerlist.OrderedNames(ids, known, found)
	return func(authz.Grant) any {
		return struct {
			Names []peerlist.NamedPeer `json:"names"`
		}{names}
	}, nil
}

func (c *Console) reportMigration(chatID int64, results []peerlist.NameResult) {
	for _, r := range results {
		if r.Result.Dropped == 0 && r.Result.Outcome.Class == telegram.Migrated {
			c.deps.Chats.ReportMigrated(chatID, r.Result.Outcome.MigrateTo)
			return
		}
	}
}

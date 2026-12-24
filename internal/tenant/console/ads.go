package console

import (
	"net/http"
	"net/url"
	"strconv"

	"github.com/INKCR0W/yabot/internal/tenant/authz"
	"github.com/INKCR0W/yabot/internal/tenant/contract"
	"github.com/INKCR0W/yabot/internal/tenant/peerlist"
)

const adPageSize = 50

type adEntry struct {
	ID        int64  `json:"id"`
	UserID    int64  `json:"user_id"`
	Name      string `json:"name,omitempty"`
	Username  string `json:"username,omitempty"`
	Text      string `json:"text"`
	Kind      string `json:"kind"`
	Source    string `json:"source"`
	Message   string `json:"message"`
	Member    string `json:"member"`
	Dismissed bool   `json:"dismissed"`
	SentAt    int64  `json:"sent_at"`
}

type adPage struct {
	Entries       []adEntry `json:"entries"`
	Next          string    `json:"next"`
	RetentionDays int       `json:"retention_days"`
}

type adDetail struct {
	Record      adEntry      `json:"record"`
	Blacklisted bool         `json:"blacklisted"`
	Profile     *userProfile `json:"profile"`
}

func (c *Console) readAds(r *http.Request, chatID int64, _ authz.Grant) (viewResponse, error) {
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return nil, errBadRequest
	}
	kind, search := query.Get("kind"), query.Get("search")
	switch kind {
	case "", "ad", "adult", "unsure":
	default:
		return nil, errBadRequest
	}
	if !validSearch(search) {
		return nil, errBadRequest
	}
	records, next, err := c.deps.Ads.AdRecords(r.Context(), chatID, contract.AdQuery{
		Kind: kind, Search: search, Before: query.Get("before"), Limit: adPageSize,
	})
	if err != nil {
		return nil, err
	}
	page := adPage{Entries: make([]adEntry, len(records)), Next: next, RetentionDays: contract.AdRetentionDays}
	for i, record := range records {
		page.Entries[i] = toAdEntry(record)
	}
	return func(authz.Grant) any { return page }, nil
}

// readAd shows the profile only of someone with a record in this chat, like readApplicant.
func (c *Console) readAd(r *http.Request, chatID int64, _ authz.Grant) (viewResponse, error) {
	id, err := strconv.ParseInt(r.PathValue("ad_id"), 10, 64)
	if err != nil {
		return nil, errBadRequest
	}
	record, found, err := c.deps.Ads.AdRecord(r.Context(), chatID, id)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, errPeerNotFound
	}
	member, info, memberResult := lookupUser(r.Context(), c.deps.Sender, chatID, record.UserID)
	c.reportMigration(chatID, []peerlist.NameResult{{Result: memberResult}})
	detail := adDetail{Record: toAdEntry(record), Profile: buildProfile(member, info),
		Blacklisted: c.deps.Lists.Listed(peerlist.Blacklist, chatID, record.UserID)}
	return func(authz.Grant) any { return detail }, nil
}

func toAdEntry(r contract.AdRecord) adEntry {
	return adEntry{
		ID: r.ID, UserID: r.UserID, Name: r.Name, Username: r.Username, Text: r.Text, Kind: r.Kind, Source: r.Source,
		Message: r.Message, Member: r.Member, Dismissed: r.IsDismissed, SentAt: r.SentAt.UnixMilli(),
	}
}

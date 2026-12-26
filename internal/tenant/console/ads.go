package console

import (
	"context"
	"net/http"
	"net/url"
	"strconv"

	"github.com/a0love/yabot/internal/platform/miniapp/api"
	"github.com/a0love/yabot/internal/tenant/authz"
	"github.com/a0love/yabot/internal/tenant/contract"
	"github.com/a0love/yabot/internal/tenant/peerlist"
)

const adPageSize = 50

type adEntry struct {
	ID        int64  `json:"id"`
	UserID    int64  `json:"user_id"`
	Name      string `json:"name,omitempty"`
	Username  string `json:"username,omitempty"`
	Content   string `json:"content"`
	Text      string `json:"text"`
	Kind      string `json:"kind"`
	Part      string `json:"part"`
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
	Record adEntry `json:"record"`
	// Handler is the last person who chose an action, if anyone did.
	Handler *adHandler `json:"handler"`
	// Others are further records of the same sender, the newest first.
	Others      []adEntry    `json:"others"`
	Blacklisted bool         `json:"blacklisted"`
	Profile     *userProfile `json:"profile"`
}

// adHandler has no name if it could not be looked up.
type adHandler struct {
	ID   int64  `json:"id"`
	Name string `json:"name,omitempty"`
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
		return nil, contract.ErrNoAdRecord
	}
	records, err := c.deps.Ads.AdsFrom(r.Context(), chatID, record.UserID)
	if err != nil {
		return nil, err
	}
	detail := adDetail{Record: toAdEntry(record), Others: []adEntry{}}
	for _, other := range records {
		if other.ID != id {
			detail.Others = append(detail.Others, toAdEntry(other))
		}
	}
	handler := make(chan *adHandler, 1)
	go func() { handler <- c.adHandler(r.Context(), chatID, record.HandledBy) }()
	member, info, memberResult := lookupUser(r.Context(), c.deps.Sender, chatID, record.UserID)
	c.reportMigration(chatID, []peerlist.NameResult{{Result: memberResult}})
	detail.Handler, detail.Profile = <-handler, buildProfile(member, info)
	detail.Blacklisted = c.deps.Lists.Listed(peerlist.Blacklist, chatID, record.UserID)
	return func(authz.Grant) any { return detail }, nil
}

func (c *Console) adHandler(ctx context.Context, chatID, userID int64) *adHandler {
	if userID == 0 {
		return nil
	}
	found := peerlist.PreviewName(ctx, c.deps.Sender, peerlist.MemberLookup(chatID, userID))
	c.reportMigration(chatID, []peerlist.NameResult{found})
	return &adHandler{ID: userID, Name: found.Name}
}

func (c *Console) handleAd(action contract.AdAction) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// Closing the page must not stop this halfway: the record would say that a request already sent has failed.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), slowRequestTimeout)
		defer cancel()
		chatID, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if err != nil {
			c.writeError(w, r, 0, errBadRequest, nil)
			return
		}
		id, err := strconv.ParseInt(r.PathValue("ad_id"), 10, 64)
		if err != nil {
			c.writeError(w, r, chatID, errBadRequest, nil)
			return
		}
		identity, _ := api.IdentityFrom(ctx)
		mark := c.deps.Erasure.Mark()
		grant, err := c.deps.Authz.Authorize(ctx, identity.UserID, chatID, "", authz.Moderate)
		if err != nil {
			c.writeAuthzError(w, r, chatID, err)
			return
		}
		handler := func() int64 {
			if c.deps.Erasure.Clean(identity.UserID, mark) {
				return identity.UserID
			}
			return 0
		}
		record, outcome, err := c.deps.Ads.HandleAd(ctx, chatID, id, action,
			c.validity(ctx, chatID, identity.UserID, authz.Moderate, grant), handler)
		if err != nil {
			c.writeError(w, r, chatID, err, nil)
			return
		}
		c.deps.API.WriteJSON(w, http.StatusOK, struct {
			Record  adEntry `json:"record"`
			Outcome string  `json:"outcome,omitempty"`
		}{toAdEntry(record), outcome})
	}
}

func toAdEntry(r contract.AdRecord) adEntry {
	return adEntry{
		ID: r.ID, UserID: r.UserID, Name: r.Name, Username: r.Username, Content: r.Content, Text: r.Text, Kind: r.Kind,
		Part: r.Part, Source: r.Source, Message: r.Message, Member: r.Member, Dismissed: r.IsDismissed, SentAt: r.SentAt.UnixMilli(),
	}
}

package console

import (
	"net/http"
	"net/url"
	"unicode/utf8"

	"github.com/INKCR0W/yabot/internal/tenant/authz"
	"github.com/INKCR0W/yabot/internal/tenant/contract"
)

const (
	applicationPageSize = 50
	// maxSearchRunes covers the longest full name.
	maxSearchRunes = 129
)

type applicationEntry struct {
	ID          int64  `json:"id"`
	Name        string `json:"name,omitempty"`
	Username    string `json:"username,omitempty"`
	Status      string `json:"status"`
	Reason      string `json:"reason"`
	RequestedAt int64  `json:"requested_at"`
	Mode        string `json:"mode"`
	ClientError string `json:"client_error,omitempty"`
}

type applicationPage struct {
	Entries       []applicationEntry `json:"entries"`
	Next          string             `json:"next"`
	RetentionDays int                `json:"retention_days"`
}

func (c *Console) readApplications(r *http.Request, chatID int64, _ authz.Grant) (viewResponse, error) {
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return nil, errBadRequest
	}
	filter := contract.ApplicationFilter(query.Get("status"))
	switch filter {
	case "", contract.ApprovedApplications, contract.DeclinedApplications, contract.MissedApplications, contract.OtherApplications:
	default:
		return nil, errBadRequest
	}
	search := query.Get("search")
	if !validSearch(search) {
		return nil, errBadRequest
	}
	entries, next, err := c.deps.Applications.Applications(r.Context(), chatID, contract.ApplicationQuery{
		Filter: filter, Search: search, Before: query.Get("before"), Limit: applicationPageSize,
	})
	if err != nil {
		return nil, err
	}
	page := applicationPage{Entries: make([]applicationEntry, 0, len(entries)), Next: next,
		RetentionDays: c.deps.Applications.RetentionDays(chatID)}
	for _, entry := range entries {
		page.Entries = append(page.Entries, toApplicationEntry(entry))
	}
	return func(authz.Grant) any { return page }, nil
}

func validSearch(search string) bool {
	return utf8.ValidString(search) && utf8.RuneCountInString(search) <= maxSearchRunes
}

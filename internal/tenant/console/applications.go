package console

import (
	"net/http"
	"net/url"

	"github.com/INKCR0W/yabot/internal/tenant/chats"
)

const applicationPageSize = 50

type applicationEntry struct {
	ID          int64  `json:"id"`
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

func (c *Console) readApplications(r *http.Request, chatID int64) (viewResponse, error) {
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return nil, errBadRequest
	}
	entries, next, err := c.deps.Applications.Applications(r.Context(), chatID, query.Get("before"), applicationPageSize)
	if err != nil {
		return nil, err
	}
	page := applicationPage{Entries: make([]applicationEntry, 0, len(entries)), Next: next,
		RetentionDays: c.deps.Applications.RetentionDays(chatID)}
	for _, entry := range entries {
		page.Entries = append(page.Entries, applicationEntry{
			ID: entry.UserID, Status: entry.Status, Reason: entry.Reason, RequestedAt: entry.RequestedAt.UnixMilli(), Mode: entry.Mode,
			ClientError: entry.ClientError,
		})
	}
	return func(chats.ChatSnapshot) any { return page }, nil
}

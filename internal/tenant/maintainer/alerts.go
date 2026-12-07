package maintainer

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/INKCR0W/yabot/internal/platform/miniapp/api"
	"github.com/INKCR0W/yabot/internal/platform/store"
)

const settingsSchema = `CREATE TABLE maintainer_settings (
    id INTEGER PRIMARY KEY CHECK (id = 1),
    alert_maintainers INTEGER NOT NULL,
    status_channel_id INTEGER
);`

func Migrations() []store.Migration {
	return []store.Migration{{Component: "maintainer", Version: 1, SQL: settingsSchema}}
}

type alertSettings struct {
	maintainers bool
	channelID   int64
}

type alertsResponse struct {
	Maintainers   bool           `json:"maintainers"`
	StatusChannel *statusChannel `json:"status_channel"`
}

type statusChannel struct {
	ID    int64  `json:"id"`
	Title string `json:"title"`
}

// Start loads settings from the migrated store and starts alert delivery. Call it once, before the API
// starts serving requests.
func (m *Maintainer) Start(ctx context.Context) error {
	var config alertSettings
	var channelID sql.NullInt64
	err := m.deps.Store.Read().QueryRowContext(ctx, `
		SELECT alert_maintainers, status_channel_id FROM maintainer_settings WHERE id = 1
	`).Scan(&config.maintainers, &channelID)
	switch {
	case err == nil:
		config.channelID = channelID.Int64
	case errors.Is(err, sql.ErrNoRows):
		config.maintainers = true
	default:
		return fmt.Errorf("load maintainer settings: %w", err)
	}
	m.alerts.Store(&config)
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.stopping() {
		m.running = true
		go m.runAlerts()
	}
	return nil
}

func (m *Maintainer) readAlerts(w http.ResponseWriter, r *http.Request) {
	m.respondAlerts(w, *m.alerts.Load())
}

func (m *Maintainer) writeAlerts(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Maintainers   *bool   `json:"maintainers"`
		StatusChannel *string `json:"status_channel"`
	}
	if err := api.DecodeJSON(r, &input); err != nil || input.Maintainers == nil || input.StatusChannel == nil {
		m.badRequest(w, r)
		return
	}
	config := alertSettings{maintainers: *input.Maintainers}
	if value := *input.StatusChannel; value != "" {
		var target any
		if strings.HasPrefix(value, "@") && len(value) > 1 {
			target = value
		} else if id, ok := parseID(value); ok {
			target = id
		} else {
			m.badRequest(w, r)
			return
		}
		id, ok := m.verifyChannel(w, r, target)
		if !ok {
			return
		}
		config.channelID = id
	}
	if err := m.saveAlerts(r.Context(), config); err != nil {
		m.storeFailure(w, r, err)
		return
	}
	m.respondAlerts(w, config)
}

func (m *Maintainer) saveAlerts(ctx context.Context, config alertSettings) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	channelID := sql.NullInt64{Int64: config.channelID, Valid: config.channelID != 0}
	done := make(chan error, 1)
	if err := m.deps.Store.Write(func(tx *sql.Tx) error {
		_, err := tx.Exec(`
			INSERT INTO maintainer_settings (id, alert_maintainers, status_channel_id)
			VALUES (1, ?, ?)
			ON CONFLICT(id) DO UPDATE SET
				alert_maintainers = excluded.alert_maintainers,
				status_channel_id = excluded.status_channel_id
		`, config.maintainers, channelID)
		return err
	}, func(err error) {
		if err == nil {
			m.alerts.Store(&config)
		}
		done <- err
	}); err != nil {
		return err
	}
	return <-done
}

func (m *Maintainer) respondAlerts(w http.ResponseWriter, config alertSettings) {
	response := alertsResponse{Maintainers: config.maintainers}
	if config.channelID != 0 {
		response.StatusChannel = &statusChannel{ID: config.channelID, Title: m.chatTitle(config.channelID)}
	}
	m.deps.API.WriteJSON(w, http.StatusOK, response)
}

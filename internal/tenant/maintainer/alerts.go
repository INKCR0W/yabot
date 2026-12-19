package maintainer

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"

	"github.com/INKCR0W/yabot/internal/platform/miniapp/api"
	"github.com/INKCR0W/yabot/internal/platform/release"
	"github.com/INKCR0W/yabot/internal/platform/store"
)

const settingsSchema = `CREATE TABLE maintainer_settings (
    id INTEGER PRIMARY KEY CHECK (id = 1),
    alert_maintainers INTEGER NOT NULL,
    status_channel_id INTEGER
);`

const updateChannelSQL = `ALTER TABLE maintainer_settings ADD COLUMN update_channel TEXT NOT NULL DEFAULT '';`

const autoUpdateSQL = `ALTER TABLE maintainer_settings ADD COLUMN auto_update INTEGER NOT NULL DEFAULT 0;`

func Migrations() []store.Migration {
	return []store.Migration{
		{Component: "maintainer", Version: 1, SQL: settingsSchema},
		{Component: "maintainer", Version: 2, SQL: updateChannelSQL},
		{Component: "maintainer", Version: 3, SQL: autoUpdateSQL},
	}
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

// Start loads settings from the migrated store and starts alert and notice delivery. Call it once, before
// the API starts serving requests. Canceling ctx also cancels an update.
func (m *Maintainer) Start(ctx context.Context) error {
	var config alertSettings
	var channelID sql.NullInt64
	var updates updateSettings
	err := m.deps.Store.Read().QueryRowContext(ctx, `
		SELECT alert_maintainers, status_channel_id, update_channel, auto_update FROM maintainer_settings WHERE id = 1
	`).Scan(&config.maintainers, &channelID, &updates.channel, &updates.isAutomatic)
	switch {
	case err == nil:
		config.channelID = channelID.Int64
	case errors.Is(err, sql.ErrNoRows):
		config.maintainers = true
	default:
		return fmt.Errorf("load maintainer settings: %w", err)
	}
	if updates.channel == "" {
		updates.channel = release.ChannelOf(m.deps.Version)
	}
	m.alerts.Store(&config)
	m.updateSettings.Store(&updates)
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.stopping() {
		m.running, m.service = true, ctx
		go m.runAlerts()
		go m.runNotices()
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
		target, ok := parseTarget(value)
		if !ok {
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
	channelID := sql.NullInt64{Int64: config.channelID, Valid: config.channelID != 0}
	return m.saveSettings(ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec(`
			INSERT INTO maintainer_settings (id, alert_maintainers, status_channel_id)
			VALUES (1, ?, ?)
			ON CONFLICT(id) DO UPDATE SET
				alert_maintainers = excluded.alert_maintainers,
				status_channel_id = excluded.status_channel_id
		`, config.maintainers, channelID)
		return err
	}, func() { m.alerts.Store(&config) })
}

// saveSettings calls apply after op has been committed, in commit order.
func (m *Maintainer) saveSettings(ctx context.Context, op store.Op, apply func()) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	done := make(chan error, 1)
	if err := m.deps.Store.Write(op, func(err error) {
		if err == nil {
			apply()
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

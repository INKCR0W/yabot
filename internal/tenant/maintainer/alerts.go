package maintainer

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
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

var errAlertsChanged = errors.New("maintainer: alert settings have changed")

func (s alertSettings) etag() string { return fmt.Sprintf(`"%t:%d"`, s.maintainers, s.channelID) }

type alertsResponse struct {
	ETag          string         `json:"etag"`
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
	config, updates, err := readSettings(m.deps.Store.Read().QueryRowContext(ctx, selectSettings))
	if err != nil {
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

const selectSettings = `SELECT alert_maintainers, status_channel_id, update_channel, auto_update FROM maintainer_settings WHERE id = 1`

// readSettings returns the defaults if nothing has been saved.
func readSettings(row *sql.Row) (alertSettings, updateSettings, error) {
	var alerts alertSettings
	var channelID sql.NullInt64
	var updates updateSettings
	err := row.Scan(&alerts.maintainers, &channelID, &updates.channel, &updates.isAutomatic)
	if errors.Is(err, sql.ErrNoRows) {
		return alertSettings{maintainers: true}, updateSettings{}, nil
	}
	alerts.channelID = channelID.Int64
	return alerts, updates, err
}

func (m *Maintainer) readAlerts(w http.ResponseWriter, r *http.Request) {
	m.respondAlerts(w, *m.alerts.Load())
}

func (m *Maintainer) writeAlerts(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Maintainers   *bool   `json:"maintainers"`
		StatusChannel *string `json:"status_channel"`
	}
	ifMatch := r.Header.Get("If-Match")
	if err := api.DecodeJSON(r, &input); err != nil || ifMatch == "" || input.Maintainers == nil || input.StatusChannel == nil {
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
	switch err := m.saveAlerts(r.Context(), config, ifMatch); {
	case errors.Is(err, errAlertsChanged):
		m.fail(w, r, http.StatusConflict, api.CodeConflict, slog.LevelInfo)
		return
	case err != nil:
		m.storeFailure(w, r, err)
		return
	}
	m.respondAlerts(w, config)
}

// saveAlerts compares ifMatch with the stored settings, because an earlier write may not have reached m.alerts yet.
func (m *Maintainer) saveAlerts(ctx context.Context, config alertSettings, ifMatch string) error {
	channelID := sql.NullInt64{Int64: config.channelID, Valid: config.channelID != 0}
	return m.saveSettings(ctx, func(tx *sql.Tx) error {
		current, _, err := readSettings(tx.QueryRow(selectSettings))
		if err != nil {
			return err
		}
		if current.etag() != ifMatch {
			return errAlertsChanged
		}
		_, err = tx.Exec(`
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
	response := alertsResponse{ETag: config.etag(), Maintainers: config.maintainers}
	if config.channelID != 0 {
		response.StatusChannel = &statusChannel{ID: config.channelID, Title: m.chatTitle(config.channelID)}
	}
	m.deps.API.WriteJSON(w, http.StatusOK, response)
}

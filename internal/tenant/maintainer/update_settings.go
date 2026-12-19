package maintainer

import (
	"database/sql"
	"net/http"

	"github.com/INKCR0W/yabot/internal/platform/miniapp/api"
	"github.com/INKCR0W/yabot/internal/platform/release"
)

type updateSettings struct {
	channel     release.Channel
	isAutomatic bool
}

type updatesResponse struct {
	Version     string          `json:"version"`
	Channel     release.Channel `json:"channel"`
	IsAutomatic bool            `json:"automatic"`
	IsEnabled   bool            `json:"enabled"`
}

// updateInput changes only the settings that are present.
type updateInput struct {
	Channel     *release.Channel `json:"channel"`
	IsAutomatic *bool            `json:"automatic"`
}

func (in updateInput) isValid() bool {
	if in.Channel == nil {
		return in.IsAutomatic != nil
	}
	return *in.Channel == release.Stable || *in.Channel == release.Edge
}

// UpdateChannel returns the channel to look for updates on. Call it only after Start. It is safe for concurrent use.
func (m *Maintainer) UpdateChannel() release.Channel { return m.updateSettings.Load().channel }

func (m *Maintainer) readUpdates(w http.ResponseWriter, r *http.Request) {
	m.respondUpdates(w)
}

func (m *Maintainer) writeUpdates(w http.ResponseWriter, r *http.Request) {
	var input updateInput
	if err := api.DecodeJSON(r, &input); err != nil || m.deps.Updates == nil || !input.isValid() {
		m.badRequest(w, r)
		return
	}
	err := m.saveSettings(r.Context(), func(tx *sql.Tx) error {
		// A new row gets the default alert settings, like Start without a row.
		_, err := tx.Exec(`
			INSERT INTO maintainer_settings (id, alert_maintainers, update_channel, auto_update)
			VALUES (1, 1, COALESCE(?1, ''), COALESCE(?2, 0))
			ON CONFLICT(id) DO UPDATE SET
				update_channel = COALESCE(?1, update_channel),
				auto_update = COALESCE(?2, auto_update)
		`, input.Channel, input.IsAutomatic)
		return err
	}, func() { m.applyUpdateSettings(input) })
	if err != nil {
		m.storeFailure(w, r, err)
		return
	}
	m.respondUpdates(w)
}

// applyUpdateSettings must not run concurrently with itself.
func (m *Maintainer) applyUpdateSettings(input updateInput) {
	previous := *m.updateSettings.Load()
	next := previous
	if input.Channel != nil {
		next.channel = *input.Channel
	}
	if input.IsAutomatic != nil {
		next.isAutomatic = *input.IsAutomatic
	}
	m.updateSettings.Store(&next)
	if next.channel != previous.channel || next.isAutomatic && !previous.isAutomatic {
		m.deps.Updates.CheckNow()
	}
}

func (m *Maintainer) respondUpdates(w http.ResponseWriter) {
	settings := m.updateSettings.Load()
	m.deps.API.WriteJSON(w, http.StatusOK, updatesResponse{
		Version: m.deps.Version, Channel: settings.channel, IsAutomatic: settings.isAutomatic, IsEnabled: m.deps.Updates != nil,
	})
}

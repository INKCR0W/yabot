package maintainer

import (
	"context"
	"database/sql"
	"net/http"

	"github.com/INKCR0W/yabot/internal/platform/miniapp/api"
	"github.com/INKCR0W/yabot/internal/platform/release"
)

type updatesResponse struct {
	Version   string          `json:"version"`
	Channel   release.Channel `json:"channel"`
	IsEnabled bool            `json:"enabled"`
}

// UpdateChannel returns the channel to look for updates on. Call it only after Start. It is safe for concurrent use.
func (m *Maintainer) UpdateChannel() release.Channel { return *m.updateChannel.Load() }

func (m *Maintainer) readUpdates(w http.ResponseWriter, r *http.Request) {
	m.respondUpdates(w, m.UpdateChannel())
}

func (m *Maintainer) writeUpdates(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Channel release.Channel `json:"channel"`
	}
	if err := api.DecodeJSON(r, &input); err != nil || m.deps.Updates == nil ||
		input.Channel != release.Stable && input.Channel != release.Edge {
		m.badRequest(w, r)
		return
	}
	if err := m.saveUpdateChannel(r.Context(), input.Channel); err != nil {
		m.storeFailure(w, r, err)
		return
	}
	m.respondUpdates(w, input.Channel)
}

func (m *Maintainer) saveUpdateChannel(ctx context.Context, channel release.Channel) error {
	return m.saveSettings(ctx, func(tx *sql.Tx) error {
		// A new row gets the default alert settings, like Start without a row.
		_, err := tx.Exec(`
			INSERT INTO maintainer_settings (id, alert_maintainers, update_channel)
			VALUES (1, 1, ?)
			ON CONFLICT(id) DO UPDATE SET update_channel = excluded.update_channel
		`, channel)
		return err
	}, func() {
		if previous := m.updateChannel.Swap(&channel); *previous != channel {
			m.deps.Updates.CheckNow()
		}
	})
}

func (m *Maintainer) respondUpdates(w http.ResponseWriter, channel release.Channel) {
	m.deps.API.WriteJSON(w, http.StatusOK, updatesResponse{
		Version: m.deps.Version, Channel: channel, IsEnabled: m.deps.Updates != nil,
	})
}

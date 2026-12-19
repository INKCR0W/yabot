package maintainer_test

import (
	"fmt"
	"slices"
	"testing"

	"github.com/INKCR0W/yabot/internal/platform/store"
)

func TestUpdateChannelDefaultsToRunningVersion(t *testing.T) {
	for _, tc := range []struct{ version, want string }{
		{"v1.0.3", "stable"}, {"v1.0.4-edge.2", "edge"},
	} {
		t.Run(tc.version, func(t *testing.T) {
			f := newUpdateFixture(t)
			f.deps.Version = tc.version
			// Settings without a chosen channel must not count as a choice.
			for _, prepare := range []func(){func() {}, func() { storeAlertSettings(t, f.fixture, false, 0) }} {
				prepare()
				f.component = nil
				assertJSON(t, f.request(t, "GET", updatesPath, "", maintainerID), 200, updatesBody(tc.version, tc.want, true))
			}
			// A chosen channel survives a restart even when it is not the default of the running version.
			for _, channel := range []string{"stable", "edge"} {
				requireStatus(t, f.request(t, "PUT", updatesPath, fmt.Sprintf(`{"channel":%q}`, channel), maintainerID), 200)
				f.component = nil
				assertJSON(t, f.request(t, "GET", updatesPath, "", maintainerID), 200, updatesBody(tc.version, channel, true))
			}
		})
	}
}

func TestUpdateChannelIsIndependentOfAlerts(t *testing.T) {
	const alertsOff = `{"maintainers":false,"status_channel":null}`
	f := newUpdateFixture(t)
	put := func(path, body, want string) {
		t.Helper()
		assertJSON(t, f.request(t, "PUT", path, body, maintainerID), 200, want)
	}
	expectAfterRestart := func(channel, alerts string) {
		t.Helper()
		f.component = nil
		assertJSON(t, f.request(t, "GET", updatesPath, "", maintainerID), 200, updatesBody("v1.0.3", channel, true))
		assertJSON(t, f.request(t, "GET", alertsPath, "", maintainerID), 200, alerts)
	}
	put(updatesPath, `{"channel":"edge"}`, updatesBody("v1.0.3", "edge", true))
	expectAfterRestart("edge", defaultAlerts)
	put(alertsPath, clearChannel, alertsOff)
	expectAfterRestart("edge", alertsOff)
	put(updatesPath, `{"channel":"stable"}`, updatesBody("v1.0.3", "stable", true))
	expectAfterRestart("stable", alertsOff)
}

func TestUpdateChannelSwitchChecksOnce(t *testing.T) {
	f := newUpdateFixture(t)
	for _, step := range []struct {
		channel string
		checked []string
	}{{"stable", nil}, {"edge", []string{"edge"}}, {"edge", []string{"edge"}}, {"stable", []string{"edge", "stable"}}} {
		requireStatus(t, f.request(t, "PUT", updatesPath, fmt.Sprintf(`{"channel":%q}`, step.channel), maintainerID), 200)
		if !slices.Equal(f.checked, step.checked) {
			t.Errorf("checked %q after choosing %s, want %q", f.checked, step.channel, step.checked)
		}
		if got := string(f.component.UpdateChannel()); got != step.channel {
			t.Errorf("channel = %s, want %s", got, step.channel)
		}
	}
}

func TestAutomaticUpdatesAreIndependentOfOtherSettings(t *testing.T) {
	f := newUpdateFixture(t)
	for _, step := range []struct {
		version, body string // Version that runs from here on.
		channel       string
		isAutomatic   bool
		checked       []string
	}{
		{"v1.0.3", `{"automatic":true}`, "stable", true, []string{"stable"}},
		{"v1.0.3", `{"automatic":true}`, "stable", true, []string{"stable"}},
		// The channel was never chosen, so it still follows the running version.
		{"v1.0.4-edge.2", `{"automatic":true}`, "edge", true, []string{"stable"}},
		{"v1.0.4-edge.2", `{"channel":"stable"}`, "stable", true, []string{"stable", "stable"}},
		{"v1.0.4-edge.2", `{"automatic":false}`, "stable", false, []string{"stable", "stable"}},
		{"v1.0.4-edge.2", `{"channel":"edge","automatic":true}`, "edge", true, []string{"stable", "stable", "edge"}},
	} {
		if f.deps.Version != step.version {
			f.deps.Version, f.component = step.version, nil
		}
		want := automaticBody(step.version, step.channel, step.isAutomatic, true)
		assertJSON(t, f.request(t, "PUT", updatesPath, step.body, maintainerID), 200, want)
		if !slices.Equal(f.checked, step.checked) {
			t.Errorf("checked %q after %s, want %q", f.checked, step.body, step.checked)
		}
		requireStatus(t, f.request(t, "PUT", alertsPath, clearChannel, maintainerID), 200)
		f.component = nil
		assertJSON(t, f.request(t, "GET", updatesPath, "", maintainerID), 200, want)
	}
}

func TestUpdateSettingsRejectedRequests(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		prepare    func(*updateFixture)
		isEnabled  bool
		status     int
		code       string
	}{
		{"no setting", `{}`, func(*updateFixture) {}, true, 400, "bad_request"},
		{"empty channel", `{"channel":""}`, func(*updateFixture) {}, true, 400, "bad_request"},
		{"unknown channel", `{"channel":"beta"}`, func(*updateFixture) {}, true, 400, "bad_request"},
		{"unknown channel with a valid setting", `{"channel":"beta","automatic":true}`, func(*updateFixture) {}, true, 400, "bad_request"},
		{"not a switch", `{"automatic":"yes"}`, func(*updateFixture) {}, true, 400, "bad_request"},
		{"automatic with updates off", `{"automatic":true}`, func(f *updateFixture) { f.deps.Updates = nil }, false, 400, "bad_request"},
		{"updates off", `{"channel":"edge"}`, func(f *updateFixture) { f.deps.Updates = nil }, false, 400, "bad_request"},
		{"store busy", `{"channel":"edge"}`, func(f *updateFixture) {
			f.deps.Store = failingAlertStore{f.store, store.ErrBusy}
		}, true, 503, "busy"},
		{"write failed", `{"channel":"edge"}`, func(f *updateFixture) {
			f.deps.Store = failingAlertStore{f.store, &store.OpError{Err: fmt.Errorf("disk full")}}
		}, true, 503, "busy"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newUpdateFixture(t)
			tc.prepare(f)
			assertError(t, f.request(t, "PUT", updatesPath, tc.body, maintainerID), tc.status, tc.code)
			assertJSON(t, f.request(t, "GET", updatesPath, "", maintainerID), 200, updatesBody("v1.0.3", "stable", tc.isEnabled))
			if len(f.checked) != 0 {
				t.Errorf("checked %q after a rejected request", f.checked)
			}
		})
	}
}

func updatesBody(version, channel string, isEnabled bool) string {
	return automaticBody(version, channel, false, isEnabled)
}

func automaticBody(version, channel string, isAutomatic, isEnabled bool) string {
	return fmt.Sprintf(`{"version":%q,"channel":%q,"automatic":%t,"enabled":%t}`, version, channel, isAutomatic, isEnabled)
}

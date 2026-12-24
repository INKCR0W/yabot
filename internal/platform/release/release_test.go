package release

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func stateJSON(base, current, previous string, trial bool) string {
	text := `{"base":"` + base + `","current":"` + current + `","previous":"` + previous + `","trial":`
	if trial {
		return text + `true}`
	}
	return text + `false}`
}

func selected(version string) programRun {
	return programRun{version: version, internal: map[string]string{envRelease: version}}
}

func TestSelect(t *testing.T) {
	onTrial := stateJSON(imageVersion, newVersion, oldVersion, true)
	fromImage := stateJSON(imageVersion, newVersion, "", true)
	confirmed := stateJSON(imageVersion, newVersion, "", false)
	settledOld := stateJSON(imageVersion, oldVersion, "", false)
	rollback := programRun{version: oldVersion, internal: map[string]string{envRelease: oldVersion, envRolledBack: newVersion}}
	failure := errors.New("injected failure")

	for _, tc := range []struct {
		name       string
		state      string
		uninstall  []string
		tamper     []string
		checkErr   error
		execErr    map[string]error
		wantChecks []string
		wantSelf   int
		wantExecs  []programRun
		wantState  string
		wantFailed string
		wantError  bool
	}{
		{name: "no state"},
		{name: "corrupt state", state: `{"base":`, wantState: `{"base":`, wantError: true},
		{name: "incomplete state", state: `{}`, wantState: `{}`, wantError: true},
		{name: "invalid current version", state: `{"base":"v1.0.3","current":"invalid","trial":true}`, wantState: `{"base":"v1.0.3","current":"invalid","trial":true}`, wantError: true},
		{name: "invalid previous version", state: `{"base":"v1.0.3","current":"v1.0.5","previous":"../v1.0.4","trial":true}`, wantState: `{"base":"v1.0.3","current":"v1.0.5","previous":"../v1.0.4","trial":true}`, wantError: true},
		{
			name: "missing current version", state: `{"base":"v1.0.3","previous":"v1.0.4","trial":true}`,
			wantState: `{"base":"v1.0.3","previous":"v1.0.4","trial":true}`, wantError: true,
		},
		{name: "other image", state: stateJSON("v1.0.2", newVersion, oldVersion, true), wantState: stateJSON("v1.0.2", newVersion, oldVersion, true)},
		{name: "confirmed", state: confirmed, wantExecs: []programRun{selected(newVersion)}, wantState: confirmed},
		{
			name: "unknown state field", state: `{"future":{},"base":"v1.0.3","current":"v1.0.5"}`,
			wantExecs: []programRun{selected(newVersion)}, wantState: `{"future":{},"base":"v1.0.3","current":"v1.0.5"}`,
		},
		{name: "confirmed missing", state: confirmed, uninstall: []string{newVersion}, wantState: confirmed, wantError: true},
		{name: "confirmed tampered", state: confirmed, tamper: []string{newVersion}, wantState: confirmed, wantError: true},
		{
			name: "confirmed exec fails", state: confirmed, execErr: map[string]error{newVersion: failure},
			wantExecs: []programRun{selected(newVersion)}, wantState: confirmed, wantError: true,
		},
		{
			name: "confirmed path traversal", state: stateJSON(imageVersion, "../release/v1.0.5", "", false),
			wantState: stateJSON(imageVersion, "../release/v1.0.5", "", false), wantError: true,
		},
		{name: "trial returns to image", state: fromImage, wantSelf: 1, wantFailed: newVersion},
		{
			name: "trial returns to image without the failed release", state: fromImage, uninstall: []string{newVersion},
			wantSelf: 1, wantFailed: newVersion,
		},
		{
			name: "trial image check fails", state: fromImage, checkErr: failure, wantSelf: 1,
			wantExecs: []programRun{selected(newVersion)}, wantState: fromImage, wantError: true,
		},
		{
			name: "trial image check fails and release tampered", state: fromImage, checkErr: failure, tamper: []string{newVersion},
			wantSelf: 1, wantState: fromImage, wantError: true,
		},
		{
			name: "trial returns to previous", state: onTrial, wantChecks: []string{oldVersion},
			wantExecs: []programRun{rollback}, wantState: settledOld,
		},
		{
			name: "trial previous check fails", state: onTrial, checkErr: failure, wantChecks: []string{oldVersion},
			wantExecs: []programRun{selected(newVersion)}, wantState: onTrial, wantError: true,
		},
		{
			name: "trial previous missing", state: onTrial, uninstall: []string{oldVersion},
			wantExecs: []programRun{selected(newVersion)}, wantState: onTrial, wantError: true,
		},
		{
			name: "trial previous tampered", state: onTrial, tamper: []string{oldVersion},
			wantExecs: []programRun{selected(newVersion)}, wantState: onTrial, wantError: true,
		},
		{name: "trial both tampered", state: onTrial, tamper: []string{oldVersion, newVersion}, wantState: onTrial, wantError: true},
		{
			name: "trial previous exec fails", state: onTrial, execErr: map[string]error{oldVersion: failure},
			wantChecks: []string{oldVersion}, wantExecs: []programRun{rollback}, wantState: settledOld, wantError: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, "")
			h.install(t, oldVersion)
			h.install(t, newVersion)
			for _, version := range tc.uninstall {
				if err := os.RemoveAll(filepath.Join(h.dir, version)); err != nil {
					t.Fatal(err)
				}
			}
			for _, version := range tc.tamper {
				h.writeFile(t, version+"/"+programName, []byte("tampered"+version))
			}
			if tc.state != "" {
				h.putState(t, tc.state)
			}
			h.checkErr = tc.checkErr
			if tc.execErr != nil {
				h.execErr = tc.execErr
			}
			// A successful exec never returns, so the state must already be final when it starts.
			h.onExec = func() {
				if got := h.stateText(t); got != tc.wantState {
					t.Errorf("state at exec = %s, want %s", got, tc.wantState)
				}
			}
			selfChecks := 0
			failed := h.Select(t.Context(), func(ctx context.Context) error {
				selfChecks++
				if _, ok := ctx.Deadline(); !ok {
					t.Error("in-process check has no deadline")
				}
				return tc.checkErr
			})
			if failed != tc.wantFailed || selfChecks != tc.wantSelf {
				t.Errorf("Select = %q after %d in-process checks, want %q after %d", failed, selfChecks, tc.wantFailed, tc.wantSelf)
			}
			var wantChecks []programRun
			for _, version := range tc.wantChecks {
				wantChecks = append(wantChecks, programRun{version: version})
			}
			assertRuns(t, "check", h.checks, wantChecks...)
			assertRuns(t, "exec", h.execs, tc.wantExecs...)
			if got := h.stateText(t); got != tc.wantState {
				t.Errorf("state = %s, want %s", got, tc.wantState)
			}
			h.assertErrorLogged(t, tc.wantError)
			if tc.checkErr != nil && !strings.Contains(h.logs.String(), tc.checkErr.Error()) {
				t.Errorf("log omits the check failure: %s", &h.logs)
			}
		})
	}
}

func TestRollBackSurvivesStateFailure(t *testing.T) {
	onTrial := stateJSON(imageVersion, newVersion, oldVersion, true)
	for _, tc := range []struct {
		name      string
		sabotage  func(*testing.T, *harness)
		wantState string
	}{
		{"before replacing", func(t *testing.T, h *harness) { h.blockStateWrite(t) }, onTrial},
		{
			"after replacing",
			func(_ *testing.T, h *harness) { h.syncDir = func(string) error { return errors.New("sync failed") } },
			stateJSON(imageVersion, oldVersion, "", false),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, "")
			h.install(t, oldVersion)
			h.install(t, newVersion)
			h.putState(t, onTrial)
			tc.sabotage(t, h)
			h.Select(t.Context(), nil)
			assertRuns(t, "exec", h.execs, programRun{
				version: oldVersion, internal: map[string]string{envRelease: oldVersion, envRolledBack: newVersion},
			})
			if got := h.stateText(t); got != tc.wantState {
				t.Errorf("state = %s, want %s", got, tc.wantState)
			}
			h.assertErrorLogged(t, true)
		})
	}

	t.Run("removing for the image program", func(t *testing.T) {
		h := newHarness(t, "")
		h.putState(t, stateJSON(imageVersion, newVersion, "", true))
		h.syncDir = func(string) error { return errors.New("sync failed") }
		if failed := h.Select(t.Context(), func(context.Context) error { return nil }); failed != newVersion {
			t.Errorf("Select = %q, want %q", failed, newVersion)
		}
		h.assertErrorLogged(t, true)
	})
}

func TestSwitch(t *testing.T) {
	for _, tc := range []struct {
		name, running, state, wantState string
	}{
		{"from image", "", "", stateJSON(imageVersion, newVersion, "", true)},
		{
			"from installed release", oldVersion, stateJSON(imageVersion, oldVersion, "", false),
			stateJSON(imageVersion, newVersion, oldVersion, true),
		},
		{
			"from image running as fallback", "", stateJSON(imageVersion, oldVersion, "v1.0.2", false),
			stateJSON(imageVersion, newVersion, "", true),
		},
		{
			"from image over the state of another image", "", stateJSON("v1.0.1", oldVersion, "", false),
			stateJSON(imageVersion, newVersion, "", true),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, tc.running)
			h.install(t, newVersion)
			if tc.state != "" {
				h.putState(t, tc.state)
			}
			var stateAtExec string
			h.onExec = func() { stateAtExec = h.stateText(t) }
			if err := h.Switch(t.Context(), newVersion, 7, UpdateTimes{Started: 1000, Offline: 2500}); err != nil {
				t.Fatal(err)
			}
			assertRuns(t, "exec", h.execs, programRun{
				version: newVersion, internal: map[string]string{envRelease: newVersion, envListenFD: "7", envTimes: "1000,2500"},
			})
			if !slices.Equal(h.execs[0].args, os.Args) {
				t.Errorf("exec args = %q, want %q", h.execs[0].args, os.Args)
			}
			if stateAtExec != tc.wantState {
				t.Errorf("state at exec = %s, want %s", stateAtExec, tc.wantState)
			}
		})
	}
}

func TestSwitchInterruptedAfterSavingState(t *testing.T) {
	h := newHarness(t, "")
	h.install(t, newVersion)
	ctx, cancel := context.WithCancel(t.Context())
	h.syncDir = func(string) error { cancel(); return nil }
	if err := h.Switch(ctx, newVersion, 7, UpdateTimes{}); err != nil {
		t.Fatal(err)
	}
	assertRuns(t, "exec", h.execs)
	if got, want := h.stateText(t), stateJSON(imageVersion, newVersion, "", true); got != want {
		t.Errorf("state = %s, want %s", got, want)
	}
}

func TestSwitchFailures(t *testing.T) {
	before := stateJSON(imageVersion, oldVersion, "", false)
	after := stateJSON(imageVersion, newVersion, oldVersion, true)
	for _, tc := range []struct {
		name, target, state, wantState string
		sabotage                       func(*testing.T, *harness)
	}{
		{"invalid version", "../v1.0.5", before, before, nil},
		{"unreadable state", newVersion, "{", "{", nil},
		{"missing base", newVersion, `{"current":"v1.0.4"}`, `{"current":"v1.0.4"}`, nil},
		{"missing current version", newVersion, `{"base":"v1.0.3"}`, `{"base":"v1.0.3"}`, nil},
		{"state write", newVersion, before, before, func(t *testing.T, h *harness) { h.blockStateWrite(t) }},
		{"directory sync", newVersion, before, after, func(_ *testing.T, h *harness) {
			h.syncDir = func(string) error { return errors.New("sync failed") }
		}},
		{"tampered program", newVersion, before, after, func(t *testing.T, h *harness) {
			h.writeFile(t, newVersion+"/"+programName, []byte("other"))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, oldVersion)
			h.install(t, newVersion)
			h.putState(t, tc.state)
			if tc.sabotage != nil {
				tc.sabotage(t, h)
			}
			if err := h.Switch(t.Context(), tc.target, 7, UpdateTimes{}); err == nil {
				t.Error("Switch succeeded")
			}
			assertRuns(t, "exec", h.execs)
			if got := h.stateText(t); got != tc.wantState {
				t.Errorf("state = %s, want %s", got, tc.wantState)
			}
		})
	}

	t.Run("exec", func(t *testing.T) {
		h := newHarness(t, "")
		h.install(t, newVersion)
		h.execErr[newVersion] = errors.New("exec failed")
		if err := h.Switch(t.Context(), newVersion, 7, UpdateTimes{Started: 1000, Offline: 2500}); !errors.Is(err, h.execErr[newVersion]) {
			t.Errorf("Switch = %v, want the exec error", err)
		}
	})
}

func TestUpdateTimes(t *testing.T) {
	online := time.UnixMilli(10_000)
	for text, want := range map[string][2]time.Duration{
		"1000,7500":   {9 * time.Second, 2500 * time.Millisecond},
		"10000,10000": {},
		"":            {},
		"1000":        {},
		"1000,x":      {},
		"1000,2000,3": {},
		"0,7500":      {},
		"7500,1000":   {}, // The clock went backwards.
		"1000,10001":  {},
	} {
		took, offline := parseUpdateTimes(text).Durations(online)
		if got := [2]time.Duration{took, offline}; got != want {
			t.Errorf("durations of %q = %v, want %v", text, got, want)
		}
	}
}

func TestInternalVariablesDoNotLeak(t *testing.T) {
	t.Setenv(envRelease, "v9.9.9")
	t.Setenv(envRolledBack, "v9.9.8")
	t.Setenv(envListenFD, "99")
	t.Setenv(envTimes, "1000,2500")
	t.Setenv("YABOT_HMAC_KEY", "kept")

	h := newHarness(t, "")
	h.install(t, oldVersion)
	h.putState(t, stateJSON(imageVersion, newVersion, oldVersion, true))
	h.Select(t.Context(), nil)
	assertRuns(t, "check", h.checks, programRun{version: oldVersion})
	if want := []string{"-config", "test.toml", "-check"}; !slices.Equal(h.checks[0].args, want) {
		t.Errorf("check args = %q, want %q", h.checks[0].args, want)
	}
	assertRuns(t, "exec", h.execs, programRun{
		version: oldVersion, internal: map[string]string{envRelease: oldVersion, envRolledBack: newVersion},
	})
	env := programEnv(envRelease + "=" + newVersion)
	if !slices.Contains(env, "YABOT_HMAC_KEY=kept") {
		t.Error("ordinary variables are not passed on")
	}
	if slices.Contains(env, envRelease+"=v9.9.9") {
		t.Error("the variable of this process is passed on")
	}

	got, err := TakeEnv()
	if want := (Env{Release: "v9.9.9", RolledBack: "v9.9.8", ListenFD: "99", Times: UpdateTimes{Started: 1000, Offline: 2500}}); err != nil || got != want {
		t.Errorf("TakeEnv = %+v, %v, want %+v", got, err, want)
	}
	if got, err := TakeEnv(); err != nil || got != (Env{}) {
		t.Errorf("second TakeEnv = %+v, %v, want empty", got, err)
	}
}

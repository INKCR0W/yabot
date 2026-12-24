package release

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/INKCR0W/yabot/internal/platform/store/storetest"
)

const (
	imageVersion = "v1.0.3"
	oldVersion   = "v1.0.4-edge.7"
	newVersion   = "v1.0.5"
)

// programRun records one attempt to run an installed program.
type programRun struct {
	version  string
	args     []string
	internal map[string]string
}

type harness struct {
	*Manager
	key      ed25519.PrivateKey
	logs     bytes.Buffer
	checks   []programRun
	execs    []programRun
	checkErr error
	execErr  map[string]error
	onExec   func()
}

func newHarness(t *testing.T, runningRelease string) *harness {
	t.Helper()
	h := &harness{key: ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize)), execErr: map[string]error{}}
	running := imageVersion
	if runningRelease != "" {
		running = runningRelease
	}
	h.Manager = New(Deps{
		StoreDir: storetest.TempDir(t), ConfigPath: "test.toml", PublicKey: h.key.Public().(ed25519.PublicKey),
		Version: running, Release: runningRelease, Log: slog.New(slog.NewTextHandler(&h.logs, nil)),
	})
	if err := os.MkdirAll(h.dir, 0700); err != nil {
		t.Fatal(err)
	}
	h.runProgram = func(ctx context.Context, path string, args, env []string) ([]byte, error) {
		if _, ok := ctx.Deadline(); !ok {
			t.Error("check has no deadline")
		}
		h.checks = append(h.checks, recordRun(path, args, env))
		return []byte(`{"version":"` + h.checks[len(h.checks)-1].version + `","migrates":false,"future":1}`), h.checkErr
	}
	h.exec = func(path string, args, env []string) error {
		run := recordRun(path, args, env)
		h.execs = append(h.execs, run)
		if h.onExec != nil {
			h.onExec()
		}
		return h.execErr[run.version]
	}
	return h
}

func recordRun(path string, args, env []string) programRun {
	run := programRun{version: filepath.Base(filepath.Dir(path)), args: args, internal: map[string]string{}}
	for _, entry := range env {
		name, value, _ := strings.Cut(entry, "=")
		switch name {
		case "YABOT_RELEASE", "YABOT_ROLLED_BACK", "YABOT_LISTEN_FD", "YABOT_UPDATE_TIMES":
			run.internal[name] = value
		}
	}
	return run
}

func platformFiles(program []byte) map[string]any {
	sum := sha256.Sum256(program)
	return map[string]any{runtime.GOOS + "/" + runtime.GOARCH: map[string]any{
		"name": "asset", "size": len(program), "sha256": hex.EncodeToString(sum[:]), "future": true,
	}}
}

func (h *harness) install(t *testing.T, version string) {
	t.Helper()
	h.installProgram(t, version, []byte("program "+version))
}

func (h *harness) installProgram(t *testing.T, version string, program []byte) {
	t.Helper()
	h.writeFile(t, version+"/"+programName, program)
	h.sign(t, version, map[string]any{"version": version, "files": platformFiles(program), "future": 1})
}

func (h *harness) sign(t *testing.T, dir string, manifest map[string]any) {
	t.Helper()
	data, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	h.writeFile(t, dir+"/"+manifestName, data)
	h.writeFile(t, dir+"/"+signatureName, ed25519.Sign(h.key, data))
}

func (h *harness) writeFile(t *testing.T, name string, data []byte) {
	t.Helper()
	path := filepath.Join(h.dir, name)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0700); err != nil {
		t.Fatal(err)
	}
}

func (h *harness) putState(t *testing.T, raw string) {
	t.Helper()
	h.writeFile(t, "state.json", []byte(raw))
}

// stateText returns the raw state, or "" if there is none.
func (h *harness) stateText(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(h.statePath())
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	return string(data)
}

// blockStateWrite makes writing fail before the state is replaced.
func (h *harness) blockStateWrite(t *testing.T) {
	t.Helper()
	if err := os.Mkdir(h.statePath()+".tmp", 0700); err != nil {
		t.Fatal(err)
	}
}

func assertRuns(t *testing.T, kind string, got []programRun, want ...programRun) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s runs = %+v, want %+v", kind, got, want)
	}
	for i := range want {
		if got[i].version != want[i].version || !maps.Equal(got[i].internal, want[i].internal) {
			t.Errorf("%s run %d = %+v, want %+v", kind, i, got[i], want[i])
		}
	}
}

func (h *harness) assertErrorLogged(t *testing.T, want bool) {
	t.Helper()
	if got := strings.Contains(h.logs.String(), "level=ERROR"); got != want {
		t.Errorf("error logged = %t, want %t: %s", got, want, &h.logs)
	}
}

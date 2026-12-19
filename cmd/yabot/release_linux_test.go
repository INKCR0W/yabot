package main

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/VictoriaMetrics/metrics"

	"github.com/INKCR0W/yabot/internal/platform/httpx"
	"github.com/INKCR0W/yabot/internal/platform/release"
)

const (
	switchDirEnv     = "TEST_SWITCH_STORE_DIR"
	switchAddressEnv = "TEST_SWITCH_ADDRESS"
)

type successorReport struct {
	PID  int
	Args []string
	Env  release.Env
}

// The test binary runs three times: as the client, as the old program, and, through exec, as its successor.
func TestSwitchKeepsProcessAndListener(t *testing.T) {
	if os.Getenv(switchDirEnv) != "" {
		env, err := release.TakeEnv()
		if err != nil {
			t.Fatal(err)
		}
		if env.Release == "" {
			runPredecessor(t)
		} else {
			runSuccessor(t, env)
		}
		return
	}

	dir := t.TempDir()
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestSwitchKeepsProcessAndListener$")
	cmd.Env = append(os.Environ(), switchDirEnv+"="+dir)
	cmd.Stderr = os.Stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	output := bufio.NewReader(stdout)
	line, err := output.ReadString('\n')
	address, ok := strings.CutPrefix(strings.TrimSpace(line), "address=")
	if err != nil || !ok {
		cancel()
		t.Fatalf("old program printed %q, %v, want its address; exit: %v", line, err, cmd.Wait())
	}
	var got successorReport
	requestErr := func() error {
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+address+"/", nil)
		if err != nil {
			return err
		}
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			return err
		}
		defer response.Body.Close()
		return json.NewDecoder(response.Body).Decode(&got)
	}()
	if requestErr != nil {
		cancel()
	}
	rest, readErr := io.ReadAll(output)
	if err := cmd.Wait(); err != nil || requestErr != nil {
		t.Fatalf("request: %v; program: %v; output: %s (%v)", requestErr, err, rest, readErr)
	}
	if got.PID != cmd.Process.Pid || !slices.Equal(got.Args, cmd.Args) {
		t.Errorf("successor has PID %d and args %q, want %d and %q", got.PID, got.Args, cmd.Process.Pid, cmd.Args)
	}
	if got.Env.Release != "v1.0.5" || got.Env.RolledBack != "" || got.Env.ListenFD == "" {
		t.Errorf("successor environment = %+v", got.Env)
	}
}

func runPredecessor(t *testing.T) {
	storeDir := os.Getenv(switchDirEnv)
	key := ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize))
	installSelf(t, filepath.Join(storeDir, "release", "v1.0.5"), key)
	server := startSwitchServer(t, httpx.Deps{Listen: "127.0.0.1:0"}, http.NotFoundHandler())
	_, cancel := context.WithCancel(t.Context())
	s := &switcher{stopService: cancel, dupListener: server.DupListener}
	if err := s.switchTo("v1.0.5"); err != nil {
		t.Fatal(err)
	}
	address := server.Addr().String()
	if err := server.Stop(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := os.Setenv(switchAddressEnv, address); err != nil {
		t.Fatal(err)
	}
	fmt.Println("address=" + address)
	next := s.accepted(t.Context(), nil)
	manager := release.New(release.Deps{
		StoreDir: storeDir, PublicKey: key.Public().(ed25519.PublicKey), Version: "v1.0.3", Log: slog.Default(),
	})
	t.Fatalf("Switch returned: %v", manager.Switch(t.Context(), next.version, next.listenFD))
}

func runSuccessor(t *testing.T, env release.Env) {
	address := os.Getenv(switchAddressEnv)
	listener := inheritListener(env.ListenFD, address, slog.Default())
	if listener == nil {
		t.Fatal("no inherited listener")
	}
	served := make(chan struct{})
	server := startSwitchServer(t, httpx.Deps{Listen: address, Listener: listener},
		http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			defer close(served)
			if err := json.NewEncoder(w).Encode(successorReport{PID: os.Getpid(), Args: os.Args, Env: env}); err != nil {
				t.Error(err)
			}
		}))
	select {
	case <-served:
	case <-time.After(30 * time.Second):
		t.Error("no request arrived")
	}
	if err := server.Stop(t.Context()); err != nil {
		t.Error(err)
	}
}

func startSwitchServer(t *testing.T, deps httpx.Deps, handler http.Handler) *httpx.Server {
	t.Helper()
	deps.Metrics, deps.Log = metrics.NewSet(), slog.New(slog.DiscardHandler)
	deps.Fatal = func(_ string, err error) { t.Errorf("HTTP server failed: %v", err) }
	server := httpx.New(deps)
	server.Handle("GET /", handler)
	if err := server.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	return server
}

func installSelf(t *testing.T, dir string, key ed25519.PrivateKey) {
	t.Helper()
	program, err := os.ReadFile("/proc/self/exe")
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(program)
	manifest, err := json.Marshal(map[string]any{"version": filepath.Base(dir), "files": map[string]any{
		runtime.GOOS + "/" + runtime.GOARCH: map[string]any{"size": len(program), "sha256": hex.EncodeToString(sum[:])},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string][]byte{
		"yabot": program, "manifest.json": manifest, "manifest.json.sig": ed25519.Sign(key, manifest),
	} {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0700); err != nil {
			t.Fatal(err)
		}
	}
}

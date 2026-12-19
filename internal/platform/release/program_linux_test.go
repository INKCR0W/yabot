package release

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestCheckRunsRealProgram(t *testing.T) {
	t.Setenv(envListenFD, "99")
	h := newHarness(t, "")
	h.runProgram = runProgram
	h.installProgram(t, newVersion, []byte(`#!/bin/sh
[ "$1 $2 $3" = "-config test.toml -check" ] && [ -z "${YABOT_LISTEN_FD+set}" ] || exit 3
echo '{"version":"v1.0.5","store_dir":"/data","migrates":true,"future":1}'
`))
	got, err := h.check(t.Context(), filepath.Join(h.dir, newVersion), newVersion)
	if want := (CheckResult{Version: newVersion, StoreDir: "/data", Migrates: true}); err != nil || got != want {
		t.Errorf("check = %+v, %v, want %+v", got, err, want)
	}

	h.installProgram(t, newVersion, []byte("#!/bin/sh\necho 'database is newer' >&2\nexit 1\n"))
	if _, err := h.check(t.Context(), filepath.Join(h.dir, newVersion), newVersion); err == nil || !strings.Contains(err.Error(), "database is newer") {
		t.Errorf("check = %v, want the program's error output", err)
	}
}

func TestCheckKillsAndReapsStalledProgram(t *testing.T) {
	h := newHarness(t, "")
	h.runProgram = runProgram
	h.checkTimeout = 2 * time.Second
	h.installProgram(t, newVersion, []byte("#!/bin/sh\necho \"pid=$$\" >&2\nexec sleep 60\n"))
	_, err := h.check(t.Context(), filepath.Join(h.dir, newVersion), newVersion)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("check = %v, want deadline exceeded", err)
	}
	match := regexp.MustCompile(`pid=(\d+)`).FindStringSubmatch(err.Error())
	if match == nil {
		t.Fatalf("check error has no process ID: %v", err)
	}
	pid, err := strconv.Atoi(match[1])
	if err != nil {
		t.Fatal(err)
	}
	// An unreaped child would still be visible.
	if _, err := os.Stat(filepath.Join("/proc", strconv.Itoa(pid))); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("process %d after check: %v, want gone", pid, err)
	}
	if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
		t.Errorf("signal process %d = %v, want no such process", pid, err)
	}
}

func TestSwitchInterruptedDuringVerification(t *testing.T) {
	h := newHarness(t, "")
	h.install(t, newVersion)
	path := filepath.Join(h.dir, newVersion, manifestName)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(os.Remove(path), syscall.Mkfifo(path, 0600)); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	written := make(chan error, 1)
	go func() {
		// Opening the pipe for writing blocks until verification opens it for reading.
		pipe, err := os.OpenFile(path, os.O_WRONLY, 0)
		if err != nil {
			written <- err
			return
		}
		cancel()
		_, err = pipe.Write(data)
		written <- errors.Join(err, pipe.Close())
	}()
	if err := h.Switch(ctx, newVersion, 7); err != nil {
		t.Errorf("Switch = %v, want nil after an interruption", err)
	}
	if err := <-written; err != nil {
		t.Fatal(err)
	}
	assertRuns(t, "exec", h.execs)
}

package main

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/INKCR0W/yabot/internal/platform/app"
	"github.com/INKCR0W/yabot/internal/platform/store/storetest"
)

func TestReleasePublicKeyIsValid(t *testing.T) {
	if key, err := base64.StdEncoding.DecodeString(releasePublicKey); err != nil || len(key) != 32 {
		t.Errorf("public key has %d bytes, error %v, want 32", len(key), err)
	}
}

// probe runs start and stop inside a real Runner.
type probe struct{ start, stop func() error }

func (*probe) Name() string                  { return "probe" }
func (p *probe) Start(context.Context) error { return p.start() }
func (p *probe) Stop(context.Context) error  { return p.stop() }

func TestSwitchNeedsCleanShutdown(t *testing.T) {
	type shutdown struct {
		switcher *switcher
		signal   context.CancelFunc
		fatal    app.Fatal
	}
	nothing := func(shutdown) error { return nil }
	request := func(s shutdown) error { return s.switcher.switchTo("v1.0.5", time.Now()) }
	for _, tc := range []struct {
		name        string
		start, stop func(shutdown) error
		want        bool
	}{
		{"requested", request, nothing, true},
		{"stopped without a request", func(s shutdown) error { s.switcher.stopService(); return nil }, nothing, false},
		{"signal before the request", func(s shutdown) error { s.signal(); return request(s) }, nothing, false},
		{"signal during shutdown", request, func(s shutdown) error { s.signal(); return nil }, false},
		{"fatal during shutdown", request, func(s shutdown) error { s.fatal("probe", errors.New("failed")); return nil }, false},
		{"start failure", func(s shutdown) error { return errors.Join(request(s), errors.New("failed")) }, nothing, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			signalCtx, signal := context.WithCancel(t.Context())
			defer signal()
			ctx, cancel := context.WithCancel(signalCtx)
			defer cancel()
			runner := app.NewRunner(nil)
			s := shutdown{
				switcher: &switcher{stopService: cancel, dupListener: func() (int, error) { return 7, nil }},
				signal:   signal, fatal: runner.Fatal(),
			}
			err := runner.Run(ctx, &probe{
				start: func() error { return tc.start(s) }, stop: func() error { return tc.stop(s) },
			})
			got := s.switcher.accepted(signalCtx, err)
			if (got != nil) != tc.want {
				t.Fatalf("accepted = %+v after Run = %v, want accepted %t", got, err, tc.want)
			}
			if got != nil && (got.version != "v1.0.5" || got.listenFD != 7) {
				t.Errorf("accepted = %+v", *got)
			}
		})
	}
}

func TestSwitchToFailuresChangeNothing(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	failure := errors.ErrUnsupported
	s := &switcher{stopService: cancel, dupListener: func() (int, error) { return 7, failure }}
	if err := s.switchTo("v1.0.5", time.Now()); !errors.Is(err, failure) {
		t.Errorf("switchTo = %v, want %v", err, failure)
	}
	if ctx.Err() != nil || s.accepted(t.Context(), nil) != nil {
		t.Error("failed request changed the service")
	}
	failure = nil
	if err := s.switchTo("v1.0.5", time.Now()); err != nil || ctx.Err() == nil {
		t.Fatalf("switchTo = %v, service context = %v, want a stopping service", err, ctx.Err())
	}
	if err := s.switchTo("v1.0.6", time.Now()); err == nil {
		t.Error("second request succeeded")
	}
	if got := s.accepted(t.Context(), nil); got == nil || got.version != "v1.0.5" {
		t.Errorf("accepted = %+v, want the first request", got)
	}
}

func TestConcurrentSwitchesAcceptOne(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	copies := 0
	s := &switcher{stopService: cancel, dupListener: func() (int, error) { copies++; return copies, nil }}
	results := make(chan string, 8)
	for i := range cap(results) {
		version := fmt.Sprintf("v1.0.%d", i)
		go func() {
			if s.switchTo(version, time.Now()) != nil {
				version = ""
			}
			results <- version
		}()
	}
	<-ctx.Done()
	got := s.accepted(t.Context(), nil)
	var succeeded []string
	for range cap(results) {
		if version := <-results; version != "" {
			succeeded = append(succeeded, version)
		}
	}
	if len(succeeded) != 1 || got == nil || got.version != succeeded[0] || got.listenFD != 1 {
		t.Errorf("accepted = %+v after successful requests %q, want exactly one", got, succeeded)
	}
}

func TestInheritListenerFallsBack(t *testing.T) {
	for _, fd := range []string{"", "invalid", "-1"} {
		if l := inheritListener(fd, "127.0.0.1:8080", slog.New(slog.DiscardHandler)); l != nil {
			t.Errorf("descriptor %q gave a listener", fd)
		}
	}
}

func TestSelectReleaseChecksImageProgram(t *testing.T) {
	for _, tc := range []struct {
		name, extraConfig, want string
		isRemoved               bool
	}{
		{"image can start", "", "v1.0.5", true},
		{"image rejects the configuration", "[future]\nkey = 1\n", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			storeDir := storetest.TempDir(t)
			statePath := filepath.Join(storeDir, "release", "state.json")
			if err := os.MkdirAll(filepath.Dir(statePath), 0700); err != nil {
				t.Fatal(err)
			}
			state := `{"base":"` + version + `","current":"v1.0.5","previous":"","trial":true}`
			if err := os.WriteFile(statePath, []byte(state), 0600); err != nil {
				t.Fatal(err)
			}
			if got := selectRelease(writeCheckConfig(t, storeDir, tc.extraConfig), make([]byte, 32)); got != tc.want {
				t.Errorf("selectRelease = %q, want %q", got, tc.want)
			}
			if _, err := os.Stat(statePath); errors.Is(err, os.ErrNotExist) != tc.isRemoved {
				t.Errorf("state after selection: %v, want removed %t", err, tc.isRemoved)
			}
		})
	}
}

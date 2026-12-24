package main

import (
	"context"
	"crypto/ed25519"
	"errors"
	"log/slog"
	"net"
	"os"
	"strconv"
	"sync"
	"time"

	"github.com/INKCR0W/yabot/internal/platform/config"
	"github.com/INKCR0W/yabot/internal/platform/httpx"
	"github.com/INKCR0W/yabot/internal/platform/release"
)

// releasePublicKey verifies release manifests. It is a raw ed25519 key in base64.
// deploy/sign-release.sh parses this line.
const releasePublicKey = "IMsgnK4LAYoeZd4xByyM/Cl7yvMJQtC4VIje/SgpMU0="

const releasesURL = "https://github.com/INKCR0W/yabot/releases"

// selectRelease returns only if this program should continue, with the version of a failed release it replaces.
func selectRelease(configPath string, key ed25519.PublicKey) (rolledBack string) {
	storeDir, err := config.StoreDir(configPath)
	if err != nil {
		// config.Load rejects the same file and reports why.
		return ""
	}
	manager := release.New(release.Deps{
		StoreDir: storeDir, ConfigPath: configPath, PublicKey: key, Version: version,
		Log: slog.New(slog.NewJSONHandler(os.Stderr, nil)),
	})
	return manager.Select(context.Background(), func(ctx context.Context) error {
		_, err := checkStartup(ctx, configPath, os.LookupEnv)
		return err
	})
}

// inheritListener returns nil if the HTTP server has to open its own listener.
func inheritListener(listenFD, listen string, log *slog.Logger) net.Listener {
	if listenFD == "" {
		return nil
	}
	fd, err := strconv.Atoi(listenFD)
	if err != nil {
		log.Error("invalid inherited HTTP listener descriptor", "error", err)
		return nil
	}
	listener, err := httpx.InheritListener(fd, listen)
	if err != nil {
		log.Error("inherit HTTP listener", "error", err)
		return nil
	}
	return listener
}

// newUpdater returns nil if updates are turned off or the running program has no release version.
func newUpdater(enabled bool, releases *release.Manager, log *slog.Logger) *release.Updater {
	if !enabled {
		return nil
	}
	updater, err := release.NewUpdater(releases, releasesURL)
	if err != nil {
		log.Info("update checks are off because this program has no release version", "error", err)
		return nil
	}
	return updater
}

// switcher stops the service so that another installed release can replace this process.
type switcher struct {
	stopService context.CancelFunc
	dupListener func() (int, error) // Set before any component starts.

	mu   sync.Mutex
	next *nextRelease
}

type nextRelease struct {
	version  string
	listenFD int
	times    release.UpdateTimes
}

// switchTo begins shutdown and returns immediately. started is when the update began. On error it has changed nothing.
func (s *switcher) switchTo(version string, started time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.next != nil {
		return errors.New("a release switch is already in progress")
	}
	fd, err := s.dupListener()
	if err != nil {
		return err
	}
	s.next = &nextRelease{version: version, listenFD: fd, times: release.UpdateTimes{
		Started: started.UnixMilli(), Offline: time.Now().UnixMilli(),
	}}
	s.stopService()
	return nil
}

// accepted returns the release to execute after the Runner has returned runErr, or nil to exit normally.
func (s *switcher) accepted(signalCtx context.Context, runErr error) *nextRelease {
	s.mu.Lock()
	defer s.mu.Unlock()
	if runErr != nil || signalCtx.Err() != nil {
		return nil
	}
	return s.next
}

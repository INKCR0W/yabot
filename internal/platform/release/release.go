// Package release chooses which installed program runs and replaces the running one.
package release

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Older programs read and write these names, so they must never change.
const (
	envRelease    = "YABOT_RELEASE"
	envRolledBack = "YABOT_ROLLED_BACK"
	envListenFD   = "YABOT_LISTEN_FD"
	envTimes      = "YABOT_UPDATE_TIMES"
)

const checkTimeout = 30 * time.Second

// Env holds what the process that executed this one passed on. Empty means not set.
type Env struct {
	Release    string // Version of this program. Empty if it is the one built into the image.
	RolledBack string // Version that failed before this one was started in its place.
	ListenFD   string
	Times      UpdateTimes // Zero if this process did not replace another one, or the other one did not report it.
}

// UpdateTimes holds wall clock times in Unix milliseconds, because the monotonic clock does not outlive a process image.
type UpdateTimes struct {
	Started int64 // When the update began.
	Offline int64 // When the old program began to stop.
}

// Durations returns how long the update took and how long the service was offline, given when the new program
// went online. Both are zero if the times are unknown or the clock went backwards.
func (t UpdateTimes) Durations(online time.Time) (took, offline time.Duration) {
	end := online.UnixMilli()
	if t.Started <= 0 || t.Offline < t.Started || end < t.Offline {
		return 0, 0
	}
	return time.Duration(end-t.Started) * time.Millisecond, time.Duration(end-t.Offline) * time.Millisecond
}

func (t UpdateTimes) String() string { return fmt.Sprintf("%d,%d", t.Started, t.Offline) }

// parseUpdateTimes returns zero times for anything that String does not produce.
func parseUpdateTimes(text string) UpdateTimes {
	before, after, _ := strings.Cut(text, ",")
	started, startedErr := strconv.ParseInt(before, 10, 64)
	offline, offlineErr := strconv.ParseInt(after, 10, 64)
	if startedErr != nil || offlineErr != nil {
		return UpdateTimes{}
	}
	return UpdateTimes{Started: started, Offline: offline}
}

// TakeEnv reads the internal variables and removes them from the process environment.
func TakeEnv() (Env, error) {
	env := Env{
		Release: os.Getenv(envRelease), RolledBack: os.Getenv(envRolledBack), ListenFD: os.Getenv(envListenFD),
		Times: parseUpdateTimes(os.Getenv(envTimes)),
	}
	return env, errors.Join(os.Unsetenv(envRelease), os.Unsetenv(envRolledBack), os.Unsetenv(envListenFD), os.Unsetenv(envTimes))
}

// programEnv is the only source of environments for installed programs.
func programEnv(extra ...string) []string {
	var env []string
	for _, entry := range os.Environ() {
		switch name, _, _ := strings.Cut(entry, "="); name {
		case envRelease, envRolledBack, envListenFD, envTimes:
		default:
			env = append(env, entry)
		}
	}
	return append(env, extra...)
}

type Deps struct {
	StoreDir   string
	ConfigPath string
	PublicKey  ed25519.PublicKey
	Version    string // Version of the running program.
	Release    string // Env.Release of the running program.
	Log        *slog.Logger
}

type Manager struct {
	deps Deps
	dir  string

	checkTimeout time.Duration
	exec         func(path string, args, env []string) error
	runProgram   func(ctx context.Context, path string, args, env []string) (stdout []byte, err error)
	syncDir      func(path string) error
}

func New(deps Deps) *Manager {
	return &Manager{
		deps: deps, dir: filepath.Join(deps.StoreDir, "release"), checkTimeout: checkTimeout,
		exec: execProgram, runProgram: runProgram, syncDir: syncDir,
	}
}

// Select runs the installed release that should run instead of this image program, and returns only if
// this program should continue. checkSelf must report whether this program can start.
// rolledBack is the release that failed if this program replaces it.
func (m *Manager) Select(ctx context.Context, checkSelf func(context.Context) error) (rolledBack string) {
	s, err := m.readState()
	if errors.Is(err, fs.ErrNotExist) {
		return ""
	}
	if err != nil {
		m.deps.Log.Error("cannot read the release state; running the image program", "error", err)
		return ""
	}
	if s.Base != m.deps.Version {
		m.deps.Log.Info("ignoring the release state of another image", "base", s.Base, "version", m.deps.Version)
		return ""
	}
	if s.Trial {
		err := m.checkPrevious(ctx, s.Previous, checkSelf)
		if err == nil {
			return m.rollBack(ctx, s)
		}
		m.deps.Log.Error("cannot roll back the unconfirmed release; trying it again",
			"release", s.Current, "previous", s.Previous, "error", err)
	}
	if err := m.execInstalled(ctx, s.Current, envRelease+"="+s.Current); err != nil {
		m.deps.Log.Error("cannot run the installed release; running the image program", "release", s.Current, "error", err)
	}
	return ""
}

func (m *Manager) checkPrevious(ctx context.Context, previous string, checkSelf func(context.Context) error) error {
	if previous == "" {
		ctx, cancel := context.WithTimeout(ctx, m.checkTimeout)
		defer cancel()
		return checkSelf(ctx)
	}
	_, err := m.check(ctx, filepath.Join(m.dir, previous), previous)
	return err
}

func (m *Manager) rollBack(ctx context.Context, s state) (rolledBack string) {
	if s.Previous == "" {
		if err := m.removeState(); err != nil {
			m.deps.Log.Error("cannot remove the release state after rolling back", "error", err)
		}
		return s.Current
	}
	if err := m.writeState(state{Base: s.Base, Current: s.Previous}); err != nil {
		m.deps.Log.Error("cannot save the release state after rolling back", "error", err)
	}
	if err := m.execInstalled(ctx, s.Previous, envRelease+"="+s.Previous, envRolledBack+"="+s.Current); err != nil {
		m.deps.Log.Error("cannot run the previous release; running the image program", "release", s.Previous, "error", err)
	}
	return ""
}

// Switch replaces this process with an installed release on trial. Call it only after shutdown has finished.
// It returns nil only if ctx was canceled before the replacement. listenFD must survive exec.
func (m *Manager) Switch(ctx context.Context, version string, listenFD int, times UpdateTimes) error {
	if err := validateVersion(version); err != nil {
		return err
	}
	next := state{Base: m.deps.Version, Current: version, Trial: true}
	if m.deps.Release != "" {
		s, err := m.readState()
		if err != nil {
			return err
		}
		next.Base, next.Previous = s.Base, m.deps.Release
	}
	if err := m.writeState(next); err != nil {
		return err
	}
	err := m.execInstalled(ctx, version, envRelease+"="+version, envListenFD+"="+strconv.Itoa(listenFD), envTimes+"="+times.String())
	if err != nil && ctx.Err() != nil {
		m.deps.Log.Info("release switch interrupted", "release", version, "error", err)
		return nil
	}
	return err
}

// confirm ends the trial of the running release, if it is the one on trial, and reports whether it did.
func (m *Manager) confirm() bool {
	if m.deps.Release == "" {
		return false
	}
	s, err := m.readState()
	if err != nil {
		m.deps.Log.Error("cannot read the release state to confirm this release", "error", err)
		return false
	}
	if s.Current != m.deps.Release || !s.Trial {
		return false
	}
	if err := m.writeState(state{Base: s.Base, Current: s.Current}); err != nil {
		m.deps.Log.Error("cannot confirm this release", "release", s.Current, "error", err)
		return false
	}
	m.deps.Log.Info("release confirmed", "release", s.Current)
	return true
}

func (m *Manager) execInstalled(ctx context.Context, version string, env ...string) error {
	err := m.runVerified(filepath.Join(m.dir, version), version, func(path string) error {
		// Verification takes long enough for a signal to arrive, and the next program would not see it.
		if err := ctx.Err(); err != nil {
			return err
		}
		return m.exec(path, os.Args, programEnv(env...))
	})
	if err != nil {
		return fmt.Errorf("execute release %q: %w", version, err)
	}
	return nil
}

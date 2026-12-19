package release

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
)

// state is a stable format: other yabot versions read it, so only ignorable fields may be added.
type state struct {
	Base     string `json:"base"`     // Version of the image program that the state belongs to.
	Current  string `json:"current"`  // Version that should run.
	Previous string `json:"previous"` // Where a failed trial returns to. Empty means the image program.
	Trial    bool   `json:"trial"`    // Current has not been confirmed yet.
}

func (m *Manager) statePath() string { return filepath.Join(m.dir, "state.json") }

func (m *Manager) readState() (state, error) {
	data, err := os.ReadFile(m.statePath())
	if err != nil {
		return state{}, fmt.Errorf("read release state: %w", err)
	}
	var s state
	if err := json.Unmarshal(data, &s); err != nil {
		return state{}, fmt.Errorf("parse release state: %w", err)
	}
	if s.Base == "" {
		return state{}, errors.New("release state has no base version")
	}
	if err := validateVersion(s.Current); err != nil {
		return state{}, fmt.Errorf("release state: %w", err)
	}
	if s.Previous != "" {
		if err := validateVersion(s.Previous); err != nil {
			return state{}, fmt.Errorf("release state: %w", err)
		}
	}
	return s, nil
}

// writeState may have replaced the state even if it returns an error.
func (m *Manager) writeState(s state) error {
	data, err := json.Marshal(s)
	if err != nil {
		return fmt.Errorf("encode release state: %w", err)
	}
	tmp := m.statePath() + ".tmp"
	if err := writeSynced(tmp, data); err != nil {
		return fmt.Errorf("write release state: %w", err)
	}
	if err := os.Rename(tmp, m.statePath()); err != nil {
		return fmt.Errorf("replace release state: %w", err)
	}
	if err := m.syncDir(m.dir); err != nil {
		return fmt.Errorf("sync release directory: %w", err)
	}
	return nil
}

func (m *Manager) removeState() error {
	if err := os.Remove(m.statePath()); err != nil {
		return fmt.Errorf("remove release state: %w", err)
	}
	if err := m.syncDir(m.dir); err != nil {
		return fmt.Errorf("sync release directory: %w", err)
	}
	return nil
}

func writeSynced(path string, data []byte) (err error) {
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0600)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	if _, err := file.Write(data); err != nil {
		return err
	}
	return file.Sync()
}

func syncDir(path string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	return errors.Join(dir.Sync(), dir.Close())
}

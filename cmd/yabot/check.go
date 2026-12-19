package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"path/filepath"

	"github.com/INKCR0W/yabot/internal/platform/config"
	"github.com/INKCR0W/yabot/internal/platform/store"
)

// checkResult is a stable format: other yabot versions parse it, so fields may only be added.
type checkResult struct {
	Version  string `json:"version"`
	StoreDir string `json:"store_dir"` // Absolute path.
	Migrates bool   `json:"migrates"`
}

// checkStartup reports whether this program accepts the configuration and the current database.
// It is safe to call in-process: it changes no global state and leaves the data directory unlocked.
func checkStartup(ctx context.Context, configPath string, lookupEnv func(string) (string, bool)) (checkResult, error) {
	cfg, err := config.Load(configPath, lookupEnv)
	if err != nil {
		return checkResult{}, fmt.Errorf("load config: %w", err)
	}
	dir, err := filepath.Abs(cfg.Store.Dir)
	if err != nil {
		return checkResult{}, fmt.Errorf("resolve store data directory: %w", err)
	}
	migrates, err := store.Check(ctx, dir, migrations()...)
	if err != nil {
		return checkResult{}, err
	}
	return checkResult{Version: version, StoreDir: dir, Migrates: migrates}, nil
}

func printCheck(ctx context.Context, configPath string, lookupEnv func(string) (string, bool), stdout, stderr io.Writer) int {
	result, err := checkStartup(ctx, configPath, lookupEnv)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	if err := json.NewEncoder(stdout).Encode(result); err != nil {
		fmt.Fprintf(stderr, "print check result: %v\n", err)
		return 1
	}
	return 0
}

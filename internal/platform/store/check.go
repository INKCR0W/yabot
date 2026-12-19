package store

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
)

// Check reports whether Migrate would apply any of sets to the database in dir, and fails where Migrate would reject it.
// It takes no directory lock and works while another process is writing. A missing database counts as empty and is not
// created, but SQLite may create WAL and SHM files next to an existing one.
func Check(ctx context.Context, dir string, sets ...[]Migration) (needsMigration bool, err error) {
	components, err := validateMigrations(sets)
	if err != nil {
		return false, err
	}
	dir, err = filepath.Abs(dir)
	if err != nil {
		return false, fmt.Errorf("resolve store data directory: %w", err)
	}
	path := filepath.Join(dir, "yabot.db")
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		return hasPendingMigrations(components, nil), nil
	} else if err != nil {
		return false, fmt.Errorf("find store database: %w", err)
	}
	db, err := openDatabase(path, url.Values{"mode": {"ro"}, "_busy_timeout": {"5000"}})
	if err != nil {
		return false, fmt.Errorf("open store database at %q: %w", path, err)
	}
	defer func() {
		if closeErr := db.Close(); closeErr != nil {
			needsMigration = false
			err = errors.Join(err, fmt.Errorf("close store database at %q: %w", path, closeErr))
		}
	}()
	current, _, err := migrationVersions(ctx, db, components)
	if err != nil {
		return false, fmt.Errorf("check store database at %q: %w", path, err)
	}
	return hasPendingMigrations(components, current), nil
}

package store

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/VictoriaMetrics/metrics"
)

func TestCheckComparesDatabaseWithKnownMigrations(t *testing.T) {
	initial, upgrade := migrationUpgradeSteps()
	flags := failingFlagsUpgrade()[:1]
	for _, tc := range []struct {
		name      string
		installed [][]Migration
		known     [][]Migration
		want      bool
		wantErr   []string
	}{
		{name: "up to date", installed: [][]Migration{upgrade, flags}, known: [][]Migration{upgrade, flags}},
		{name: "older database", installed: [][]Migration{initial}, known: [][]Migration{upgrade}, want: true},
		{name: "some components missing", installed: [][]Migration{upgrade}, known: [][]Migration{upgrade, flags}, want: true},
		{name: "database without migrations", known: [][]Migration{initial}, want: true},
		{
			name: "newer database", installed: [][]Migration{upgrade}, known: [][]Migration{initial},
			wantErr: []string{`"items" has database version 2, binary knows version 1`},
		},
		{
			name: "unknown component", installed: [][]Migration{initial, flags}, known: [][]Migration{initial},
			wantErr: []string{`"flags" has database version 1, binary knows version 0`},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			deps := newTestDeps(t)
			s := openTestStore(t, t.Context(), deps)
			mustMigrate(t, s, tc.installed...)
			if err := s.Stop(t.Context()); err != nil {
				t.Fatalf("stop store: %v", err)
			}
			got, err := Check(t.Context(), deps.Dir, tc.known...)
			if tc.wantErr != nil {
				assertMigrationErrorContains(t, err, tc.wantErr...)
			} else if err != nil {
				t.Fatalf("Check: %v", err)
			}
			if got != tc.want {
				t.Errorf("needs migration = %t, want %t", got, tc.want)
			}
		})
	}
}

func TestCheckMissingDatabaseCreatesNothing(t *testing.T) {
	initial, _ := migrationUpgradeSteps()
	root := testDir(t)
	for _, dir := range []string{root, filepath.Join(root, "missing")} {
		needsMigration, err := Check(t.Context(), dir, initial)
		if err != nil || !needsMigration {
			t.Errorf("Check(%q) = %t, %v, want true and no error", dir, needsMigration, err)
		}
	}
	if entries := backupTestEntries(t, root); len(entries) != 0 {
		t.Errorf("Check created %v", entries)
	}
}

func TestCheckRejectsUnreadableDatabase(t *testing.T) {
	initial, _ := migrationUpgradeSteps()
	for _, tc := range []struct {
		name   string
		create func(path string) error
	}{
		{"directory", func(path string) error { return os.Mkdir(path, 0700) }},
		{"not a database", func(path string) error {
			return os.WriteFile(path, []byte(strings.Repeat("not a database\n", 100)), 0600)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := testDir(t)
			if err := tc.create(filepath.Join(dir, "yabot.db")); err != nil {
				t.Fatal(err)
			}
			if needsMigration, err := Check(t.Context(), dir, initial); err == nil || needsMigration {
				t.Errorf("Check = %t, %v, want false and an error", needsMigration, err)
			}
		})
	}
}

func TestCheckAcceptsRollbackJournalMode(t *testing.T) {
	initial, upgrade := migrationUpgradeSteps()
	deps := newTestDeps(t)
	s := openTestStore(t, t.Context(), deps)
	mustMigrate(t, s, initial)
	if err := s.Stop(t.Context()); err != nil {
		t.Fatalf("stop store: %v", err)
	}
	db, err := openDatabase(filepath.Join(deps.Dir, "yabot.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.ExecContext(t.Context(), `PRAGMA journal_mode = DELETE`); err != nil {
		t.Fatal(err)
	}
	if needsMigration, err := Check(t.Context(), deps.Dir, upgrade); err != nil || !needsMigration {
		t.Fatalf("Check = %t, %v, want true and no error", needsMigration, err)
	}
	var mode string
	if err := db.QueryRowContext(t.Context(), `PRAGMA journal_mode`).Scan(&mode); err != nil || mode != "delete" {
		t.Errorf("journal mode = %q, error = %v, want delete and no error", mode, err)
	}
}

func TestCheckReadsDuringContinuousWrites(t *testing.T) {
	initial, _ := migrationUpgradeSteps()
	deps := newTestDeps(t)
	deps.CheckpointInterval = time.Millisecond
	s := openTestStore(t, t.Context(), deps)
	mustMigrate(t, s, initial)
	startBatchTestStore(t, s)

	ctx, cancel := context.WithCancel(t.Context())
	written := make(chan struct{})
	finished := make(chan error, 1)
	go func() {
		for {
			if err := s.WriteWait(ctx, func(tx *sql.Tx) error {
				_, err := tx.Exec(`INSERT INTO items DEFAULT VALUES`)
				return err
			}); err != nil {
				finished <- err
				return
			}
			select {
			case written <- struct{}{}:
			default:
			}
		}
	}()
	for range 20 {
		receiveBatchValue(t, written)
		if needsMigration, err := Check(t.Context(), deps.Dir, initial); err != nil || needsMigration {
			t.Errorf("Check during writes = %t, %v, want false and no error", needsMigration, err)
		}
	}
	cancel()
	if err := receiveBatchValue(t, finished); !errors.Is(err, context.Canceled) {
		t.Errorf("writes stopped with %v, want context canceled", err)
	}
}

const (
	killedStoreDirEnv = "YABOT_STORE_TEST_KILL_DIR"
	killedStoreReady  = "migrations committed"
)

func TestCheckReadsDatabaseAfterProcessKill(t *testing.T) {
	_, upgrade := migrationUpgradeSteps()
	if dir := os.Getenv(killedStoreDirEnv); dir != "" {
		s := openTestStore(t, t.Context(), Deps{
			Dir:                dir,
			CacheKiB:           8000,
			WriteQueue:         16,
			CheckpointInterval: 500 * time.Millisecond,
			BackupKeep:         7,
			Metrics:            metrics.NewSet(),
			Health:             &testHealthRegistry{},
			Fatal:              func(_ string, err error) { t.Errorf("store faulted: %v", err) },
		})
		mustMigrate(t, s, upgrade)
		fmt.Println(killedStoreReady)
		_, err := io.Copy(io.Discard, os.Stdin)
		t.Fatalf("standard input closed before the process was killed: %v", err)
	}
	for _, tc := range []struct {
		name      string
		removeSHM bool
	}{
		{"shared memory kept", false},
		{"shared memory removed", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := testDir(t)
			killStoreAfterMigration(t, dir)
			path := filepath.Join(dir, "yabot.db")
			if info, err := os.Stat(path + "-wal"); err != nil || info.Size() == 0 {
				t.Fatalf("WAL after kill: info = %v, error = %v, want a nonempty file", info, err)
			}
			if tc.removeSHM {
				if err := os.Remove(path + "-shm"); err != nil {
					t.Fatal(err)
				}
			} else if _, err := os.Stat(path + "-shm"); err != nil {
				t.Fatalf("SHM after kill: %v", err)
			}
			before := readCheckedDatabase(t, path)
			if needsMigration, err := Check(t.Context(), dir, upgrade); err != nil || needsMigration {
				t.Errorf("Check after kill = %t, %v, want false and no error", needsMigration, err)
			}
			// A writable connection would checkpoint the leftover WAL on close.
			if after := readCheckedDatabase(t, path); !bytes.Equal(before, after) {
				t.Error("Check modified the database file")
			}
		})
	}
}

func readCheckedDatabase(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func killStoreAfterMigration(t *testing.T, dir string) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("find test executable: %v", err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	child := exec.CommandContext(ctx, exe, "-test.run=^TestCheckReadsDatabaseAfterProcessKill$", "-test.count=1")
	child.Env = append(child.Environ(), killedStoreDirEnv+"="+dir)
	stdout, err := child.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	// The open pipe keeps the subprocess waiting until it is killed.
	if _, err := child.StdinPipe(); err != nil {
		t.Fatal(err)
	}
	if err := child.Start(); err != nil {
		t.Fatalf("start store subprocess: %v", err)
	}
	var output strings.Builder
	ready := false
	for lines := bufio.NewScanner(stdout); !ready && lines.Scan(); {
		output.WriteString(lines.Text() + "\n")
		ready = lines.Text() == killedStoreReady
	}
	killErr := child.Process.Kill()
	waitErr := child.Wait()
	if !ready {
		t.Fatalf("store subprocess did not become ready: %v\n%s", waitErr, output.String())
	}
	if killErr != nil {
		t.Fatalf("kill store subprocess: %v", killErr)
	}
}

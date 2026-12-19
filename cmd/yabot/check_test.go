package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/VictoriaMetrics/metrics"

	"github.com/INKCR0W/yabot/internal/platform/obs"
	"github.com/INKCR0W/yabot/internal/platform/store"
	"github.com/INKCR0W/yabot/internal/platform/store/storetest"
)

func TestPrintCheckReportsMigrationState(t *testing.T) {
	dir := storetest.TempDir(t)
	configPath := writeCheckConfig(t, dir, "")
	quotedDir, err := json.Marshal(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, migrates := range []bool{true, false} {
		if !migrates {
			migrateCheckStore(t, dir, migrations()...)
		}
		code, stdout, stderr := runPrintCheck(t, configPath)
		want := fmt.Sprintf(`{"version":%q,"store_dir":%s,"migrates":%t}`+"\n", version, quotedDir, migrates)
		if code != 0 || stdout != want || stderr != "" {
			t.Errorf("check = %d, stdout %q, stderr %q, want 0 and stdout %q", code, stdout, stderr, want)
		}
	}
}

func TestPrintCheckFailures(t *testing.T) {
	for _, tc := range []struct {
		name, extraConfig, wantStderr string
		isDatabaseNewer               bool
	}{
		{name: "unknown config key", extraConfig: "[future]\nkey = 1\n", wantStderr: "unknown TOML keys"},
		{name: "newer database", isDatabaseNewer: true, wantStderr: "binary knows version"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := storetest.TempDir(t)
			if tc.isDatabaseNewer {
				sets := migrations()
				last := sets[0][len(sets[0])-1]
				sets[0] = append(sets[0][:len(sets[0]):len(sets[0])], store.Migration{
					Component: last.Component, Version: last.Version + 1, SQL: `CREATE TABLE future_items (id INTEGER PRIMARY KEY)`,
				})
				migrateCheckStore(t, dir, sets...)
			}
			code, stdout, stderr := runPrintCheck(t, writeCheckConfig(t, dir, tc.extraConfig))
			if code != 1 || stdout != "" || !strings.Contains(stderr, tc.wantStderr) {
				t.Errorf("check = %d, stdout %q, stderr %q, want 1, no stdout and stderr containing %q", code, stdout, stderr, tc.wantStderr)
			}
		})
	}
}

func runPrintCheck(t *testing.T, configPath string) (code int, stdout, stderr string) {
	t.Helper()
	var out, errOut bytes.Buffer
	code = printCheck(t.Context(), configPath, nil, &out, &errOut)
	return code, out.String(), errOut.String()
}

func writeCheckConfig(t *testing.T, storeDir, extra string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.toml")
	data := fmt.Sprintf(`[telegram]
token = "123456:test"
[turnstile]
site_key = "site"
secret = "secret"
[security]
hmac_key = "%s"
[store]
dir = '%s'
%s`, base64.StdEncoding.EncodeToString(make([]byte, 32)), storeDir, extra)
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func migrateCheckStore(t *testing.T, dir string, sets ...[]store.Migration) {
	t.Helper()
	db, err := store.Open(t.Context(), store.Deps{
		Dir: dir, CacheKiB: 1024, WriteQueue: 16, CheckpointInterval: time.Second, BackupKeep: 1,
		Log: slog.New(slog.DiscardHandler), Metrics: metrics.NewSet(), Health: obs.NewHealth(),
		Fatal: func(_ string, err error) { t.Errorf("store faulted: %v", err) },
	})
	if err != nil {
		t.Fatal(err)
	}
	migrateErr := db.Migrate(t.Context(), sets...)
	if err := db.Stop(t.Context()); err != nil {
		t.Fatalf("stop store: %v", err)
	}
	if migrateErr != nil {
		t.Fatalf("migrate store: %v", migrateErr)
	}
}

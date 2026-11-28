package chats

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"os/exec"
	"testing"
	"testing/synctest"
	"time"

	"github.com/INKCR0W/yabot/internal/platform/janitor"
	"github.com/INKCR0W/yabot/internal/tenant/contract"
)

const (
	purgeRecoveryDirEnv   = "YABOT_CHATS_TEST_PURGE_DIR"
	purgeRecoveryPhaseEnv = "YABOT_CHATS_TEST_PURGE_PHASE"
	purgeRecoveryExit     = 73
)

func TestRuntimePurgeResumesAfterProcessExit(t *testing.T) {
	switch phase := os.Getenv(purgeRecoveryPhaseEnv); phase {
	case "interrupt", "resume":
		runPurgeRecoveryPhase(t, os.Getenv(purgeRecoveryDirEnv), phase == "interrupt")
		return
	case "":
	default:
		t.Fatalf("unknown purge recovery phase %q", phase)
	}

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := runtimeStoreDir(t)
	for _, phase := range []string{"interrupt", "resume"} {
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		child := exec.CommandContext(ctx, exe, "-test.run=^TestRuntimePurgeResumesAfterProcessExit$", "-test.count=1")
		child.Env = append(child.Environ(), purgeRecoveryDirEnv+"="+dir, purgeRecoveryPhaseEnv+"="+phase)
		output, err := child.CombinedOutput()
		cancel()
		if phase == "interrupt" {
			var exited *exec.ExitError
			if !errors.As(err, &exited) || exited.ExitCode() != purgeRecoveryExit {
				t.Fatalf("interrupted purge process = %v, want exit code %d\n%s", err, purgeRecoveryExit, output)
			}
		} else if err != nil {
			t.Fatalf("resumed purge process = %v\n%s", err, output)
		}
	}
}

func runPurgeRecoveryPhase(t *testing.T, dir string, interrupt bool) {
	t.Helper()
	if dir == "" {
		t.Fatal("purge recovery needs a shared store directory")
	}
	const id int64 = -601
	synctest.Test(t, func(t *testing.T) {
		var j *janitor.Janitor
		var h *runtimeHarness
		h = newRuntimeHarness(t, runtimeOptions{
			storeDir: dir,
			migrate:  true,
			beforeStart: func(h *runtimeHarness) {
				if !interrupt {
					return
				}
				seedRemovedForSweep(h, id, h.now().Unix())
				seedPurgeSettings(h, id)
				h.exec(`INSERT INTO settings_audit (chat_id, feature, diff, created_at) VALUES (?, 'general', '{}', ?)`, id, h.now().Unix())
				h.exec(`CREATE TABLE other_chat_data (chat_id INTEGER PRIMARY KEY)`)
				h.exec(`INSERT INTO other_chat_data (chat_id) VALUES (?)`, id)
			},
			configure: func(d *Deps) {
				j = janitor.New(janitor.Deps{Metrics: d.Metrics, Log: d.Log})
				d.Janitor = j
				d.Purgers = []contract.ChatPurger{
					d.Settings,
					runtimePurger(func(ctx context.Context, chatID int64, valid func() bool) error {
						if !valid() {
							return contract.ErrAborted
						}
						if interrupt {
							// Exit before this purger deletes its row and before the sweep deletes the chats row.
							os.Exit(purgeRecoveryExit)
						}
						return h.store.WriteWait(ctx, func(tx *sql.Tx) error {
							_, err := tx.ExecContext(ctx, `DELETE FROM other_chat_data WHERE chat_id = ?`, chatID)
							return err
						})
					}),
				}
			},
		})
		if interrupt {
			assertPurgeRecoveryRows(h, id, 1, 1, 1, 1)
		} else {
			assertPurgeRecoveryRows(h, id, 0, 0, 1, 1)
		}
		if state := h.snapshot(id).State; state != Removed {
			t.Fatalf("preloaded chat state = %v, want removed", state)
		}
		version := h.chats.Version()
		if err := j.Start(t.Context()); err != nil {
			t.Fatal(err)
		}
		defer runtimeStop(t, j.Stop)
		time.Sleep(time.Minute)
		synctest.Wait()

		if interrupt {
			t.Fatal("purge finished without exiting in the second purger")
		}
		h.assertCounter(`yabot_janitor_runs_total{task="chats_purge"}`, 1)
		h.assertCounter(`yabot_janitor_rows_total{task="chats_purge"}`, 1)
		assertPurgeRecoveryRows(h, id, 0, 0, 0, 0)
		assertPublishedClear(h, id, version)
	})
}

func assertPurgeRecoveryRows(h *runtimeHarness, id int64, settings, audit, remaining, chat int) {
	h.t.Helper()
	want := [4]int{settings, audit, remaining, chat}
	var got [4]int
	err := h.store.Read().QueryRowContext(h.t.Context(), `SELECT
		(SELECT count(*) FROM chat_settings WHERE chat_id = ?),
		(SELECT count(*) FROM settings_audit WHERE chat_id = ?),
		(SELECT count(*) FROM other_chat_data WHERE chat_id = ?),
		(SELECT count(*) FROM chats WHERE chat_id = ?)`, id, id, id, id).Scan(&got[0], &got[1], &got[2], &got[3])
	if err != nil || got != want {
		h.t.Fatalf("purge row counts (settings, audit, other data, chat) = %v (%v), want %v", got, err, want)
	}
}

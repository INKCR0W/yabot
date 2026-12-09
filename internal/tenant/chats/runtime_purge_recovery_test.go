package chats

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/VictoriaMetrics/metrics"
	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"

	"github.com/INKCR0W/yabot/internal/platform/app"
	"github.com/INKCR0W/yabot/internal/platform/dispatch"
	"github.com/INKCR0W/yabot/internal/platform/i18n"
	"github.com/INKCR0W/yabot/internal/platform/janitor"
	"github.com/INKCR0W/yabot/internal/platform/obs"
	"github.com/INKCR0W/yabot/internal/platform/sender"
	"github.com/INKCR0W/yabot/internal/platform/store"
	"github.com/INKCR0W/yabot/internal/tenant/contract"
	"github.com/INKCR0W/yabot/internal/tenant/erasure"
	"github.com/INKCR0W/yabot/internal/tenant/settings"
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
			configure: func(d *runtimeDeps) {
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

func TestRuntimePurgeIntentSurvivesSenderShutdownAndRestart(t *testing.T) {
	for _, tc := range []struct {
		name       string
		delay      time.Duration
		retryEvery time.Duration
		reason     RemovedReason
		ownerID    int64
		calls      string
	}{
		{"member update catches departure", 0, 0, RemovedLeft, 0, ""},
		{"periodic probe catches departure", 5 * time.Second, 0, RemovedLeft, 0, "getChat getChatMember"},
		{"periodic probe confirms same owner", 5 * time.Second, 0, RemovedByPurge, 81, "getChat getChatMember getChatAdministrators leaveChat"},
		{"purge sweep catches departure", 2 * time.Second, 2 * time.Second, RemovedLeft, 0, "getChat getChatMember"},
		{"purge sweep observes transferred owner", 2 * time.Second, 2 * time.Second, RemovedLeft, 82, "getChat getChatMember getChatAdministrators"},
		{"purge sweep confirms same owner", 2 * time.Second, 2 * time.Second, RemovedByPurge, 81, "getChat getChatMember getChatAdministrators leaveChat"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const id = -603
				dir := runtimeStoreDir(t)
				left := make(chan struct{}, 1)
				first, stopFirst := startPurgeIntentRunner(t, dir, id, true, 0,
					func(r *http.Request) (*http.Response, error) {
						if err := r.Body.Close(); err != nil {
							return nil, err
						}
						if !strings.HasSuffix(r.URL.Path, "/leaveChat") {
							return nil, fmt.Errorf("unexpected Telegram call %s", r.URL.Path)
						}
						left <- struct{}{}
						<-r.Context().Done()
						return nil, r.Context().Err()
					})
				before := first.snapshot(id)
				if err := first.chats.Purge(t.Context(), id, before.OwnerID, before.MemberEpoch); err != nil {
					t.Fatal(err)
				}
				runtimeReceive(t, left)
				assertStoredPurgeIntent(first, id, true)
				stopFirst()
				first.assertCounter(`yabot_sender_dropped_total{class="background",reason="shutdown"}`, 1)

				var calls []string
				second, stopSecond := startPurgeIntentRunner(t, dir, id, false, tc.retryEvery,
					func(r *http.Request) (*http.Response, error) {
						if err := r.Body.Close(); err != nil {
							return nil, err
						}
						method := path.Base(r.URL.Path)
						calls = append(calls, method)
						var result string
						switch method {
						case "leaveChat":
							result = `true`
						case "getChat":
							result = `{"type":"channel","title":"Initial title"}`
						case "getChatMember":
							result = runtimeProbeLeft
							if tc.ownerID != 0 {
								result = runtimeProbeAdmin
							}
						case "getChatAdministrators":
							result = fmt.Sprintf(`[{"status":"creator","user":{"id":%d}}]`, tc.ownerID)
						default:
							return nil, fmt.Errorf("unexpected Telegram call %s", method)
						}
						return purgeRecoveryResponse(http.StatusOK, `{"ok":true,"result":`+result+`}`), nil
					})
				assertStoredPurgeIntent(second, id, true)
				if got := second.snapshot(id); got.State != Active || got.MemberEpoch == 0 {
					t.Fatalf("reloaded chat = %+v, want active with a membership epoch", got)
				}
				if tc.delay == 0 {
					second.apply(purgeMemberUpdate(second, id, 2, models.ChatMemberTypeAdministrator, models.ChatMemberTypeLeft, false))
				} else {
					time.Sleep(tc.delay - time.Nanosecond)
					synctest.Wait()
					assertStoredPurgeIntent(second, id, true)
					time.Sleep(time.Nanosecond)
					synctest.Wait()
				}
				if got := strings.Join(calls, " "); got != tc.calls {
					t.Fatalf("Telegram calls after restart = %q, want %q", got, tc.calls)
				}
				transferred := tc.ownerID != 0 && tc.ownerID != before.OwnerID
				var retention time.Duration
				if transferred {
					if current := second.snapshot(id); current.State != Active || current.OwnerID != tc.ownerID {
						t.Fatalf("chat after owner transfer = %+v, want active with owner %d", current, tc.ownerID)
					}
					assertStoredPurgeIntent(second, id, false)
					assertStoredOwner(t, second, id, tc.ownerID)
					assertPurgeSettings(second, id)
					second.apply(purgeMemberUpdate(second, id, 2, models.ChatMemberTypeAdministrator, models.ChatMemberTypeLeft, false))
					retention = 30 * 24 * time.Hour
				}
				assertStoredPurgeRemoval(second, id, tc.reason, retention)
				version := second.chats.Version()
				time.Sleep(time.Minute - tc.delay)
				synctest.Wait()
				if transferred {
					assertStoredPurgeRemoval(second, id, tc.reason, retention)
					assertPurgeSettings(second, id)
				} else {
					assertPublishedClear(second, id, version)
					var rows int
					err := second.store.Read().QueryRowContext(t.Context(), `SELECT count(*) FROM chat_settings WHERE chat_id = ?`, id).Scan(&rows)
					if err != nil || rows != 0 {
						t.Fatalf("settings after purge = %d rows (%v), want 0", rows, err)
					}
				}
				stopSecond()
			})
		})
	}
}

func purgeRecoveryResponse(status int, envelope string) *http.Response {
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(envelope)), Header: make(http.Header)}
}

type purgeRecoveryHook struct {
	name  string
	start func(context.Context) error
}

func (h purgeRecoveryHook) Name() string                    { return h.name }
func (h purgeRecoveryHook) Start(ctx context.Context) error { return h.start(ctx) }
func (purgeRecoveryHook) Stop(context.Context) error        { return nil }

func startPurgeIntentRunner(t *testing.T, dir string, id int64, seed bool, retryEvery time.Duration, transport runtimeTransport) (*runtimeHarness, func()) {
	t.Helper()
	runner := app.NewRunner(nil)
	set := metrics.NewSet()
	db, err := store.Open(t.Context(), store.Deps{
		Dir: dir, CacheKiB: 8000, WriteQueue: 256, CheckpointInterval: time.Hour, BackupKeep: 1,
		Metrics: set, Health: obs.NewHealth(), Fatal: runner.Fatal(),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { runtimeStop(t, db.Stop) })
	if err := db.Migrate(t.Context(), settings.Migrations(), Migrations()); err != nil {
		t.Fatal(err)
	}
	dispatcher, err := dispatch.New(dispatch.Deps{Shards: 1, Inbox: 32, TicketsPerShard: 16, MailboxPerEntity: 16, Metrics: set})
	if err != nil {
		t.Fatal(err)
	}
	router := dispatch.NewRouter(dispatcher, dispatch.RouterDeps{Metrics: set})
	h := &runtimeHarness{t: t, store: db, dispatcher: dispatcher, router: router, metrics: set}
	h.clock.Store(time.Now().UnixNano())
	catalog := i18n.New(i18n.Deps{Metrics: set})
	gate := erasure.New()
	j := janitor.New(janitor.Deps{Metrics: set})
	registry, err := settings.New(settings.Deps{
		Store: db, Catalog: catalog, Janitor: j, Erasure: gate, Metrics: set, AuditRetention: time.Hour,
	})
	if err != nil {
		t.Fatal(err)
	}
	b, err := bot.New("12345:test", bot.WithSkipGetMe(), bot.WithServerURL("https://telegram.test"),
		bot.WithHTTPClient(0, &http.Client{Transport: transport}))
	if err != nil {
		t.Fatal(err)
	}
	outbox, err := sender.New(sender.Deps{
		Bot: b, Workers: 1, CapInteractive: 1, CapBackground: 1, MessageRPS: 100, MessageBurst: 100, MessageWorkers: 1,
		ClassWeights: [4]int{1, 1, 1, 1}, ChatQueue: 16, Metrics: set,
	})
	if err != nil {
		t.Fatal(err)
	}
	h.chats, err = New(Deps{
		Store: db, Dispatcher: dispatcher, Router: router, Sender: outbox, Janitor: j, Catalog: catalog,
		Notifier:     runtimeDiscardNotifier{},
		Banned:       func(int64) bool { return false },
		UserLanguage: func(int64) string { return "" }, Erasure: gate, Metrics: set, Purgers: []contract.ChatPurger{registry},
		Now: h.now, BotID: runtimeBotID, BotUsername: "ExampleGuardBot", AcceptNewChats: true, PurgeLeaveEvery: retryEvery,
	})
	if err != nil {
		t.Fatal(err)
	}
	seedRows := purgeRecoveryHook{"seed", func(ctx context.Context) error {
		if !seed {
			return nil
		}
		return db.WriteWait(ctx, func(tx *sql.Tx) error {
			now := h.now().Unix()
			if _, err := tx.Exec(`INSERT INTO chats (chat_id, type, title, state, bot_rights, owner_id, added_at,
				updated_at, ever_active, member_event_date, member_event_update_id)
				VALUES (?, 'channel', 'Initial title', 'active', ?, 81, ?, ?, 1, ?, 1)`, id, InviteUsers, now, now, now); err != nil {
				return err
			}
			_, err := tx.Exec(`INSERT INTO chat_settings (chat_id, feature, version, rev, data, etag, updated_at)
				VALUES (?, 'general', 1, 1, ?, 'saved', ?)`, id, purgeSavedSettings, now)
			return err
		})
	}}
	started := make(chan struct{})
	ready := purgeRecoveryHook{"ready", func(context.Context) error { close(started); return nil }}
	ctx, cancel := context.WithCancel(t.Context())
	stopped := make(chan error, 1)
	go func() { stopped <- runner.Run(ctx, db, seedRows, dispatcher, outbox, registry, h.chats, j, ready) }()
	select {
	case <-started:
	case err := <-stopped:
		cancel()
		t.Fatalf("start purge recovery runner: %v", err)
	case <-time.After(runtimeWait):
		cancel()
		t.Fatal("timed out starting purge recovery runner")
	}
	stop := sync.OnceFunc(func() {
		cancel()
		if err := runtimeReceive(t, stopped); err != nil {
			t.Fatalf("stop purge recovery runner: %v", err)
		}
	})
	t.Cleanup(stop)
	return h, stop
}

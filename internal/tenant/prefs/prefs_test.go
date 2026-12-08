package prefs_test

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/VictoriaMetrics/metrics"

	"github.com/INKCR0W/yabot/internal/platform/obs"
	"github.com/INKCR0W/yabot/internal/platform/store"
	"github.com/INKCR0W/yabot/internal/tenant/erasure"
	"github.com/INKCR0W/yabot/internal/tenant/prefs"
)

func TestLanguagePersistsAndPreloads(t *testing.T) {
	db := openStore(t, storeDir(t))
	gate := erasure.New()
	preferences := startPrefs(t, db, gate)

	for _, tc := range []struct {
		name, input, want string
		wantErr           error
	}{
		{name: "set Chinese", input: "zh", want: "zh"},
		{name: "reject invalid language", input: "zh-Hans", want: "zh", wantErr: prefs.ErrInvalidLanguage},
		{name: "set English", input: "en", want: "en"},
		{name: "follow Telegram", input: "", want: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := preferences.SetLanguage(t.Context(), 42, tc.input); !errors.Is(err, tc.wantErr) {
				t.Fatalf("SetLanguage = %v, want %v", err, tc.wantErr)
			}
			assertLanguage(t, preferences, 42, tc.want)
			if got := persistedLanguage(t, db, 42); got != tc.want {
				t.Errorf("persisted language = %q, want %q", got, tc.want)
			}
			assertLanguage(t, startPrefs(t, db, gate), 42, tc.want)
		})
	}
}

func TestWriteFailureKeepsCommittedPreference(t *testing.T) {
	db := openStore(t, storeDir(t))
	preferences := startPrefs(t, db, erasure.New())
	setLanguage(t, preferences, 42, "zh")
	err := db.WriteWait(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.Exec(`CREATE TRIGGER reject_preference BEFORE UPDATE ON user_prefs
			BEGIN SELECT RAISE(ABORT, 'test write failure'); END`)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}

	err = preferences.SetLanguage(t.Context(), 42, "en")
	if _, ok := errors.AsType[*store.OpError](err); !ok {
		t.Fatalf("SetLanguage = %v, want a rolled-back store operation", err)
	}
	assertLanguage(t, preferences, 42, "zh")
	if got := persistedLanguage(t, db, 42); got != "zh" {
		t.Errorf("persisted language = %q, want zh", got)
	}
}

func TestDeleteUserRemovesOnlyTheirPreference(t *testing.T) {
	db := openStore(t, storeDir(t))
	gate := erasure.New()
	preferences := startPrefs(t, db, gate)
	setLanguage(t, preferences, 42, "zh")
	setLanguage(t, preferences, 43, "en")

	end := gate.Begin(42)
	defer end()
	for range 2 {
		if err := preferences.DeleteUser(t.Context(), 42); err != nil {
			t.Fatal(err)
		}
	}
	assertLanguage(t, preferences, 42, "")
	assertLanguage(t, preferences, 43, "en")
	if got := persistedLanguage(t, db, 42); got != "" {
		t.Errorf("erased user's persisted language = %q, want no row", got)
	}
	if got := persistedLanguage(t, db, 43); got != "en" {
		t.Errorf("other user's persisted language = %q, want en", got)
	}
}

func TestSetLanguageRejectsWritesDuringErasure(t *testing.T) {
	db := openStore(t, storeDir(t))
	gate := erasure.New()
	preferences := startPrefs(t, db, gate)
	end := gate.Begin(42)
	defer end()

	if err := preferences.SetLanguage(t.Context(), 42, "zh"); !errors.Is(err, prefs.ErrErasing) {
		t.Fatalf("SetLanguage during erasure = %v, want %v", err, prefs.ErrErasing)
	}
	assertLanguage(t, preferences, 42, "")
	end()
	setLanguage(t, preferences, 42, "en")
	assertLanguage(t, preferences, 42, "en")
}

func TestCanceledEraseWaitsForAcceptedWrite(t *testing.T) {
	dir := storeDir(t)
	synctest.Test(t, func(t *testing.T) {
		db := openStore(t, dir)
		gate := erasure.New()
		setLanguage(t, startPrefs(t, db, gate), 42, "zh")

		committed, callback := make(chan struct{}), make(chan struct{})
		release := sync.OnceFunc(func() { close(callback) })
		defer release()
		preferences := startPrefs(t, pausedCallback{db, committed, callback}, gate)
		end := gate.Begin(42)
		defer end()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- preferences.DeleteUser(ctx, 42) }()
		select {
		case <-committed:
		case err := <-done:
			t.Fatalf("DeleteUser returned before commit: %v", err)
		}

		cancel()
		synctest.Wait()
		select {
		case err := <-done:
			t.Fatalf("DeleteUser returned before its completion callback: %v", err)
		default:
		}
		release()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		assertLanguage(t, preferences, 42, "")
	})
}

func TestSetLanguageQueuedBeforeErasureIsRejected(t *testing.T) {
	db := openStore(t, storeDir(t))
	gate := erasure.New()
	entered, release := make(chan struct{}), make(chan struct{})
	preferences := startPrefs(t, &pausedFirstWrite{Store: db, entered: entered, release: release}, gate)

	done := make(chan error, 1)
	go func() { done <- preferences.SetLanguage(t.Context(), 42, "zh") }()
	<-entered
	end := gate.Begin(42)
	if err := preferences.DeleteUser(t.Context(), 42); err != nil {
		t.Fatal(err)
	}
	end()
	close(release)

	if err := <-done; !errors.Is(err, prefs.ErrErasing) {
		t.Fatalf("SetLanguage = %v, want %v", err, prefs.ErrErasing)
	}
	assertLanguage(t, preferences, 42, "")
	if got := persistedLanguage(t, db, 42); got != "" {
		t.Errorf("persisted language = %q, want no row", got)
	}
}

// pausedFirstWrite holds the first write before it reaches the queue.
type pausedFirstWrite struct {
	*store.Store
	held    atomic.Bool
	entered chan<- struct{}
	release <-chan struct{}
}

func (p *pausedFirstWrite) Write(op store.Op, done func(error)) error {
	if p.held.CompareAndSwap(false, true) {
		close(p.entered)
		<-p.release
	}
	return p.Store.Write(op, done)
}

type pausedCallback struct {
	*store.Store
	committed chan<- struct{}
	callback  <-chan struct{}
}

func (p pausedCallback) Write(op store.Op, done func(error)) error {
	return p.Store.Write(op, func(err error) {
		close(p.committed)
		<-p.callback
		done(err)
	})
}

func TestConcurrentLanguageReadsAndWritesMatchStore(t *testing.T) {
	db := openStore(t, storeDir(t))
	preferences := startPrefs(t, db, erasure.New())
	setLanguage(t, preferences, 42, "en")

	var workers sync.WaitGroup
	start := make(chan struct{})
	for _, lang := range []string{"zh", "en"} {
		workers.Go(func() {
			<-start
			for range 25 {
				if err := preferences.SetLanguage(t.Context(), 42, lang); err != nil {
					t.Errorf("SetLanguage = %v", err)
					return
				}
			}
		})
	}
	workers.Go(func() {
		<-start
		for range 100 {
			if got := preferences.Language(42); got != "en" && got != "zh" {
				t.Errorf("Language = %q, want en or zh", got)
				return
			}
		}
	})
	close(start)
	workers.Wait()
	assertLanguage(t, preferences, 42, persistedLanguage(t, db, 42))
}

func storeDir(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "store")
	if runtime.GOOS == "windows" {
		t.Cleanup(func() {
			// SQLite sidecar deletion may still be pending after the store closes.
			deadline := time.Now().Add(2 * time.Second)
			for {
				err := os.RemoveAll(dir)
				if err == nil {
					return
				}
				if time.Now().After(deadline) {
					t.Errorf("remove SQLite test data: %v", err)
					return
				}
				time.Sleep(10 * time.Millisecond)
			}
		})
	}
	return dir
}

func openStore(t *testing.T, dir string) *store.Store {
	t.Helper()
	db, err := store.Open(t.Context(), store.Deps{
		Dir: dir, CacheKiB: 8000, WriteQueue: 8, CheckpointInterval: time.Hour, BackupKeep: 1,
		Metrics: metrics.NewSet(), Health: obs.NewHealth(),
		Fatal: func(component string, err error) { t.Errorf("%s fatal: %v", component, err) },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Stop(context.Background()); err != nil {
			t.Error(err)
		}
	})
	if err := db.Migrate(t.Context(), prefs.Migrations()); err != nil {
		t.Fatal(err)
	}
	if err := db.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	return db
}

func startPrefs(t *testing.T, db interface {
	Read() *sql.DB
	Write(store.Op, func(error)) error
}, gate *erasure.Gate) *prefs.Prefs {
	t.Helper()
	preferences, err := prefs.New(prefs.Deps{Store: db, Erasure: gate})
	if err != nil {
		t.Fatal(err)
	}
	if err := preferences.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	return preferences
}

func setLanguage(t *testing.T, preferences *prefs.Prefs, userID int64, lang string) {
	t.Helper()
	if err := preferences.SetLanguage(t.Context(), userID, lang); err != nil {
		t.Fatal(err)
	}
}

func assertLanguage(t *testing.T, preferences *prefs.Prefs, userID int64, want string) {
	t.Helper()
	if got := preferences.Language(userID); got != want {
		t.Errorf("Language(%d) = %q, want %q", userID, got, want)
	}
}

func persistedLanguage(t *testing.T, db *store.Store, userID int64) string {
	t.Helper()
	var lang string
	err := db.Read().QueryRowContext(t.Context(), `SELECT language FROM user_prefs WHERE user_id = ?`, userID).Scan(&lang)
	if errors.Is(err, sql.ErrNoRows) {
		return ""
	}
	if err != nil {
		t.Fatal(err)
	}
	if lang == "" {
		t.Errorf("persisted an empty language row for user %d", userID)
	}
	return lang
}

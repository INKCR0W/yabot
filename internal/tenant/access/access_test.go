package access

import (
	"context"
	"encoding/json"
	"log/slog"
	"slices"
	"testing"
	"time"

	"github.com/VictoriaMetrics/metrics"

	"github.com/INKCR0W/yabot/internal/platform/i18n"
	"github.com/INKCR0W/yabot/internal/platform/janitor"
	"github.com/INKCR0W/yabot/internal/platform/obs"
	"github.com/INKCR0W/yabot/internal/platform/store"
	"github.com/INKCR0W/yabot/internal/platform/store/storetest"
	"github.com/INKCR0W/yabot/internal/tenant/erasure"
	"github.com/INKCR0W/yabot/internal/tenant/peerlist"
	"github.com/INKCR0W/yabot/internal/tenant/settings"
)

const testChat = -100

type fixture struct {
	*Access
	t        *testing.T
	registry *settings.Registry
	lists    *peerlist.Lists
	gate     *erasure.Gate
	etag     string
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	ctx := t.Context()
	db, err := store.Open(ctx, store.Deps{
		Dir: storetest.TempDir(t), CacheKiB: 8000, WriteQueue: 8, CheckpointInterval: time.Hour, BackupKeep: 1,
		Metrics: metrics.NewSet(), Health: obs.NewHealth(), Fatal: func(name string, err error) { t.Errorf("%s: %v", name, err) },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Stop(context.Background()); err != nil {
			t.Error(err)
		}
	})
	if err := db.Migrate(ctx, peerlist.Migrations(), settings.Migrations()); err != nil {
		t.Fatal(err)
	}
	if err := db.Start(ctx); err != nil {
		t.Fatal(err)
	}
	catalog, gate := i18n.New(i18n.Deps{}), erasure.New()
	registry, err := settings.New(settings.Deps{
		Store: db, Catalog: catalog, Janitor: janitor.New(janitor.Deps{}), Erasure: gate, AuditRetention: time.Hour,
	})
	if err != nil {
		t.Fatal(err)
	}
	lists, err := peerlist.New(peerlist.Deps{Store: db})
	if err != nil {
		t.Fatal(err)
	}
	a, err := New(Deps{Lists: lists, Erasure: gate, Log: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.RegisterSettings(registry, catalog); err != nil {
		t.Fatal(err)
	}
	for _, start := range []func(context.Context) error{registry.Start, lists.Start} {
		if err := start(ctx); err != nil {
			t.Fatal(err)
		}
	}
	return &fixture{Access: a, t: t, registry: registry, lists: lists, gate: gate, etag: `"0"`}
}

func always() bool { return true }

func (f *fixture) open(who string) {
	f.t.Helper()
	result, err := f.settings.Patch(f.t.Context(), testChat, settings.Actor{}, map[string]json.RawMessage{"who": json.RawMessage(`"` + who + `"`)}, f.etag, always)
	if err != nil {
		f.t.Fatal(err)
	}
	f.etag = result.ETag
}

// observe reports admins and waits for the write behind it.
func (f *fixture) observe(mark erasure.Mark, valid func() bool, admins ...int64) {
	f.t.Helper()
	f.ObserveAdmins(testChat, admins, mark, valid)
	if _, err := f.lists.Remove(f.t.Context(), peerlist.Operators, -1, 1, nil); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) assertBasis(userID int64, want Basis) {
	f.t.Helper()
	if got := f.Basis(testChat, userID); got != want {
		f.t.Errorf("basis of %d = %d, want %d", userID, got, want)
	}
	if got := slices.Contains(f.ChatsOf(userID), testChat); got != (want != None) {
		f.t.Errorf("chats of %d = %v, want the chat listed only with a basis", userID, f.ChatsOf(userID))
	}
}

func TestAdministratorsCountOnlyWhileTheGroupIsOpenToThem(t *testing.T) {
	f := newFixture(t)
	f.observe(f.gate.Mark(), always, 5, 6)
	if got := f.lists.Count(peerlist.Admins, testChat); got != 0 {
		t.Errorf("stored administrators of a group for the owner only = %d, want none", got)
	}
	f.assertBasis(5, None)

	f.open(whoAdmins)
	f.assertBasis(5, None)
	f.observe(f.gate.Mark(), always, 5, 6)
	f.assertBasis(5, Admin)
	f.observe(f.gate.Mark(), always, 6, 7)
	f.assertBasis(5, None)
	f.assertBasis(7, Admin)
	f.observe(f.gate.Mark(), func() bool { return false }, 5)
	f.assertBasis(5, None)
	f.assertBasis(7, Admin)

	// Closing takes effect before the stored administrators are gone.
	f.open(whoOwner)
	f.assertBasis(7, None)
	f.observe(f.gate.Mark(), always, 6, 7)
	if got := f.lists.Count(peerlist.Admins, testChat); got != 0 {
		t.Errorf("stored administrators after closing = %d, want none", got)
	}
}

func TestAllowlistDoesNotDependOnTheSetting(t *testing.T) {
	f := newFixture(t)
	if err := f.lists.Add(t.Context(), peerlist.Managers, testChat, 5, nil); err != nil {
		t.Fatal(err)
	}
	f.assertBasis(5, Listed)
	f.open(whoAdmins)
	f.observe(f.gate.Mark(), always, 5)
	f.assertBasis(5, Listed)
	if got := f.ChatsOf(5); len(got) != 1 {
		t.Errorf("chats of a listed administrator = %v, want one entry", got)
	}
}

func TestErasedAdministratorIsNotRestoredByAnEarlierReport(t *testing.T) {
	f := newFixture(t)
	f.open(whoAdmins)
	f.observe(f.gate.Mark(), always, 5, 6)
	mark := f.gate.Mark()
	end := f.gate.Begin(5)
	if err := f.lists.DeleteUser(t.Context(), 5); err != nil {
		t.Fatal(err)
	}
	end()
	f.assertBasis(5, None)
	f.observe(mark, always, 5, 6)
	f.assertBasis(5, None)
	f.assertBasis(6, Admin)
	f.observe(f.gate.Mark(), always, 5, 6)
	f.assertBasis(5, Admin)
}

func TestAccessIsNotCopied(t *testing.T) {
	f := newFixture(t)
	f.open(whoAdmins)
	if err := f.registry.Copy(t.Context(), testChat, testChat-1, settings.Actor{}, always); err != nil {
		t.Fatal(err)
	}
	if got := f.settings.Get(testChat - 1).Who; got != whoOwner {
		t.Errorf("access of the target group = %s, want it unchanged", got)
	}
}

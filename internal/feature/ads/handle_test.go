package ads

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/a0love/yabot/internal/tenant/contract"
	"github.com/a0love/yabot/internal/tenant/moderation"
	"github.com/a0love/yabot/internal/tenant/peerlist"
)

const stateRow = `SELECT message_state || ' ' || member_state || ' ' || dismissed FROM ad_records WHERE chat_id = -100500`

// recorded returns a fixture with one record that nothing was done about, and its ID.
func recorded(t *testing.T) (*fixture, int64) {
	t.Helper()
	f := newFixture(t)
	f.insert(insertFor(group, 1, start))
	records, _, err := f.ads.AdRecords(t.Context(), group, contract.AdQuery{Limit: 1})
	if err != nil || len(records) != 1 {
		t.Fatalf("AdRecords = %v, %v", records, err)
	}
	return f, records[0].ID
}

const handlerID int64 = 7009

func always() bool { return true }

func byAdmin() int64 { return handlerID }

// handle does the action and checks that the returned record is the stored one.
func (f *fixture) handle(id int64, action contract.AdAction) (outcome string) {
	f.t.Helper()
	got, outcome, err := f.ads.HandleAd(f.t.Context(), group, id, action, always, byAdmin)
	if err != nil {
		f.t.Fatalf("%s = %v", action, err)
	}
	stored, _, err := f.ads.AdRecord(f.t.Context(), group, id)
	if err != nil {
		f.t.Fatal(err)
	}
	if outcome != string(moderation.TargetAdmin) {
		got.HandledBy = handlerID
	}
	if got != stored {
		f.t.Errorf("%s returned %+v, stored is %+v", action, got, stored)
	}
	return outcome
}

func TestHandleDelete(t *testing.T) {
	f, id := recorded(t)
	f.telegram.deleteReply = `{"ok":false,"error_code":400,"description":"Bad Request: message can't be deleted"}`
	f.handle(id, contract.DeleteAd)
	requireEqual(t, "after a failure", f.rows(stateRow), []string{"failed none 0"})
	f.telegram.deleteReply = ""
	f.clock.advance(48*time.Hour - time.Second)
	f.handle(id, contract.DeleteAd)
	requireEqual(t, "after success", f.rows(stateRow), []string{"deleted none 0"})
	f.clock.advance(time.Second)
	if _, _, err := f.ads.HandleAd(t.Context(), group, id, contract.DeleteAd, always, byAdmin); !errors.Is(err, contract.ErrAdTooOld) {
		t.Errorf("deleting an old message = %v, want ErrAdTooOld", err)
	}
	requireEqual(t, "deleted", f.telegram.deleted, []string{"-100500 1", "-100500 1"})
}

func TestHandleBan(t *testing.T) {
	for name, test := range map[string]struct {
		age           time.Duration
		outcome       moderation.Outcome
		want          string
		deletes, bans bool
	}{
		"new message":        {0, moderation.Removed, "deleted banned 0", true, true},
		"old message":        {48 * time.Hour, moderation.Removed, "kept banned 0", false, true},
		"sender not removed": {0, moderation.NotRemoved, "deleted failed 0", true, true},
		"sender is an admin": {0, moderation.TargetAdmin, "kept none 0", false, false},
	} {
		t.Run(name, func(t *testing.T) {
			f, id := recorded(t)
			f.clock.advance(test.age)
			f.moderation.outcome = test.outcome
			if outcome := f.handle(id, contract.BanAdSender); outcome != string(test.outcome) {
				t.Errorf("outcome = %q, want %q", outcome, test.outcome)
			}
			requireEqual(t, "record", f.rows(stateRow), []string{test.want})
			if deleted, banned := len(f.telegram.deleted) > 0, len(f.moderation.blacklisted()) > 0; deleted != test.deletes || banned != test.bans {
				t.Errorf("deleted %t and banned %t, want %t and %t", deleted, banned, test.deletes, test.bans)
			}
		})
	}
	t.Run("message was deleted before", func(t *testing.T) {
		f, id := recorded(t)
		f.handle(id, contract.DeleteAd)
		f.handle(id, contract.BanAdSender)
		requireEqual(t, "deleted", f.telegram.deleted, []string{"-100500 1"})
		requireEqual(t, "record", f.rows(stateRow), []string{"deleted banned 0"})
	})
	t.Run("blacklist is full", func(t *testing.T) {
		f, id := recorded(t)
		f.moderation.err = peerlist.ErrFull
		if _, _, err := f.ads.HandleAd(t.Context(), group, id, contract.BanAdSender, always, byAdmin); !errors.Is(err, peerlist.ErrFull) {
			t.Errorf("HandleAd = %v, want ErrFull", err)
		}
		requireEqual(t, "record", f.rows(stateRow), []string{"kept none 0"})
	})
}

func TestABanThatDoesNotHappenKeepsTheExemption(t *testing.T) {
	f, id := recorded(t)
	f.handle(id, contract.DismissAd)
	f.moderation.outcome = moderation.TargetAdmin
	f.handle(id, contract.BanAdSender)
	f.moderation.err = peerlist.ErrFull
	if _, _, err := f.ads.HandleAd(t.Context(), group, id, contract.BanAdSender, always, byAdmin); !errors.Is(err, peerlist.ErrFull) {
		t.Errorf("HandleAd = %v, want ErrFull", err)
	}
	f.settle()
	requireEqual(t, "exempt", f.rows(exemptRows), []string{fmt.Sprint(group, " ", newcomer)})
	requireEqual(t, "record", f.rows(stateRow), []string{"kept none 1"})
}

func TestHandleDismiss(t *testing.T) {
	f := newFixture(t)
	f.configure(group, `{"on_ad":"ban"}`)
	f.say(group, newcomer, "buy")
	f.settle()
	requireEqual(t, "blacklist", f.moderation.blacklisted(), []string{fmt.Sprint(group, " ", newcomer)})
	records, _, err := f.ads.AdRecords(t.Context(), group, contract.AdQuery{Limit: 1})
	if err != nil {
		t.Fatal(err)
	}
	release := f.held("one")
	f.say(group, newcomer, "queued")
	f.handle(records[0].ID, contract.DismissAd)
	release()
	f.say(group, newcomer, "later")
	f.settle()
	requireEqual(t, "checked", f.classifier.texts(), []string{"buy", "one"})
	requireEqual(t, "exempt", f.rows(exemptRows), []string{fmt.Sprint(group, " ", newcomer)})
	requireEqual(t, "blacklist", f.moderation.blacklisted(), nil)
	requireEqual(t, "record", f.rows(stateRow), []string{"deleted none 1"})

	f.handle(records[0].ID, contract.BanAdSender)
	requireEqual(t, "record after another decision", f.rows(stateRow), []string{"deleted banned 0"})
	f.settle()
	requireEqual(t, "exempt after a ban", f.rows(exemptRows), nil)
	f.handle(records[0].ID, contract.DismissAd)
	f.telegram.deleteReply = `{"ok":false,"error_code":400,"description":"Bad Request: message can't be deleted"}`
	f.handle(records[0].ID, contract.DeleteAd)
	requireEqual(t, "record after a failed deletion", f.rows(stateRow), []string{"failed none 0"})
	f.say(group, newcomer, "checked again")
	f.settle()
	requireEqual(t, "exempt after a failed deletion", f.rows(exemptRows), nil)
	requireEqual(t, "checked after a failed deletion", f.classifier.texts(), []string{"buy", "one", "checked again"})
}

func TestAnExemptionLeftInTheDatabaseEndsToo(t *testing.T) {
	f, id := recorded(t)
	if err := f.db.WriteWait(t.Context(), saveExemption(keyOf(group, newcomer))); err != nil { // As after a failed write.
		t.Fatal(err)
	}
	f.handle(id, contract.DeleteAd)
	f.settle()
	requireEqual(t, "exempt", f.rows(exemptRows), nil)
}

func TestDismissingDoesNotBringBackDeletedData(t *testing.T) {
	f, id := recorded(t)
	erase := func() bool {
		end := f.gate.Begin(newcomer)
		defer end()
		if err := f.ads.DeleteUser(t.Context(), newcomer); err != nil {
			t.Error(err)
		}
		return true
	}
	if _, _, err := f.ads.HandleAd(t.Context(), group, id, contract.DismissAd, erase, byAdmin); err != nil {
		t.Fatal(err)
	}
	f.settle()
	requireEqual(t, "exempt", f.rows(exemptRows), nil)
	requireEqual(t, "records", f.rows(stateRow), nil)
}

func TestHandlingIsRecordedAfterTheRequestIsCanceled(t *testing.T) {
	f, id := recorded(t)
	ctx, cancel := context.WithCancel(t.Context())
	f.telegram.onDelete = cancel
	if _, _, err := f.ads.HandleAd(ctx, group, id, contract.BanAdSender, always, byAdmin); err != nil {
		t.Fatal(err)
	}
	requireEqual(t, "member", f.rows(`SELECT member_state FROM ad_records`), []string{"banned"})
}

func TestTheLastHandlerIsRecorded(t *testing.T) {
	f, id := recorded(t)
	f.handle(id, contract.DeleteAd)
	for _, test := range []struct {
		outcome moderation.Outcome
		by      int64
		want    string
	}{{moderation.TargetAdmin, 7010, "7009"}, {moderation.Removed, 7010, "7010"}, {moderation.Removed, 0, "0"}} {
		f.moderation.outcome = test.outcome
		if _, _, err := f.ads.HandleAd(t.Context(), group, id, contract.BanAdSender, always, func() int64 { return test.by }); err != nil {
			t.Fatal(err)
		}
		requireEqual(t, "handler", f.rows(`SELECT CAST(handled_by AS TEXT) FROM ad_records`), []string{test.want})
	}
}

func TestTheHandlerIsAskedForWhenTheRecordIsWritten(t *testing.T) {
	t.Parallel() // It waits until the action gives up on the write.
	f, id := recorded(t)
	f.handle(id, contract.DismissAd)
	busy, release := make(chan struct{}), make(chan struct{})
	f.telegram.onDelete = func() {
		if err := f.db.Write(func(*sql.Tx) error {
			close(busy)
			<-release
			return nil
		}, func(error) {}); err != nil {
			t.Error(err)
		}
		<-busy
	}
	by := handlerID
	if _, _, err := f.ads.HandleAd(t.Context(), group, id, contract.BanAdSender, always, func() int64 { return by }); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("HandleAd = %v, want DeadlineExceeded", err)
	}
	by = 0
	close(release)
	f.settle()
	requireEqual(t, "record", f.rows(`SELECT message_state || ' ' || handled_by FROM ad_records`), []string{"deleted 0"})
	requireEqual(t, "exempt", f.rows(exemptRows), nil)
}

func TestHandleChecksTheChatAndTheCaller(t *testing.T) {
	f, id := recorded(t)
	for _, action := range []contract.AdAction{contract.DeleteAd, contract.BanAdSender, contract.DismissAd} {
		if _, _, err := f.ads.HandleAd(t.Context(), otherGroup, id, action, always, byAdmin); !errors.Is(err, contract.ErrNoAdRecord) {
			t.Errorf("%s from another chat = %v, want ErrNoAdRecord", action, err)
		}
		if _, _, err := f.ads.HandleAd(t.Context(), group, id, action, func() bool { return false }, byAdmin); !errors.Is(err, peerlist.ErrStale) {
			t.Errorf("%s without the right to = %v, want ErrStale", action, err)
		}
	}
	requireEqual(t, "record", f.rows(stateRow), []string{"kept none 0"})
	requireEqual(t, "deleted", f.telegram.deleted, nil)
	requireEqual(t, "blacklist", f.moderation.blacklisted(), nil)
}

func TestHandlersWhoDeleteTheirDataAreForgotten(t *testing.T) {
	f := newFixture(t)
	f.insert(insertFor(group, 1, start), insertFor(otherGroup, 2, start), insertFor(group, 3, start), insertFor(group, 4, start))
	if err := f.db.WriteWait(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.Exec(`UPDATE ad_records SET handled_by = CASE message_id WHEN 3 THEN 7010 WHEN 4 THEN 0 ELSE ? END`, handlerID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.ads.DeleteUser(t.Context(), handlerID); err != nil {
		t.Fatal(err)
	}
	requireEqual(t, "handlers", f.rows(`SELECT message_id || ' ' || handled_by FROM ad_records ORDER BY message_id`), []string{"1 0", "2 0", "3 7010", "4 0"})
}

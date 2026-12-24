package ads

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/INKCR0W/yabot/internal/tenant/contract"
	"github.com/INKCR0W/yabot/internal/tenant/moderation"
	"github.com/INKCR0W/yabot/internal/tenant/peerlist"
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

func always() bool { return true }

// handle does the action and checks that the returned record is the stored one.
func (f *fixture) handle(id int64, action contract.AdAction) (outcome string) {
	f.t.Helper()
	got, outcome, err := f.ads.HandleAd(f.t.Context(), group, id, action, always)
	if err != nil {
		f.t.Fatalf("%s = %v", action, err)
	}
	if stored, _, err := f.ads.AdRecord(f.t.Context(), group, id); err != nil || got != stored {
		f.t.Errorf("%s returned %+v, stored is %+v, %v", action, got, stored, err)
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
	if _, _, err := f.ads.HandleAd(t.Context(), group, id, contract.DeleteAd, always); !errors.Is(err, contract.ErrAdTooOld) {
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
		if _, _, err := f.ads.HandleAd(t.Context(), group, id, contract.BanAdSender, always); !errors.Is(err, peerlist.ErrFull) {
			t.Errorf("HandleAd = %v, want ErrFull", err)
		}
		requireEqual(t, "record", f.rows(stateRow), []string{"kept none 0"})
	})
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
	requireEqual(t, "passed", f.rows(passedRows), []string{fmt.Sprint(group, " ", newcomer)})
	requireEqual(t, "blacklist", f.moderation.blacklisted(), nil)
	requireEqual(t, "record", f.rows(stateRow), []string{"deleted none 1"})

	f.handle(records[0].ID, contract.BanAdSender)
	requireEqual(t, "record after another decision", f.rows(stateRow), []string{"deleted banned 0"})
	f.handle(records[0].ID, contract.DismissAd)
	f.handle(records[0].ID, contract.DeleteAd)
	requireEqual(t, "record after a deletion", f.rows(stateRow), []string{"deleted none 0"})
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
	if _, _, err := f.ads.HandleAd(t.Context(), group, id, contract.DismissAd, erase); err != nil {
		t.Fatal(err)
	}
	f.settle()
	requireEqual(t, "passed", f.rows(passedRows), nil)
	requireEqual(t, "records", f.rows(stateRow), nil)
}

func TestHandlingIsRecordedAfterTheRequestIsCanceled(t *testing.T) {
	f, id := recorded(t)
	ctx, cancel := context.WithCancel(t.Context())
	f.telegram.onDelete = cancel
	if _, _, err := f.ads.HandleAd(ctx, group, id, contract.BanAdSender, always); err != nil {
		t.Fatal(err)
	}
	requireEqual(t, "member", f.rows(`SELECT member_state FROM ad_records`), []string{"banned"})
}

func TestHandleChecksTheChatAndTheCaller(t *testing.T) {
	f, id := recorded(t)
	for _, action := range []contract.AdAction{contract.DeleteAd, contract.BanAdSender, contract.DismissAd} {
		if _, _, err := f.ads.HandleAd(t.Context(), otherGroup, id, action, always); !errors.Is(err, contract.ErrNoAdRecord) {
			t.Errorf("%s from another chat = %v, want ErrNoAdRecord", action, err)
		}
		if _, _, err := f.ads.HandleAd(t.Context(), group, id, action, func() bool { return false }); !errors.Is(err, peerlist.ErrStale) {
			t.Errorf("%s without the right to = %v, want ErrStale", action, err)
		}
	}
	requireEqual(t, "record", f.rows(stateRow), []string{"kept none 0"})
	requireEqual(t, "deleted", f.telegram.deleted, nil)
	requireEqual(t, "blacklist", f.moderation.blacklisted(), nil)
}

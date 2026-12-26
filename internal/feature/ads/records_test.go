package ads

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/a0love/yabot/internal/platform/classifier"
	"github.com/a0love/yabot/internal/tenant/contract"
)

func (f *fixture) insert(records ...record) {
	f.t.Helper()
	if err := f.db.WriteWait(f.t.Context(), func(tx *sql.Tx) error {
		for _, r := range records {
			if err := insertRecord(r, func() bool { return true })(tx); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		f.t.Fatal(err)
	}
}

// list reads every page and returns the message IDs, which the records use as their text.
func (f *fixture) list(chatID int64, query contract.AdQuery) (pages []string) {
	f.t.Helper()
	for {
		records, next, err := f.ads.AdRecords(f.t.Context(), chatID, query)
		if err != nil {
			f.t.Fatal(err)
		}
		texts := make([]string, len(records))
		for i, r := range records {
			texts[i] = r.Text
		}
		pages = append(pages, strings.Join(texts, " "))
		if next == "" {
			return pages
		}
		query.Before = next
	}
}

func listed(chatID int64, id int, sentAt time.Time, found kind, userID int64, name, username string) record {
	r := insertFor(chatID, id, sentAt)
	r.text, r.kind, r.part, r.userID, r.name, r.username = fmt.Sprint(id), found, classifier.Name, userID, name, username
	return r
}

func TestRecordList(t *testing.T) {
	f := newFixture(t)
	f.insert(
		listed(group, 1, start.Add(time.Minute), ad, 7001, "Mika Lind", "mika_example"),
		listed(group, 2, start, ad, 7002, "Noor", ""),
		listed(group, 3, start, unsure, 7001, "Mika Lind", "mika_example"), // In the same second as the one before.
		listed(group, 4, start, adult, 7003, "小满", "sample_7001"),
		listed(group, 5, start.Add(-time.Minute), ad, 7001, "Mika Lind", "mika_example"),
		listed(otherGroup, 6, start, ad, 7001, "Mika Lind", "mika_example"),
	)
	for name, test := range map[string]struct {
		query contract.AdQuery
		want  []string
	}{
		"all":                    {contract.AdQuery{Limit: 10}, []string{"1 4 3 2 5"}},
		"pages split one second": {contract.AdQuery{Limit: 2}, []string{"1 4", "3 2", "5"}},
		"full last page":         {contract.AdQuery{Limit: 5}, []string{"1 4 3 2 5"}},
		"kind":                   {contract.AdQuery{Kind: "ad", Limit: 2}, []string{"1 2", "5"}},
		"name":                   {contract.AdQuery{Search: " mika ", Limit: 10}, []string{"1 3 5"}},
		"username":               {contract.AdQuery{Search: "@MIKA_EX", Limit: 10}, []string{"1 3 5"}},
		"user ID or username":    {contract.AdQuery{Search: "7001", Limit: 10}, []string{"1 4 3 5"}},
		"part of a user ID":      {contract.AdQuery{Search: "700", Limit: 10}, []string{"4"}},
		"kind and search":        {contract.AdQuery{Kind: "ad", Search: "mika", Limit: 1}, []string{"1", "5"}},
		"nothing":                {contract.AdQuery{Search: "%", Limit: 10}, []string{""}},
	} {
		t.Run(name, func(t *testing.T) { requireEqual(t, "pages", f.list(group, test.query), test.want) })
	}
	if _, _, err := f.ads.AdRecords(t.Context(), group, contract.AdQuery{Before: "1", Limit: 10}); !errors.Is(err, contract.ErrInvalidCursor) {
		t.Errorf("AdRecords with a malformed cursor = %v, want ErrInvalidCursor", err)
	}
}

func TestOneRecord(t *testing.T) {
	f := newFixture(t)
	f.insert(listed(group, 1, start, unsure, newcomer, "Mika Lind", "mika_example"))
	records, _, err := f.ads.AdRecords(t.Context(), group, contract.AdQuery{Limit: 1})
	if err != nil || len(records) != 1 {
		t.Fatalf("AdRecords = %v, %v", records, err)
	}
	want := contract.AdRecord{ID: records[0].ID, UserID: newcomer, MessageID: 1, Name: "Mika Lind", Username: "mika_example", Content: "text", Text: "1",
		SentAt: start.UTC(), Kind: "unsure", Part: "name", Source: "model", Message: "kept", Member: "none"}
	if records[0] != want {
		t.Errorf("listed record = %+v, want %+v", records[0], want)
	}
	if got, found, err := f.ads.AdRecord(t.Context(), group, want.ID); err != nil || !found || got != want {
		t.Errorf("AdRecord = %+v, %t, %v, want %+v", got, found, err, want)
	}
	for _, missing := range []struct{ chatID, id int64 }{{otherGroup, want.ID}, {group, want.ID + 1}} {
		if got, found, err := f.ads.AdRecord(t.Context(), missing.chatID, missing.id); err != nil || found {
			t.Errorf("AdRecord(%d, %d) = %+v, %t, %v, want nothing", missing.chatID, missing.id, got, found, err)
		}
	}
}

func TestAdsFromOneSender(t *testing.T) {
	f := newFixture(t)
	var want, got []string
	for i := range 21 { // Written in the opposite order, as after slow reviews.
		f.insert(listed(group, i, start.Add(-time.Duration(i)*time.Second), ad, newcomer, "Mika Lind", ""))
		if i < 20 {
			want = append(want, fmt.Sprint(i))
		}
	}
	later := start.Add(time.Hour)
	f.insert(listed(group, 100, later, ad, regular, "", ""), listed(otherGroup, 101, later, ad, newcomer, "", ""))
	records, err := f.ads.AdsFrom(t.Context(), group, newcomer)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range records {
		got = append(got, fmt.Sprint(r.MessageID))
	}
	requireEqual(t, "messages", got, want)
}

func TestAdsToday(t *testing.T) {
	f := newFixture(t)
	midnight := start.Add(8 * time.Hour) // The fixture's day is eight hours ahead of UTC, where it is still the day before.
	f.clock.advance(9 * time.Hour)
	for i, at := range []time.Time{midnight.Add(-time.Second), midnight, midnight.Add(time.Hour)} {
		f.insert(insertFor(group, i, at), insertFor(otherGroup, i, at))
	}
	if count, err := f.ads.AdsToday(t.Context(), group); err != nil || count != 2 {
		t.Errorf("AdsToday = %d, %v, want 2", count, err)
	}
}

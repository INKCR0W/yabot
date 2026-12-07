package maintainer_test

import (
	"database/sql"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestGlobalBlacklistPagesInSignedIDOrder(t *testing.T) {
	f := newFixture(t)
	answerChats(t, f, map[string]chatReply{
		"14": {200, `{"ok":true,"result":{"id":14,"type":"private","first_name":"Ann","last_name":"Lee","username":"ann"}}`},
		"15": {400, `{"ok":false,"error_code":400,"description":"Bad Request: chat not found"}`},
	})
	const firstID = -57
	if err := f.store.WriteWait(t.Context(), func(tx *sql.Tx) error {
		for id := firstID; id <= -10; id++ {
			if _, err := tx.Exec("INSERT INTO peer_lists VALUES ('blacklist', 0, ?, 17)", id); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"15", "-6", "14", "-7"} {
		assertJSON(t, f.request(t, "PUT", blacklistPath+"/"+id, "", maintainerID), 200, `{"ok":true}`)
	}

	type entry struct {
		ID       int64  `json:"id"`
		Title    string `json:"title"`
		Name     string `json:"name"`
		Username string `json:"username"`
		AddedAt  int64  `json:"added_at"`
	}
	type page struct {
		Entries []entry `json:"entries"`
		Next    *int64  `json:"next"`
	}
	response := f.request(t, "GET", blacklistPath, "", maintainerID)
	requireStatus(t, response, 200)
	first := decodeJSON[page](t, response)
	if len(first.Entries) != 50 || first.Next == nil || *first.Next != -6 {
		t.Fatalf("first page has %d entries and cursor %v", len(first.Entries), first.Next)
	}
	for i, got := range first.Entries[:48] {
		if want := (entry{ID: firstID + int64(i), AddedAt: 17}); got != want {
			t.Fatalf("entry %d = %+v, want %+v", i, got, want)
		}
	}
	seconds := f.now.Unix()
	if want := []entry{{-7, "Known <group>", "", "", seconds}, {-6, "", "", "", seconds}}; !reflect.DeepEqual(first.Entries[48:], want) {
		t.Fatalf("first page ends with %+v, want %+v", first.Entries[48:], want)
	}
	response = f.request(t, "GET", blacklistPath+"?after="+strconv.FormatInt(*first.Next, 10), "", maintainerID)
	requireStatus(t, response, 200)
	second := decodeJSON[page](t, response)
	want := []entry{{14, "", "Ann Lee", "ann", seconds}, {15, "", "", "", seconds}}
	if second.Next != nil || !reflect.DeepEqual(second.Entries, want) {
		t.Fatalf("second page = %+v, want entries %+v and null cursor", second, want)
	}
	assertJSON(t, f.request(t, "GET", blacklistPath+"?after=15", "", maintainerID), 200, `{"entries":[],"next":null}`)
	for _, record := range f.log.records {
		if strings.Contains(record, "Ann") || strings.Contains(record, "ann") {
			t.Errorf("log contains a listed name: %s", record)
		}
	}
}

func TestGlobalBlacklistParameterValidation(t *testing.T) {
	f := newFixture(t)
	for _, after := range []string{"", "oops", "0", "1.5", "9223372036854775808", "%zz", "1;"} {
		t.Run("after="+after, func(t *testing.T) {
			assertError(t, f.request(t, "GET", blacklistPath+"?after="+after, "", maintainerID), 400, "bad_request")
		})
	}
	for _, method := range []string{http.MethodPut, http.MethodDelete} {
		for _, id := range []string{"oops", "0", "1.5", "4503599627370496", "-4503599627370496", "-9223372036854775808"} {
			t.Run(method+"/"+id, func(t *testing.T) {
				assertError(t, f.request(t, method, blacklistPath+"/"+id, "", maintainerID), 400, "bad_request")
			})
		}
	}
	assertJSON(t, f.request(t, "GET", blacklistPath, "", maintainerID), 200, `{"entries":[],"next":null}`)
	if len(f.chats.evicted) != 0 {
		t.Errorf("invalid requests evicted %v", f.chats.evicted)
	}
}

func TestGlobalBlacklistWritesAreIdempotentAndEvictOnlyAddedChats(t *testing.T) {
	f := newFixture(t)
	f.chats.onEvict = func(id int64) {
		if !f.lists.Banned(id) {
			t.Errorf("chat %d was evicted before the ban was published", id)
		}
	}
	seconds := f.now.Unix()
	for _, tc := range []struct {
		method, id string
		evictions  int
	}{
		{"PUT", "-4503599627370495", 1},
		{"PUT", "4503599627370495", 1},
		{"PUT", "-4503599627370495", 2},
		{"PUT", "4503599627370495", 2},
		{"DELETE", "-4503599627370495", 2},
		{"DELETE", "-4503599627370495", 2},
		{"DELETE", "4503599627370495", 2},
		{"DELETE", "4503599627370495", 2},
	} {
		assertJSON(t, f.request(t, tc.method, blacklistPath+"/"+tc.id, "", maintainerID), 200, `{"ok":true}`)
		if len(f.chats.evicted) != tc.evictions {
			t.Fatalf("%s %s: evicted %v, want %d calls", tc.method, tc.id, f.chats.evicted, tc.evictions)
		}
		if tc.method == "PUT" {
			id, err := strconv.ParseInt(tc.id, 10, 64)
			if err != nil {
				t.Fatal(err)
			}
			var addedAt int64
			if err := f.store.Read().QueryRowContext(t.Context(), "SELECT added_at FROM peer_lists WHERE peer_id = ?", id).Scan(&addedAt); err != nil {
				t.Fatal(err)
			}
			want := seconds
			if id > 0 {
				want++
			}
			if addedAt != want {
				t.Fatalf("added_at = %d, want %d", addedAt, want)
			}
		}
		f.now = f.now.Add(time.Second)
	}
	assertJSON(t, f.request(t, "GET", blacklistPath, "", maintainerID), 200, `{"entries":[],"next":null}`)
}

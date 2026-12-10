package maintainer_test

import (
	"strconv"
	"strings"
	"testing"

	"github.com/INKCR0W/yabot/internal/platform/sender"
	"github.com/INKCR0W/yabot/internal/tenant/peerlist"
)

const namesPath = basePath + "/names?ids="

func TestNamesLookUpOnlyGloballyBlacklistedUsers(t *testing.T) {
	f := newFixture(t)
	calls := answerChats(t, f, sender.Background, map[string]chatReply{
		"14": {200, `{"ok":true,"result":{"id":14,"type":"private","first_name":"Ann","last_name":"Lee","username":"ann"}}`},
		"15": {400, `{"ok":false,"error_code":400,"description":"Bad Request: chat not found"}`},
	})
	for _, entry := range []struct {
		chatID, peer int64
	}{{peerlist.Global, 14}, {peerlist.Global, 15}, {peerlist.Global, -7}, {-7, 16}} {
		if err := f.lists.Add(t.Context(), peerlist.Blacklist, entry.chatID, entry.peer, nil); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.lists.Add(t.Context(), peerlist.Operators, -7, 17, nil); err != nil {
		t.Fatal(err)
	}
	assertJSON(t, f.request(t, "GET", namesPath+"16,14,7,15,17", "", maintainerID), 200, `{"names":[
		{"id":16,"name":"","username":""},
		{"id":14,"name":"Ann Lee","username":"ann"},
		{"id":7,"name":"","username":""},
		{"id":15,"name":"","username":""},
		{"id":17,"name":"","username":""}
	]}`)
	if got := calls.Load(); got != 2 {
		t.Errorf("Telegram calls = %d, want one per globally blacklisted user", got)
	}
	for _, record := range f.log.records {
		if strings.Contains(record, "Ann") || strings.Contains(record, "ann") {
			t.Errorf("log contains a looked-up name: %s", record)
		}
	}
}

func TestNamesRejectInvalidIDs(t *testing.T) {
	f := newFixture(t)
	tooMany := make([]string, peerlist.MaxNameIDs+1)
	for i := range tooMany {
		tooMany[i] = strconv.Itoa(i + 10)
	}
	for _, query := range []string{
		"", "a", "0", "-7", "1.5", "4503599627370496", "1,1", "1,", ",1", "1;2", "1&ids=2", "%zz", strings.Join(tooMany, ","),
	} {
		t.Run(query, func(t *testing.T) {
			assertError(t, f.request(t, "GET", namesPath+query, "", maintainerID), 400, "bad_request")
		})
	}
	assertError(t, f.request(t, "GET", basePath+"/names", "", maintainerID), 400, "bad_request")
	// The fixture sender fails the test on any Telegram request.
	assertJSON(t, f.request(t, "GET", namesPath+strings.Join(tooMany[1:], ","), "", maintainerID), 200,
		`{"names":[`+namesJSON(tooMany[1:])+`]}`)
}

func namesJSON(ids []string) string {
	entries := make([]string, len(ids))
	for i, id := range ids {
		entries[i] = `{"id":` + id + `,"name":"","username":""}`
	}
	return strings.Join(entries, ",")
}

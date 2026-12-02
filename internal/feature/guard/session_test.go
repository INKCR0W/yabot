package guard

import (
	"encoding/hex"
	"testing"

	"github.com/INKCR0W/yabot/internal/platform/dispatch"
)

func TestResultAPIResult(t *testing.T) {
	for _, tc := range []struct {
		result Result
		want   string
	}{
		{ResultApproved, "approved"},
		{ResultDeclined, "declined"},
		{ResultQueued, "queued"},
		{ResultExpired, "expired"},
		{ResultMissed, "expired"},
		{ResultWithdrawn, "expired"},
		{ResultSuperseded, "expired"},
		{ResultChatClosed, "expired"},
		{ResultBotLostRights, "error"},
		{ResultError, "error"},
		{"future", "error"},
		{"", "error"},
	} {
		if got := tc.result.APIResult(); got != tc.want {
			t.Errorf("APIResult(%q) = %q, want %q", tc.result, got, tc.want)
		}
	}
}

func TestSessionOrder(t *testing.T) {
	s := Session{ReqDate: 1712345678, UpdateID: 739}
	if got, want := s.Order(), (dispatch.Order{Date: 1712345678, ID: 739}); got != want {
		t.Fatalf("Order() = %+v, want %+v", got, want)
	}
}

func TestQueryHash(t *testing.T) {
	for _, tc := range []struct{ id, want string }{
		{"", "e3b0c44298fc1c149afbf4c8996fb924"},
		{"abc", "ba7816bf8f01cfea414140de5dae2223"},
	} {
		hash := hashQuery(tc.id)
		if got := hex.EncodeToString(hash[:]); got != tc.want {
			t.Errorf("hash of %q = %s, want %s", tc.id, got, tc.want)
		}
	}
}

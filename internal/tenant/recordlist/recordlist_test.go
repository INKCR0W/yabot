package recordlist_test

import (
	"errors"
	"math"
	"testing"

	"github.com/INKCR0W/yabot/internal/tenant/contract"
	"github.com/INKCR0W/yabot/internal/tenant/recordlist"
)

func TestCursor(t *testing.T) {
	for _, cursor := range []recordlist.Cursor{{At: 0, ID: 1}, {At: 1796631600000, ID: 88}} {
		if got, err := recordlist.ParseCursor(cursor.String()); err != nil || got != cursor {
			t.Errorf("ParseCursor(%q) = %v, %v", cursor, got, err)
		}
	}
	if got, err := recordlist.ParseCursor(""); err != nil || got != (recordlist.Cursor{At: math.MaxInt64, ID: math.MaxInt64}) {
		t.Errorf("ParseCursor of a blank cursor = %v, %v", got, err)
	}
	for _, invalid := range []string{"1", "1.", ".1", "1.0", "-1.1", "1.-1", "01.1", "+1.1", "1.1.1", "a.1", " 1.1", "9223372036854775808.1"} {
		if got, err := recordlist.ParseCursor(invalid); !errors.Is(err, contract.ErrInvalidCursor) {
			t.Errorf("ParseCursor(%q) = %v, %v, want ErrInvalidCursor", invalid, got, err)
		}
	}
}

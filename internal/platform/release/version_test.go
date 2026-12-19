package release

import (
	"strings"
	"testing"
)

func TestVersionForms(t *testing.T) {
	for _, tc := range []struct {
		version string
		isValid bool
		channel Channel
	}{
		{"v1.0.5", true, Stable},
		{"v1.0.5-edge.12", true, Edge},
		{"dev", false, Stable},
		{"edge", false, Stable},
		{"", false, Stable},
		{"v1.0.5-rc1", false, Stable},
		{"v1.0.5-rc.1", false, Stable},
		{"v1.0.5-edge", false, Stable},
		{"v1.0.5-edge.", false, Stable},
		{"v1.0.5-edge.1.2", false, Stable},
		{"v1.0.5-edge.1/..", false, Stable},
		{"v1.0.5-edge.1\n", false, Stable},
		{"v1.0-edge.1", false, Stable},
	} {
		if _, err := NewUpdater(New(Deps{Version: tc.version}), "http://invalid"); (err == nil) != tc.isValid {
			t.Errorf("NewUpdater for version %q = %v, want valid %t", tc.version, err, tc.isValid)
		}
		if got := ChannelOf(tc.version); got != tc.channel {
			t.Errorf("ChannelOf(%q) = %s, want %s", tc.version, got, tc.channel)
		}
	}
}

func TestCompareVersions(t *testing.T) {
	huge := strings.Repeat("9", 50)
	for _, tc := range []struct {
		a, b string
		want int
	}{
		{"v1.0.10", "v1.0.9", 1},
		{"v1.10.0", "v1.9.9", 1},
		{"v10.0.0", "v9.9.9", 1},
		{"v1.2.3", "v1.2.3", 0},
		{"v01.2.0", "v1.2.00", 0},
		{"v1.0.1", "v1.1.0", -1},
		{"v1.0." + huge, "v1.0." + huge[1:], 1},
		{"v1.0." + huge, "v1.0." + huge[1:] + "8", 1},
		{"v1.0.18446744073709551616", "v1.0.1", 1},
		{"v1.2.4", "v1.2.4-edge.9", 1},
		{"v1.2.4-edge.1", "v1.2.3", 1},
		{"v1.2.4-edge.10", "v1.2.4-edge.9", 1},
		{"v1.2.4-edge.1", "v1.2.3-edge.9", 1},
		{"v1.2.4-edge.7", "v1.2.4-edge.7", 0},
		{"v1.2.4-edge.0", "v1.2.4", -1},
	} {
		if got, reversed := compareVersions(tc.a, tc.b), compareVersions(tc.b, tc.a); got != tc.want || reversed != -tc.want {
			t.Errorf("compareVersions(%s, %s) = %d, reversed %d, want %d", tc.a, tc.b, got, reversed, tc.want)
		}
	}
}

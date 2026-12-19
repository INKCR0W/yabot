package release

import (
	"cmp"
	"fmt"
	"regexp"
	"strings"
)

// edgeMark separates the build number from the base version in vX.Y.Z-edge.N.
const edgeMark = "-edge."

// Channel selects which published versions are offered.
type Channel string

const (
	Stable Channel = "stable"
	Edge   Channel = "edge"
)

// ChannelOf returns the channel that publishes version. Anything but an edge version belongs to Stable.
func ChannelOf(version string) Channel {
	if validateVersion(version) == nil && strings.Contains(version, edgeMark) {
		return Edge
	}
	return Stable
}

func validateVersion(version string) error {
	if !regexp.MustCompile(`^v\d+\.\d+\.\d+(-edge\.\d+)?$`).MatchString(version) {
		return fmt.Errorf("invalid release version %q", version)
	}
	return nil
}

// compareVersions orders two valid versions. An edge version precedes the stable version with the same numbers.
func compareVersions(a, b string) int {
	a, buildA, isEdgeA := strings.Cut(a[1:], edgeMark)
	b, buildB, isEdgeB := strings.Cut(b[1:], edgeMark)
	if order := compareNumbers(a, b); order != 0 {
		return order
	}
	switch {
	case isEdgeA && isEdgeB:
		return compareNumbers(buildA, buildB)
	case isEdgeA:
		return -1
	case isEdgeB:
		return 1
	}
	return 0
}

// compareNumbers compares two lists of the same length, separated by dots. The numbers may have any length.
func compareNumbers(a, b string) int {
	x, y := strings.Split(a, "."), strings.Split(b, ".")
	for i := range x {
		m, n := strings.TrimLeft(x[i], "0"), strings.TrimLeft(y[i], "0")
		if order := cmp.Or(cmp.Compare(len(m), len(n)), strings.Compare(m, n)); order != 0 {
			return order
		}
	}
	return 0
}

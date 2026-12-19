//go:build !linux

package release

import (
	"errors"
	"fmt"
)

func execProgram(string, []string, []string) error {
	return fmt.Errorf("replace the running program: %w", errors.ErrUnsupported)
}

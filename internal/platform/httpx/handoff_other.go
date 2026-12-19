//go:build !linux

package httpx

import (
	"errors"
	"fmt"
	"net"
)

func (s *Server) DupListener() (fd int, err error) {
	return -1, fmt.Errorf("duplicate HTTP listener: %w", errors.ErrUnsupported)
}

func InheritListener(fd int, listen string) (net.Listener, error) {
	return nil, fmt.Errorf("inherit HTTP listener: %w", errors.ErrUnsupported)
}

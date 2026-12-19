//go:build !linux

package httpx

import (
	"errors"
	"testing"
)

func TestListenerHandoffUnsupported(t *testing.T) {
	s, _ := newLifecycleServer(t, "127.0.0.1:0")
	startLifecycleServer(t, s)
	if _, err := s.DupListener(); !errors.Is(err, errors.ErrUnsupported) {
		t.Errorf("DupListener error = %v, want unsupported", err)
	}
	if l, err := InheritListener(-1, s.Addr().String()); l != nil || !errors.Is(err, errors.ErrUnsupported) {
		t.Errorf("InheritListener = (%v, %v), want nil and unsupported", l, err)
	}
}

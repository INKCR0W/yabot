//go:build linux

package httpx

import (
	"bufio"
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"syscall"
	"testing"
)

func TestHandoffDrainsNewConnectionBeforeStop(t *testing.T) {
	s, _ := newLifecycleServer(t, "127.0.0.1:0")
	entered, release := make(chan struct{}), make(chan struct{})
	ctx, cancel := context.WithTimeout(t.Context(), lifecycleWatchdog)
	defer cancel()
	s.Handle("GET /", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(entered)
		select {
		case <-release:
			w.WriteHeader(http.StatusNoContent)
		case <-ctx.Done():
			w.WriteHeader(http.StatusRequestTimeout)
		}
	}))
	shutdown := make(chan struct{})
	s.server.RegisterOnShutdown(func() { close(shutdown) })
	startLifecycleServer(t, s)
	fd := duplicateListener(t, s)
	defer func() {
		if err := syscall.Close(fd); err != nil {
			t.Errorf("close duplicate: %v", err)
		}
	}()

	// A fresh connection makes Serve enter Accept again after duplication.
	client := newLifecycleClient(t)
	result := make(chan lifecycleResult, 1)
	go func() { result <- lifecycleGet(client, s, "/") }()
	waitLifecycle(t, ctx, entered)
	stopped := make(chan error, 1)
	go func() { stopped <- s.Stop(ctx) }()
	select {
	case <-shutdown:
	case <-ctx.Done():
		t.Fatal("shutdown stalled closing the listener after a new connection")
	}
	close(release)
	if got := waitLifecycle(t, ctx, result); got.err != nil || got.status != http.StatusNoContent {
		t.Errorf("old server response = %+v, want 204", got)
	}
	if err := waitLifecycle(t, ctx, stopped); err != nil {
		t.Fatalf("Stop: %v", err)
	}
}

func TestHandoffServesQueuedAndFreshRequests(t *testing.T) {
	old, _ := newLifecycleServer(t, "127.0.0.1:0")
	startLifecycleServer(t, old)
	fd := duplicateListener(t, old)
	flags, _, errno := syscall.Syscall(syscall.SYS_FCNTL, uintptr(fd), syscall.F_GETFD, 0)
	if errno != 0 || flags&syscall.FD_CLOEXEC != 0 {
		t.Errorf("duplicate flags = %d, errno = %v, want inheritable descriptor", flags, errno)
	}
	if err := old.Stop(t.Context()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), lifecycleWatchdog)
	defer cancel()
	conn := dialLifecycleConn(t, ctx, old)
	writeLifecycleRequest(t, conn, "GET / HTTP/1.1\r\nHost: localhost\r\nConnection: close\r\n\r\n")
	next := startInherited(t, fd, old.Addr().String())
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := resp.Body.Close(); err != nil {
		t.Error(err)
	}
	if resp.StatusCode != http.StatusNoContent {
		t.Errorf("queued request status = %d, want 204", resp.StatusCode)
	}
	if got := lifecycleGet(newLifecycleClient(t), next, "/"); got.err != nil || got.status != http.StatusNoContent {
		t.Errorf("fresh request = %+v, want 204", got)
	}
}

func TestInheritedListenerKeepsConnectionLimit(t *testing.T) {
	old, _ := newLifecycleServer(t, "127.0.0.1:0")
	startLifecycleServer(t, old)
	fd := duplicateListener(t, old)
	if err := old.Stop(t.Context()); err != nil {
		t.Fatal(err)
	}
	address := old.Addr().String()
	l, err := InheritListener(fd, address)
	if err != nil || l == nil {
		t.Fatalf("InheritListener = (%v, %v), want listener", l, err)
	}
	next, _ := newLifecycleServerWithDeps(t, Deps{Listen: address, Listener: l, MaxInflight: 1})
	// Otherwise the idle connection below would be closed by the timeout instead of the limit.
	next.server.ReadHeaderTimeout = 2 * lifecycleWatchdog
	startLifecycleServer(t, next)
	ctx, cancel := context.WithTimeout(t.Context(), lifecycleWatchdog)
	defer cancel()
	for range connectionLimitMultiplier {
		dialLifecycleConn(t, ctx, next)
	}
	assertLifecycleConnClosed(t, dialLifecycleConn(t, ctx, next))
}

func TestHandoffReleasesChangedAddress(t *testing.T) {
	s, _ := newLifecycleServer(t, "127.0.0.1:0")
	startLifecycleServer(t, s)
	fd := duplicateListener(t, s)
	if err := s.Stop(t.Context()); err != nil {
		t.Fatal(err)
	}
	if l, err := InheritListener(fd, "127.0.0.1:0"); l != nil || err != nil {
		t.Fatalf("changed address = (%v, %v), want (nil, nil)", l, err)
	}
	rebound, err := net.Listen("tcp4", s.Addr().String())
	if err != nil {
		t.Fatalf("rebind old address: %v", err)
	}
	if err := rebound.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestRepeatedHandoffKeepsDescriptorCount(t *testing.T) {
	count := func() int {
		entries, err := os.ReadDir("/proc/self/fd")
		if err != nil {
			t.Fatal(err)
		}
		return len(entries)
	}
	s, _ := newLifecycleServer(t, "127.0.0.1:0")
	startLifecycleServer(t, s)
	address := s.Addr().String()
	before := count()
	for range 20 {
		fd := duplicateListener(t, s)
		if err := s.Stop(t.Context()); err != nil {
			t.Fatal(err)
		}
		s = startInherited(t, fd, address)
	}
	if after := count(); after > before {
		t.Fatalf("open descriptors grew from %d to %d", before, after)
	}
}

func TestDupListenerRequiresRunningServer(t *testing.T) {
	s, _ := newLifecycleServer(t, "127.0.0.1:0")
	if _, err := s.DupListener(); err == nil {
		t.Error("DupListener succeeded before Start")
	}
	startLifecycleServer(t, s)
	if err := s.Stop(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DupListener(); err == nil {
		t.Error("DupListener succeeded after Stop")
	}
}

func TestInheritListenerConsumesInvalidDescriptors(t *testing.T) {
	for _, tc := range []struct {
		name string
		open func() (int, error)
	}{
		{"regular device", func() (int, error) { return syscall.Open(os.DevNull, syscall.O_RDONLY, 0) }},
		{"unbound TCP", func() (int, error) { return syscall.Socket(syscall.AF_INET, syscall.SOCK_STREAM, 0) }},
		{"Unix listener", func() (int, error) {
			fd, err := syscall.Socket(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
			if err != nil {
				return -1, err
			}
			if err = syscall.Bind(fd, &syscall.SockaddrUnix{Name: "@"}); err == nil {
				err = syscall.Listen(fd, 1)
			}
			if err != nil {
				return -1, errors.Join(err, syscall.Close(fd))
			}
			return fd, nil
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fd, err := tc.open()
			if err != nil {
				t.Fatal(err)
			}
			if l, err := InheritListener(fd, "127.0.0.1:8080"); l != nil || err == nil {
				t.Errorf("InheritListener = (%v, %v), want nil and error", l, err)
			}
			if err := syscall.Fstat(fd, &syscall.Stat_t{}); !errors.Is(err, syscall.EBADF) {
				t.Errorf("descriptor after rejection: %v, want EBADF", err)
			}
		})
	}
}

func duplicateListener(t *testing.T, s *Server) int {
	t.Helper()
	fd, err := s.DupListener()
	if err != nil {
		t.Fatal(err)
	}
	return fd
}

func startInherited(t *testing.T, fd int, address string) *Server {
	t.Helper()
	l, err := InheritListener(fd, address)
	if err != nil || l == nil {
		t.Fatalf("InheritListener = (%v, %v), want listener", l, err)
	}
	s, _ := newLifecycleServerWithDeps(t, Deps{Listen: address, Listener: l})
	s.Handle("GET /", http.HandlerFunc(middlewareReady))
	startLifecycleServer(t, s)
	return s
}

//go:build linux

package httpx

import (
	"errors"
	"net"
	"net/netip"
	"os"
	"syscall"
)

// DupListener returns a caller-owned descriptor that survives exec.
// It requires a running server with a TCP listener.
func (s *Server) DupListener() (fd int, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.listener == nil || s.stopDone != nil {
		return -1, errors.New("HTTP server is not running")
	}
	tcp, ok := s.listener.(*net.TCPListener)
	if !ok {
		return -1, errors.New("HTTP listener is not a TCP listener")
	}
	raw, err := tcp.SyscallConn()
	if err != nil {
		return -1, err
	}
	// dup clears FD_CLOEXEC without changing the shared O_NONBLOCK flag.
	if controlErr := raw.Control(func(src uintptr) {
		fd, err = syscall.Dup(int(src))
	}); controlErr != nil {
		return -1, controlErr
	}
	return fd, err
}

// InheritListener consumes fd even on failure. A different address returns (nil, nil).
func InheritListener(fd int, listen string) (net.Listener, error) {
	file := os.NewFile(uintptr(fd), "HTTP listener")
	if file == nil {
		return nil, syscall.EBADF
	}
	listener, err := tcpFileListener(file, fd)
	if closeErr := file.Close(); closeErr != nil {
		if listener != nil {
			return nil, errors.Join(closeErr, listener.Close())
		}
		return nil, errors.Join(err, closeErr)
	}
	if err != nil {
		return nil, err
	}
	address, err := netip.ParseAddrPort(listen)
	if err != nil || listener.Addr().String() != address.String() {
		return nil, listener.Close()
	}
	return listener, nil
}

func tcpFileListener(file *os.File, fd int) (net.Listener, error) {
	accepting, err := syscall.GetsockoptInt(fd, syscall.SOL_SOCKET, syscall.SO_ACCEPTCONN)
	if err != nil {
		return nil, err
	}
	if accepting == 0 {
		return nil, errors.New("inherited HTTP socket is not listening")
	}
	listener, err := net.FileListener(file)
	if err != nil {
		return nil, err
	}
	if _, ok := listener.(*net.TCPListener); !ok {
		return nil, errors.Join(errors.New("inherited HTTP listener is not TCP"), listener.Close())
	}
	return listener, nil
}

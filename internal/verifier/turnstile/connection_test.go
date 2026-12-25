package turnstile_test

import (
	"context"
	"crypto/tls"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// silentConn loses everything written after it goes dead, like a connection whose peer vanished.
type silentConn struct {
	net.Conn
	isDead *atomic.Bool
}

func (c silentConn) Write(b []byte) (int, error) {
	if c.isDead.Load() {
		return len(b), nil
	}
	return c.Conn.Write(b)
}

type pipeListener chan net.Conn

func (l pipeListener) Accept() (net.Conn, error) {
	conn, ok := <-l
	if !ok {
		return nil, net.ErrClosed
	}
	return conn, nil
}

func (l pipeListener) Close() error   { return nil }
func (l pipeListener) Addr() net.Addr { return &net.TCPAddr{} }

func TestSiteverifyLeavesADeadConnection(t *testing.T) {
	certified := httptest.NewTLSServer(nil)
	defer certified.Close()
	transport := certified.Client().Transport.(*http.Transport).Clone()
	transport.TLSClientConfig.ServerName = "example.com"
	transport.ForceAttemptHTTP2 = true

	synctest.Test(t, func(t *testing.T) {
		listener := make(pipeListener)
		server := &http.Server{
			TLSConfig: &tls.Config{Certificates: certified.TLS.Certificates},
			Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.ProtoMajor != 2 {
					t.Errorf("protocol = %s, want HTTP/2", r.Proto)
				}
				writeSiteverifyBody(t, w, invalidResponse)
			}),
		}
		go server.ServeTLS(listener, "", "")
		defer server.Close()
		defer close(listener)

		var isFirstDead atomic.Bool
		dials := 0
		transport.DialContext = func(context.Context, string, string) (net.Conn, error) {
			near, far := net.Pipe()
			listener <- far
			dials++
			if dials == 1 {
				return silentConn{near, &isFirstDead}, nil
			}
			return near, nil
		}
		original := http.DefaultTransport
		http.DefaultTransport = transport
		defer func() { http.DefaultTransport = original }()

		v := newVerifier(t, testDeps(nil))
		check := func() error {
			_, err := v.Check(t.Context(), testInput(t, siteverifyToken))
			return err
		}
		if err := check(); err != nil {
			t.Fatalf("first check: %v", err)
		}
		isFirstDead.Store(true)
		if err := check(); err == nil {
			t.Fatal("a check over the dead connection succeeded")
		}
		time.Sleep(20 * time.Second)
		if err := check(); err != nil || dials != 2 {
			t.Fatalf("check 20 seconds later: %v after %d connections, want success over a second one", err, dials)
		}
		if transport.HTTP2 != nil && transport.HTTP2.SendPingTimeout != 0 {
			t.Error("the verifier changed http.DefaultTransport for the whole process")
		}
	})
}

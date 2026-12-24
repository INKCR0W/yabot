package httpx

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestHandlerCanExtendTheTimeouts(t *testing.T) {
	s, _ := newLifecycleServer(t, "127.0.0.1:0")
	s.server.ReadTimeout = 100 * time.Millisecond
	s.server.WriteTimeout = 100 * time.Millisecond
	s.Handle("POST /slow", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		control, deadline := http.NewResponseController(w), time.Now().Add(lifecycleWatchdog)
		if err := control.SetWriteDeadline(deadline); err != nil {
			t.Errorf("SetWriteDeadline = %v", err)
		}
		select {
		case <-r.Context().Done():
			t.Error("the request was canceled at the read timeout")
		case <-time.After(4 * s.server.WriteTimeout):
		}
		_, _ = io.WriteString(w, "done")
	}))
	startLifecycleServer(t, s)
	response, err := newLifecycleClient(t).Post("http://"+s.Addr().String()+"/slow", "text/plain", strings.NewReader("body"))
	if err != nil {
		t.Fatalf("POST /slow after the timeouts: %v", err)
	}
	defer func() { _ = response.Body.Close() }()
	if body, err := io.ReadAll(response.Body); err != nil || string(body) != "done" {
		t.Errorf("body = %q, %v", body, err)
	}
}

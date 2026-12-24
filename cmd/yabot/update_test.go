package main

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/VictoriaMetrics/metrics"

	"github.com/INKCR0W/yabot/internal/platform/app"
	"github.com/INKCR0W/yabot/internal/platform/config"
	"github.com/INKCR0W/yabot/internal/platform/httpx"
	"github.com/INKCR0W/yabot/internal/platform/obs"
	"github.com/INKCR0W/yabot/internal/platform/release"
	"github.com/INKCR0W/yabot/internal/platform/store/storetest"
	"github.com/INKCR0W/yabot/internal/platform/telegram"
)

const updateMaintainer = 71

func TestAssembledServiceReportsRelease(t *testing.T) {
	const onTrial = `{"base":"v1.0.3","current":"v1.0.5","previous":"","trial":true}`
	const confirmed = `{"base":"v1.0.3","current":"v1.0.5","previous":"","trial":false}`
	available := func(current string) string {
		return "YaBot v1.0.6 is available. Current version: " + current +
			`. <a href="https://github.com/INKCR0W/yabot/releases/tag/v1.0.6">Release notes</a>`
	}
	for _, tc := range []struct {
		name  string
		setup serviceSetup
		state string
		want  []string
	}{
		{"confirmed", serviceSetup{version: "v1.0.5", release: "v1.0.5", isChecking: true}, onTrial,
			[]string{"Updated to v1.0.5.", available("v1.0.5")}},
		{"confirmed with update times", serviceSetup{version: "v1.0.5", release: "v1.0.5", updateTook: 72 * time.Second, wasOffline: 2240 * time.Millisecond}, onTrial,
			[]string{"Updated to v1.0.5 in 72 seconds, including 2.2 seconds offline."}},
		{"confirmed without update checks", serviceSetup{version: "v1.0.5", release: "v1.0.5"}, onTrial, []string{"Updated to v1.0.5."}},
		{"rolled back", serviceSetup{version: "v1.0.4", rolledBack: "v1.0.5", isChecking: true}, "",
			[]string{"v1.0.5 failed to start. YaBot is back on v1.0.4. See the server log for the reason.", available("v1.0.4")}},
		{"rolled back without update checks", serviceSetup{version: "v1.0.4", rolledBack: "v1.0.5"}, "",
			[]string{"v1.0.5 failed to start. YaBot is back on v1.0.4. See the server log for the reason."}},
		{"ordinary start", serviceSetup{version: "v1.0.5", release: "v1.0.5"}, confirmed, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := newUpdateService(t, tc.setup)
				if tc.state != "" {
					s.writeRelease(t, "state.json", []byte(tc.state))
				}
				s.start(t)
				time.Sleep(50 * time.Second)
				s.expectCalls(t, "sendMessage")
				time.Sleep(time.Minute)
				s.expectCalls(t, "sendMessage", tc.want...)
			})
		})
	}
}

func TestUpdateButtonRouting(t *testing.T) {
	const updateClick = `{"update_id":1,"callback_query":{"id":"1","from":{"id":71,"first_name":"M","language_code":"en"},
		"chat_instance":"x","data":"update:v1.0.6","message":{"message_id":5,"date":1,"chat":{"id":71,"type":"private"},"text":"x"}}}`
	const groupClick = `{"update_id":2,"callback_query":{"id":"2","from":{"id":71,"first_name":"M","language_code":"en"},
		"chat_instance":"x","data":"close","message":{"message_id":6,"date":1,"chat":{"id":-5,"type":"supergroup"},"text":"x"}}}`
	const notReady = "YaBot has just started. Try again in about two minutes."
	const denied = "You don’t have permission."
	for _, tc := range []struct {
		name          string
		setup         serviceSetup
		hasSubscribed bool
		want          []string // Answers to both clicks.
	}{
		{"neither", serviceSetup{version: "v1.0.5"}, false, nil},
		{"development build", serviceSetup{version: "dev", isChecking: true}, false, nil},
		{"updates", serviceSetup{version: "v1.0.5", isChecking: true}, true, []string{notReady}},
		{"updates of an edge version", serviceSetup{version: "v1.0.6-edge.1", isChecking: true}, true, []string{notReady}},
		{"commands", serviceSetup{version: "v1.0.5", hasCommands: true}, true, []string{denied}},
		{"both", serviceSetup{version: "v1.0.5", isChecking: true, hasCommands: true}, true, []string{notReady, denied}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := newUpdateService(t, tc.setup)
				s.start(t)
				s.updates <- "[" + updateClick + "," + groupClick + "]"
				synctest.Wait()
				s.mu.Lock()
				allowed := s.allowedUpdates
				slices.Sort(s.calls["answerCallbackQuery"])
				s.mu.Unlock()
				if slices.Contains(allowed, "callback_query") != tc.hasSubscribed {
					t.Errorf("allowed updates = %q, want callback_query %t", allowed, tc.hasSubscribed)
				}
				s.expectCalls(t, "answerCallbackQuery", tc.want...)
			})
		})
	}
}

type serviceSetup struct {
	version, release, rolledBack string
	isChecking, hasCommands      bool
	updateTook, wasOffline       time.Duration // Zero means that the old program did not report them.
}

// updateService is an assembled service behind in-memory connections. It serves both Telegram and the releases page.
type updateService struct {
	dir        string
	key        ed25519.PrivateKey
	switcher   *switcher
	components []app.Component
	ctx        context.Context // Canceled when shutdown begins.
	updates    chan string

	mu             sync.Mutex
	calls          map[string][]string // Texts by method.
	allowedUpdates []string
}

// newUpdateService must run in a synctest bubble.
func newUpdateService(t *testing.T, setup serviceSetup) *updateService {
	t.Helper()
	s := &updateService{
		dir: storetest.TempDir(t), key: ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize)),
		updates: make(chan string), calls: map[string][]string{},
	}
	s.serve(t)
	cfg, err := config.Parse(fmt.Appendf(nil, `
		telegram = { token = "123456:fake", api_server = "http://localhost", commands = %t }
		maintainer.user_ids = [%d]
		update.check = %t
		store.dir = '%s'
		turnstile = { site_key = "test", secret = "test" }
		security.hmac_key = "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="
	`, setup.hasCommands, updateMaintainer, setup.isChecking, s.dir), nil)
	if err != nil {
		t.Fatal(err)
	}
	skew := telegram.NewTimeSkew(nil, nil)
	client, err := telegram.New(telegram.Config{Token: cfg.Telegram.Token.Reveal(), ServerURL: cfg.Telegram.APIServer, Skew: skew})
	if err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.DiscardHandler)
	releases := release.New(release.Deps{
		StoreDir: s.dir, PublicKey: s.key.Public().(ed25519.PublicKey), Version: setup.version, Release: setup.release, Log: logger,
	})
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	s.ctx, s.switcher = ctx, &switcher{stopService: cancel}
	var times release.UpdateTimes
	if setup.updateTook != 0 {
		now := time.Now()
		times = release.UpdateTimes{Started: now.Add(-setup.updateTook).UnixMilli(), Offline: now.Add(-setup.wasOffline).UnixMilli()}
	}
	s.components, err = assemble(ctx, assembly{
		cfg: cfg, log: logger, metrics: metrics.NewSet(), health: obs.NewHealth(),
		fatal:  func(name string, err error) { t.Errorf("%s: %v", name, err) },
		client: client, skew: skew, me: telegram.Me{ID: 123456, Username: "test_bot"},
		releases: releases, switcher: s.switcher, updater: newUpdater(cfg.Update.Check, releases, logger),
		version: setup.version, rolledBack: setup.rolledBack, updateTimes: times,
	})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func (s *updateService) start(t *testing.T) {
	t.Helper()
	for _, component := range s.components {
		switch component.(type) {
		case *obs.Admin, *httpx.Server:
			// Real sockets would keep the bubble from becoming idle.
			continue
		}
		if err := component.Start(s.ctx); err != nil {
			t.Fatalf("start %s: %v", component.Name(), err)
		}
		t.Cleanup(func() {
			s.switcher.stopService()
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if err := component.Stop(ctx); err != nil {
				t.Errorf("stop %s: %v", component.Name(), err)
			}
		})
	}
	synctest.Wait()
}

// serve replaces the default transport, which both Telegram and update requests use.
func (s *updateService) serve(t *testing.T) {
	t.Helper()
	listener := &memoryListener{conns: make(chan net.Conn), closed: make(chan struct{})}
	server := &http.Server{Handler: s, ErrorLog: log.New(io.Discard, "", 0)}
	go server.Serve(listener)
	original := http.DefaultTransport
	http.DefaultTransport = &http.Transport{DialContext: listener.dial, DialTLSContext: listener.dial, DisableKeepAlives: true}
	t.Cleanup(func() {
		http.DefaultTransport = original
		if err := server.Close(); err != nil {
			t.Error(err)
		}
	})
}

func (s *updateService) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Host == "github.com" {
		data := []byte(`{"version":"v1.0.6","files":{}}`)
		switch r.URL.Path {
		case "/INKCR0W/yabot/releases/latest/download/manifest.json.sig":
			data = ed25519.Sign(s.key, data)
		case "/INKCR0W/yabot/releases/latest/download/manifest.json":
		default:
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(data)
		return
	}
	method, result := path.Base(r.URL.Path), "true"
	switch method {
	case "getUpdates":
		var params struct {
			Timeout        int64    `json:"timeout"`
			AllowedUpdates []string `json:"allowed_updates"`
		}
		if err := json.NewDecoder(r.Body).Decode(&params); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		s.mu.Lock()
		s.allowedUpdates = params.AllowedUpdates
		s.mu.Unlock()
		select {
		case result = <-s.updates:
		case <-time.After(time.Duration(params.Timeout) * time.Second):
			result = "[]"
		case <-r.Context().Done():
			return
		}
	case "sendMessage", "editMessageText":
		result = `{"message_id":1,"date":0,"chat":{"id":71,"type":"private"}}`
	case "getChatMember":
		result = `{"status":"member","user":{"id":71,"first_name":"M"}}`
	}
	if method != "getUpdates" {
		if err := r.ParseMultipartForm(1 << 20); err != nil && method != "deleteWebhook" {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		s.mu.Lock()
		s.calls[method] = append(s.calls[method], r.FormValue("text"))
		s.mu.Unlock()
	}
	w.Header().Set("Content-Type", "application/json")
	fmt.Fprintf(w, `{"ok":true,"result":%s}`, result)
}

func (s *updateService) expectCalls(t *testing.T, method string, want ...string) {
	t.Helper()
	synctest.Wait()
	s.mu.Lock()
	defer s.mu.Unlock()
	if !slices.Equal(s.calls[method], want) {
		t.Errorf("%s = %q, want %q", method, s.calls[method], want)
	}
}

func (s *updateService) writeRelease(t *testing.T, name string, data []byte) {
	t.Helper()
	file := filepath.Join(s.dir, "release", filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, data, 0700); err != nil {
		t.Fatal(err)
	}
}

type memoryListener struct {
	conns     chan net.Conn
	closed    chan struct{}
	closeOnce sync.Once
}

func (l *memoryListener) dial(ctx context.Context, _, _ string) (net.Conn, error) {
	client, server := net.Pipe()
	select {
	case l.conns <- server:
		return client, nil
	case <-l.closed:
		return nil, net.ErrClosed
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (l *memoryListener) Accept() (net.Conn, error) {
	select {
	case conn := <-l.conns:
		return conn, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *memoryListener) Close() error {
	l.closeOnce.Do(func() { close(l.closed) })
	return nil
}

func (l *memoryListener) Addr() net.Addr { return memoryAddr{} }

type memoryAddr struct{}

func (memoryAddr) Network() string { return "memory" }
func (memoryAddr) String() string  { return "memory" }

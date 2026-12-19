package httpx

import (
	"context"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/netip"
	"sync"
	"time"

	"github.com/VictoriaMetrics/metrics"
)

const connectionLimitMultiplier = 4

type Deps struct {
	// Listen must use the IPv4 literal 127.0.0.1 and a numeric port.
	Listen string
	// A successful Start takes ownership of Listener if supplied. Listen is still validated.
	Listener net.Listener
	// TrustedProxyHeader is read only from loopback peers, using its rightmost value. The reverse
	// proxy must set or append it from the connection peer; a header it forwards unchanged is spoofable.
	TrustedProxyHeader string
	MaxInflight        int
	IPRPS              float64
	IPBurst            int
	// Metrics and Log are required by Start.
	Metrics *metrics.Set
	Log     *slog.Logger
	// Fatal is required by Start and receives unexpected serving errors.
	Fatal func(component string, err error)
	Now   func() time.Time
}

type Server struct {
	deps    Deps
	mux     *http.ServeMux
	slots   chan struct{}
	byIP    *KeyedLimiter[netip.Addr]
	stats   httpMetrics
	server  *http.Server
	handler http.Handler

	hasMetrics    bool
	hasLogger     bool
	listen        func(context.Context, string, string) (net.Listener, error)
	shutdownGrace time.Duration
	acceptDrain   time.Duration

	mu             sync.Mutex
	addr           net.Addr
	listener       net.Listener
	serveDone      chan struct{}
	cancelBase     context.CancelFunc
	stopDone       chan struct{}
	errorMessages  func(*http.Request, string) string
	activeHandlers int
	handlersDone   chan struct{}
}

// New uses the documented HTTP defaults for zero-valued options.
func New(d Deps) *Server {
	hasMetrics, hasLogger := d.Metrics != nil, d.Log != nil
	if d.Listen == "" {
		d.Listen = "127.0.0.1:8080"
	}
	if d.TrustedProxyHeader == "" {
		d.TrustedProxyHeader = "X-Forwarded-For"
	}
	if d.MaxInflight == 0 {
		d.MaxInflight = 2048
	}
	if d.IPRPS == 0 {
		d.IPRPS = 20
	}
	if d.IPBurst == 0 {
		d.IPBurst = 40
	}
	if d.Metrics == nil {
		d.Metrics = metrics.NewSet()
	}
	if d.Log == nil {
		d.Log = slog.New(slog.DiscardHandler)
	}
	if d.Now == nil {
		d.Now = time.Now
	}

	var listenConfig net.ListenConfig
	stats := newHTTPMetrics(d.Metrics)
	const ipLimiterCapacity = 10_000
	s := &Server{
		deps:          d,
		mux:           http.NewServeMux(),
		slots:         make(chan struct{}, d.MaxInflight),
		byIP:          NewKeyedLimiter[netip.Addr](d.IPRPS, d.IPBurst, ipLimiterCapacity, stats.evictions.Inc),
		stats:         stats,
		hasMetrics:    hasMetrics,
		hasLogger:     hasLogger,
		listen:        listenConfig.Listen,
		shutdownGrace: 5 * time.Second,
		acceptDrain:   50 * time.Millisecond,
	}
	s.handler = s.recoverPanics(withRequestID(s.logAccess(s.limitBody(s.limitInflight(s.limitIP(s.mux))))))
	s.server = &http.Server{
		Handler:           http.HandlerFunc(s.serveHTTP),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      15 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    32 << 10,
		// Send "OPTIONS *" through the middleware chain instead of the built-in reply.
		DisableGeneralOptionsHandler: true,
		ErrorLog:                     log.New(serverErrorLog{s}, "", 0),
	}
	return s
}

func (s *Server) Name() string {
	return "http"
}

// Handle registers a Go ServeMux pattern. Registration panics after a successful Start.
// Handlers must read the request body to EOF before starting the final response to keep the connection open.
func (s *Server) Handle(pattern string, h http.Handler) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.addr != nil {
		panic("cannot register an HTTP route after the server has started")
	}
	if h == nil {
		panic("cannot register a nil HTTP handler")
	}
	s.mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
		w.(*responseWriter).route = r.Pattern
		h.ServeHTTP(w, r)
	})
}

func (s *Server) Handler() http.Handler {
	return s.handler
}

// SetErrorMessages installs a translation callback that may be called concurrently.
// A nil callback or a call after a successful Start panics.
func (s *Server) SetErrorMessages(fn func(r *http.Request, code string) string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.addr != nil {
		panic("cannot set HTTP error messages after the server has started")
	}
	if fn == nil {
		panic("cannot set a nil HTTP error message callback")
	}
	s.errorMessages = fn
}

func (s *Server) errorMessage(r *http.Request, code, fallback string) string {
	s.mu.Lock()
	translate := s.errorMessages
	s.mu.Unlock()
	if translate == nil {
		return fallback
	}
	return translate(r, code)
}

// Addr returns nil until Start succeeds. Callers must treat the address as read-only.
func (s *Server) Addr() net.Addr {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.addr
}

// Start binds synchronously unless given a Listener, and can succeed once. The supplied context only governs startup.
func (s *Server) Start(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.addr != nil {
		return errors.New("HTTP server has already started")
	}
	switch {
	case !s.hasMetrics:
		return errors.New("HTTP server requires a metrics set")
	case !s.hasLogger:
		return errors.New("HTTP server requires a logger")
	case s.deps.Fatal == nil:
		return errors.New("HTTP server requires a fatal callback")
	}
	if s.deps.MaxInflight > math.MaxInt/connectionLimitMultiplier {
		return errors.New("HTTP server connection limit exceeds the supported range")
	}
	address, err := netip.ParseAddrPort(s.deps.Listen)
	if err != nil || address.Addr() != netip.AddrFrom4([4]byte{127, 0, 0, 1}) {
		return errors.New("HTTP server listen address must be in 127.0.0.1:port form")
	}
	listener := s.deps.Listener
	if listener == nil {
		listener, err = s.listen(ctx, "tcp4", address.String())
		if err != nil {
			return fmt.Errorf("listen for HTTP server: %w", err)
		}
	}
	base, cancel := context.WithCancel(context.Background())
	s.server.BaseContext = func(net.Listener) context.Context { return base }
	done := make(chan struct{})
	s.listener = listener
	s.addr, s.cancelBase, s.serveDone = listener.Addr(), cancel, done
	go s.serve(&limitedListener{
		Listener: listener,
		slots:    make(chan struct{}, connectionLimitMultiplier*s.deps.MaxInflight),
		server:   s,
	}, done)
	return nil
}

func (s *Server) serve(listener net.Listener, done chan struct{}) {
	err := s.server.Serve(listener)
	s.mu.Lock()
	isStopping := s.stopDone != nil
	s.mu.Unlock()
	// A Fatal callback can call Stop.
	close(done)
	if !isStopping {
		s.stats.serverErrors.Inc()
		s.deps.Fatal(s.Name(), fmt.Errorf("serve HTTP server: %w", err))
	}
}

// Stop allows up to five seconds for graceful shutdown, bounded by ctx, then cancels requests and closes remaining server-managed connections.
// It waits for the listener's handlers to exit within ctx and returns ctx.Err() if any remain when that wait ends.
func (s *Server) Stop(ctx context.Context) error {
	s.mu.Lock()
	if s.addr == nil {
		s.mu.Unlock()
		return nil
	}
	if done := s.stopDone; done != nil {
		s.mu.Unlock()
		return s.awaitStop(ctx, done)
	}
	done := make(chan struct{})
	s.stopDone = done
	s.mu.Unlock()
	defer close(done)

	shutdownCtx, cancelShutdown := context.WithTimeout(ctx, s.shutdownGrace)
	defer cancelShutdown()
	// Shutdown drops connections whose first request has not been read yet, so let the last accepted ones send theirs.
	// The listener may already be closed after a serving error.
	_ = s.listener.Close()
	<-s.serveDone
	select {
	case <-time.After(s.acceptDrain):
	case <-shutdownCtx.Done():
	}
	shutdownErr := s.server.Shutdown(shutdownCtx)
	s.cancelBase()
	if shutdownErr != nil {
		if err := s.server.Close(); err != nil {
			s.recordServerError("HTTP server close failed")
		}
		if shutdownErr == shutdownCtx.Err() {
			s.stats.forcedCloses.Inc()
			s.deps.Log.Info("HTTP server force-closed remaining connections", "reason", shutdownErr)
		} else {
			s.recordServerError("HTTP server shutdown failed")
		}
	}
	if err := s.waitHandlers(ctx); err != nil {
		return err
	}
	if shutdownErr != nil {
		return ctx.Err()
	}
	return nil
}

// awaitStop lets a repeated Stop wait for the first one and then for handlers it left running.
func (s *Server) awaitStop(ctx context.Context, stopDone chan struct{}) error {
	if err := waitClosed(ctx, stopDone); err != nil {
		return err
	}
	s.mu.Lock()
	handlersDone := s.handlersDone
	s.mu.Unlock()
	return waitClosed(ctx, handlersDone)
}

// waitClosed prefers a closed channel over an expired ctx.
func waitClosed(ctx context.Context, ch chan struct{}) error {
	select {
	case <-ch:
		return nil
	default:
	}
	select {
	case <-ch:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *Server) serveHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	if s.handlersDone != nil {
		// A connection can have parsed a request just before it was closed.
		s.mu.Unlock()
		panic(http.ErrAbortHandler)
	}
	s.activeHandlers++
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.activeHandlers--
		if s.activeHandlers == 0 && s.handlersDone != nil {
			close(s.handlersDone)
		}
	}()
	s.handler.ServeHTTP(w, r)
}

func (s *Server) waitHandlers(ctx context.Context) error {
	done := make(chan struct{})
	s.mu.Lock()
	s.handlersDone = done
	if s.activeHandlers == 0 {
		close(done)
	}
	s.mu.Unlock()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
	}
	s.mu.Lock()
	abandoned := s.activeHandlers
	s.mu.Unlock()
	if abandoned == 0 {
		return nil
	}
	err := ctx.Err()
	s.stats.abandonedHandlers.Add(abandoned)
	s.deps.Log.Error("HTTP server stopped with active handlers", "count", abandoned, "error", err)
	return err
}

func (s *Server) recordServerError(message string) {
	s.stats.serverErrors.Inc()
	s.deps.Log.Error(message)
}

type serverErrorLog struct {
	server *Server
}

func (l serverErrorLog) Write(p []byte) (int, error) {
	// net/http diagnostics can include unsanitized request or connection details.
	l.server.recordServerError("net/http server reported an error")
	return len(p), nil
}

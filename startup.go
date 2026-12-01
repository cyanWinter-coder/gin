// Copyright 2014 Manu Martinez-Almeida. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package gin

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"runtime"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// DefaultDebugRoutePrefix is the prefix used by the diagnostic routes
	// mounted by a transactional Start when WithDebugRoutes is given without
	// an explicit prefix.
	DefaultDebugRoutePrefix = "/debug/gin"

	// DefaultDiagnosticsInterval is the period used by the periodic
	// diagnostics reporter when WithDiagnostics is enabled with a
	// non-positive interval.
	DefaultDiagnosticsInterval = 30 * time.Second
)

// ErrStartupAlreadyRunning is returned by Engine.Start when the engine already
// has a committed Startup that has not been shut down yet.
var ErrStartupAlreadyRunning = errors.New("gin: engine already has an active transactional startup")

// DiagnosticsReport is a point-in-time snapshot of a startup's background
// diagnostics. A report is emitted once per diagnostics interval.
type DiagnosticsReport struct {
	// Time is the emission time.
	Time time.Time `json:"time"`
	// Uptime is the time elapsed since the diagnostics runner started.
	Uptime time.Duration `json:"uptime_ns"`
	// Mode is the global gin mode at emission time.
	Mode string `json:"mode"`
	// PublishedMode is the mode the startup transaction committed with.
	// Later calls to SetMode change Mode but never PublishedMode or the
	// routes that were published.
	PublishedMode string `json:"published_mode"`
	// RouteCount is the number of routes currently registered on the engine.
	RouteCount int `json:"route_count"`
	// Tick is the 1-based sequence number of this report.
	Tick int64 `json:"tick"`
	// Goroutines is the runtime goroutine count at emission time.
	Goroutines int `json:"goroutines"`
}

// DiagnosticsFunc receives periodic DiagnosticsReport values. It is invoked
// from the diagnostics goroutine; implementations must be safe for concurrent
// use with the rest of the process.
type DiagnosticsFunc func(report DiagnosticsReport)

// StartupOption configures a transactional Engine.Start call.
type StartupOption func(*startupConfig)

type startupConfig struct {
	addr             string
	mode             string
	debugRoutes      bool
	debugPrefix      string
	diagnostics      bool
	diagnosticsEvery time.Duration
	diagnosticsSink  DiagnosticsFunc
	certFile         string
	keyFile          string
	listener         net.Listener
	server           *http.Server
}

func defaultStartupConfig() startupConfig {
	return startupConfig{
		debugPrefix:      DefaultDebugRoutePrefix,
		diagnosticsEvery: DefaultDiagnosticsInterval,
	}
}

// WithAddr sets the TCP address the startup listener binds to, using the same
// resolution rules as Engine.Run (empty value honors the PORT environment
// variable and falls back to :8080). Use "127.0.0.1:0" to let the kernel pick
// a free port; the actual address is available from Startup.Addr.
func WithAddr(addr string) StartupOption {
	return func(cfg *startupConfig) {
		cfg.addr = addr
	}
}

// WithStartupMode stages a global gin mode change for the transaction. The
// mode is restored to its pre-startup value when the transaction rolls back.
// On commit the mode remains active and is recorded as the published mode.
// An empty value keeps the current mode.
func WithStartupMode(mode string) StartupOption {
	return func(cfg *startupConfig) {
		cfg.mode = mode
	}
}

// WithDebugRoutes mounts the transaction-managed diagnostic routes:
//
//	GET <prefix>         startup summary (mode, published mode, route count)
//	GET <prefix>/routes  the published route table as JSON
//
// When no prefix is supplied DefaultDebugRoutePrefix ("/debug/gin") is used.
// The routes are staged inside the transaction: a failed startup rolls their
// registration back, so retrying the same engine never duplicates them.
func WithDebugRoutes(prefix ...string) StartupOption {
	return func(cfg *startupConfig) {
		cfg.debugRoutes = true
		if len(prefix) > 0 && prefix[0] != "" {
			cfg.debugPrefix = prefix[0]
		}
	}
}

// WithDiagnostics starts a periodic diagnostics goroutine for the transaction.
// The interval must be positive; a non-positive value falls back to
// DefaultDiagnosticsInterval. When sink is nil reports are written through the
// existing gin debug output (the "[GIN-debug] [diagnostics]" line), which is
// gated by the current debug mode exactly like the rest of gin's debug output.
// The goroutine is stopped deterministically on rollback and on Startup.Shutdown
// or Startup.Close.
func WithDiagnostics(interval time.Duration, sink DiagnosticsFunc) StartupOption {
	return func(cfg *startupConfig) {
		cfg.diagnostics = true
		cfg.diagnosticsEvery = interval
		cfg.diagnosticsSink = sink
	}
}

// WithTLS makes the startup serve HTTPS using the given certificate and key
// files. The key pair is loaded and validated while preparing the
// transaction, before the startup commits; an invalid or unreadable TLS
// configuration therefore triggers a full rollback instead of leaving staged
// state behind.
func WithTLS(certFile, keyFile string) StartupOption {
	return func(cfg *startupConfig) {
		cfg.certFile = certFile
		cfg.keyFile = keyFile
	}
}

// WithListener uses an already-bound listener instead of creating one. The
// transaction does not take ownership of closing a listener it did not create;
// callers remain responsible for it. When combined with WithTLS the certificate
// pair is still validated up front.
func WithListener(listener net.Listener) StartupOption {
	return func(cfg *startupConfig) {
		cfg.listener = listener
	}
}

// WithHTTPServer supplies the *http.Server used to serve. When nil a server
// with gin's default ReadHeaderTimeout is created, matching Engine.Run. The
// server's Handler is filled with the engine when unset.
func WithHTTPServer(server *http.Server) StartupOption {
	return func(cfg *startupConfig) {
		cfg.server = server
	}
}

// Startup is the committed result of a successful transactional Engine.Start.
// It owns the serving goroutine and the optional diagnostics runner.
type Startup struct {
	engine   *Engine
	server   *http.Server
	listener net.Listener
	diag     *diagnosticsRunner

	done     chan struct{}
	serveErr chan error

	stopOnce sync.Once
	stopErr  error
}

// Addr returns the address the listener is bound to.
func (s *Startup) Addr() string {
	if s.listener != nil {
		return s.listener.Addr().String()
	}
	return s.server.Addr
}

// Done returns a channel that is closed once the serving goroutine has exited.
func (s *Startup) Done() <-chan struct{} {
	return s.done
}

// Wait blocks until the server stops and returns the serving error. A graceful
// shutdown (via Shutdown) is reported as nil.
func (s *Startup) Wait() error {
	<-s.done
	return <-s.serveErr
}

// Shutdown gracefully shuts down the HTTP server, waits for in-flight requests
// to finish according to ctx, and stops the diagnostics runner. It is safe to
// call more than once; the first call's result is returned by every call.
func (s *Startup) Shutdown(ctx context.Context) error {
	s.stopOnce.Do(func() {
		if s.diag != nil {
			s.diag.stop()
		}

		var shutdownErr error
		if s.server != nil {
			shutdownErr = s.server.Shutdown(ctx)
		}
		if s.listener != nil {
			// Server.Shutdown already closes its listeners; this is a backstop
			// for servers that do not own the listener lifecycle.
			_ = s.listener.Close()
		}

		<-s.done
		if serveErr := <-s.serveErr; shutdownErr == nil {
			shutdownErr = serveErr
		}
		s.engine.clearActiveStartup(s)
		s.stopErr = shutdownErr
	})
	return s.stopErr
}

// Close forcefully stops the server and the diagnostics runner and waits for
// the serving goroutine to exit. It is intended for test cleanup and processes
// that cannot wait for graceful draining; prefer Shutdown for production.
// The returned error is the server's serve error (nil for a normal close).
func (s *Startup) Close() error {
	var closeErr error
	s.stopOnce.Do(func() {
		if s.diag != nil {
			s.diag.stop()
		}
		if s.server != nil {
			_ = s.server.Close()
		}
		if s.listener != nil {
			_ = s.listener.Close()
		}
		<-s.done
		closeErr = <-s.serveErr
		s.engine.clearActiveStartup(s)
	})
	return closeErr
}

func (s *Startup) serve(tlsEnabled bool, certFile, keyFile string) {
	defer close(s.done)

	var err error
	if tlsEnabled {
		err = s.server.ServeTLS(s.listener, certFile, keyFile)
	} else {
		err = s.server.Serve(s.listener)
	}
	if errors.Is(err, http.ErrServerClosed) {
		err = nil
	}
	s.serveErr <- err
	s.engine.clearActiveStartup(s)
}

// Start performs a rollbackable startup transaction for the engine.
//
// All startup side effects are staged before the transaction commits: the
// optional global mode change, the diagnostic routes and the periodic
// diagnostics goroutine. The TCP listener is bound and, for TLS, the key pair
// is loaded and validated while preparing the commit. If any preparation
// step fails, rollback restores the global mode and route tables to their
// pre-startup snapshots and stops the diagnostics goroutine; the returned
// error describes the failure and the engine remains retry-ready in the same
// process without duplicate route registration.
//
// On success Start returns a *Startup and the server is accepting connections
// in a background goroutine. The familiar gin debug lines (route table and
// "Listening and serving ...") are emitted through the existing debug output
// path, so normal and debug-mode behavior stays explainable.
func (engine *Engine) Start(options ...StartupOption) (*Startup, error) {
	cfg := defaultStartupConfig()
	for _, option := range options {
		option(&cfg)
	}
	if cfg.debugPrefix == "" {
		cfg.debugPrefix = DefaultDebugRoutePrefix
	}

	// Serialize transactions per engine and reject overlapping starts so a
	// live engine cannot publish a second, competing startup.
	engine.startupMu.Lock()
	defer engine.startupMu.Unlock()
	if engine.activeStartup != nil {
		return nil, ErrStartupAlreadyRunning
	}

	tx := &startupTransaction{
		engine:          engine,
		cfg:             cfg,
		startedAt:       time.Now(),
		modeSnapshot:    snapshotModeState(),
		routingSnapshot: snapshotRoutingState(engine),
	}

	engine.debugStartupWarnings()

	if cfg.mode != "" {
		if err := applyStartupMode(cfg.mode); err != nil {
			tx.rollback()
			return nil, err
		}
	}

	publishedMode := Mode()
	if cfg.diagnostics {
		tx.diag = newDiagnosticsRunner(cfg.diagnosticsEvery, cfg.diagnosticsSink, engine, publishedMode)
	}

	if cfg.debugRoutes {
		tx.mountDebugRoutes(cfg.debugPrefix, tx.diag, publishedMode)
	}

	// Publish normalization once, after every route mutation the transaction
	// staged and before any concurrent reader (the diagnostics goroutine or
	// HTTP requests) can traverse the trees. Consuming the engine's Once also
	// makes the update in ServeHTTP a no-op for this startup, so the trees are
	// never mutated while serving.
	engine.routeTreesUpdated.Do(engine.updateRouteTrees)

	if tx.diag != nil {
		tx.diag.start()
	}

	listener, tlsEnabled, err := tx.prepareListener()
	if err != nil {
		// Print the failure while the staged debug mode is still in effect,
		// matching the deferred debugPrintError behavior of Run.
		debugPrintError(err)
		tx.rollback()
		return nil, err
	}

	server := cfg.server
	if server == nil {
		server = &http.Server{ // #nosec G112 -- ReadHeaderTimeout is explicitly configured.
			Handler:           engine.Handler(),
			ReadHeaderTimeout: engine.getReadHeaderTimeout(),
		}
	} else if server.Handler == nil {
		server.Handler = engine.Handler()
	}

	startup := &Startup{
		engine:   engine,
		server:   server,
		listener: listener,
		diag:     tx.diag,
		done:     make(chan struct{}),
		serveErr: make(chan error, 1),
	}
	engine.activeStartup = startup

	address := listener.Addr().String()
	if tlsEnabled {
		debugPrint("Listening and serving HTTPS on %s\n", address)
	} else {
		debugPrint("Listening and serving HTTP on %s\n", address)
	}

	go startup.serve(tlsEnabled, cfg.certFile, cfg.keyFile)
	return startup, nil
}

func (engine *Engine) debugStartupWarnings() {
	if engine.isUnsafeTrustedProxies() {
		debugPrint("[WARNING] You trusted all proxies, this is NOT safe. We recommend you to set a value.\n" +
			"Please check https://github.com/gin-gonic/gin/blob/master/docs/doc.md#dont-trust-all-proxies for details.")
	}
}

func (engine *Engine) clearActiveStartup(startup *Startup) {
	engine.startupMu.Lock()
	if engine.activeStartup == startup {
		engine.activeStartup = nil
	}
	engine.startupMu.Unlock()
}

// startupTransaction bundles the staged side effects of one Start attempt and
// its rollback actions.
type startupTransaction struct {
	engine *Engine
	cfg    startupConfig

	startedAt       time.Time
	modeSnapshot    modeStateSnapshot
	routingSnapshot routingStateSnapshot
	diag            *diagnosticsRunner

	rollbackOnce sync.Once
}

// rollback restores every side effect staged by the transaction: background
// diagnostics are stopped first (so they cannot read the routing state while
// it is being restored), then the route tables and the global mode are
// restored to the snapshots taken before the transaction began.
func (tx *startupTransaction) rollback() {
	tx.rollbackOnce.Do(func() {
		// Stop background work before restoring routing state it may read.
		if tx.diag != nil {
			tx.diag.stop()
		}
		tx.routingSnapshot.restore(tx.engine)
		tx.modeSnapshot.restore()
		// The normalization Once may already have fired on the staged trees.
		// Arm it again for the restored pre-transaction trees so a retry
		// normalizes them exactly once.
		tx.engine.routeTreesUpdated = sync.Once{}
	})
}

// prepareListener binds the TCP listener and validates TLS configuration.
// The returned boolean reports whether the serve path should use TLS.
func (tx *startupTransaction) prepareListener() (net.Listener, bool, error) {
	cfg := tx.cfg
	tlsEnabled := cfg.certFile != "" || cfg.keyFile != ""

	if cfg.listener != nil {
		if tlsEnabled {
			if err := validateTLSKeyPair(cfg.certFile, cfg.keyFile); err != nil {
				return nil, true, fmt.Errorf("invalid TLS configuration: %w", err)
			}
		}
		return cfg.listener, tlsEnabled, nil
	}

	address := startupResolveAddress(cfg.addr)
	listener, err := net.Listen("tcp", address)
	if err != nil {
		return nil, tlsEnabled, fmt.Errorf("listen on %s failed: %w", address, err)
	}

	if tlsEnabled {
		if err := validateTLSKeyPair(cfg.certFile, cfg.keyFile); err != nil {
			_ = listener.Close()
			return nil, true, fmt.Errorf("invalid TLS configuration for %s: %w", address, err)
		}
	}

	return listener, tlsEnabled, nil
}

func validateTLSKeyPair(certFile, keyFile string) error {
	_, err := tls.LoadX509KeyPair(certFile, keyFile)
	return err
}

func startupResolveAddress(addr string) string {
	if addr == "" {
		// Match Engine.Run's zero-argument resolution (PORT env / :8080).
		return resolveAddress(nil)
	}
	return resolveAddress([]string{addr})
}

func applyStartupMode(value string) error {
	switch value {
	case DebugMode, ReleaseMode, TestMode:
		SetMode(value)
		return nil
	default:
		return fmt.Errorf("gin mode unknown: %s (available mode: debug release test)", value)
	}
}

// modeStateSnapshot captures the process-global gin mode.
type modeStateSnapshot struct {
	code int32
	name string
}

func snapshotModeState() modeStateSnapshot {
	name, _ := modeName.Load().(string)
	return modeStateSnapshot{
		code: atomic.LoadInt32(&ginMode),
		name: name,
	}
}

func (snapshot modeStateSnapshot) restore() {
	atomic.StoreInt32(&ginMode, snapshot.code)
	if snapshot.name != "" {
		modeName.Store(snapshot.name)
	}
}

// routingStateSnapshot captures the mutable route tables and their derived
// counters. Route registration only appends method trees/nodes and bumps
// maxParams/maxSections, so restoring the deep-copied trees fully undoes the
// routes a transaction mounted.
type routingStateSnapshot struct {
	trees       methodTrees
	maxParams   uint16
	maxSections uint16
}

func snapshotRoutingState(engine *Engine) routingStateSnapshot {
	return routingStateSnapshot{
		trees:       cloneMethodTrees(engine.trees),
		maxParams:   engine.maxParams,
		maxSections: engine.maxSections,
	}
}

func (snapshot routingStateSnapshot) restore(engine *Engine) {
	engine.trees = snapshot.trees
	engine.maxParams = snapshot.maxParams
	engine.maxSections = snapshot.maxSections
}

func cloneMethodTrees(trees methodTrees) methodTrees {
	if trees == nil {
		return nil
	}
	cloned := make(methodTrees, len(trees))
	for i, tree := range trees {
		cloned[i] = methodTree{method: tree.method, root: cloneRouteNode(tree.root)}
	}
	return cloned
}

func cloneRouteNode(n *node) *node {
	if n == nil {
		return nil
	}
	clone := *n // copies scalar fields and string headers; strings are immutable.
	if n.children != nil {
		clone.children = make([]*node, len(n.children))
		for i, child := range n.children {
			clone.children[i] = cloneRouteNode(child)
		}
	}
	// The handlers chain is assembled once at registration and never mutated
	// afterwards, so sharing its backing array with the snapshot is safe.
	return &clone
}

type debugRouteInfo struct {
	Method  string `json:"method"`
	Path    string `json:"path"`
	Handler string `json:"handler"`
}

type debugStartupInfo struct {
	Mode          string             `json:"mode"`
	PublishedMode string             `json:"published_mode"`
	Prefix        string             `json:"debug_route_prefix"`
	RouteCount    int                `json:"route_count"`
	Uptime        string             `json:"uptime"`
	Diagnostics   *DiagnosticsReport `json:"diagnostics,omitempty"`
}

// mountDebugRoutes registers the transaction's diagnostic routes on the
// engine. If the prefix was already published by an earlier Startup on the same
// engine (for example a restart after graceful shutdown), mounting is skipped
// to avoid gin's duplicate-registration panic.
func (tx *startupTransaction) mountDebugRoutes(prefix string, diag *diagnosticsRunner, publishedMode string) {
	engine := tx.engine
	if routeAlreadyRegistered(engine, prefix) {
		return
	}

	summaryHandler := func(c *Context) {
		info := debugStartupInfo{
			Mode:          Mode(),
			PublishedMode: publishedMode,
			Prefix:        prefix,
			RouteCount:    len(engine.Routes()),
			Uptime:        time.Since(tx.startedAt).Round(time.Millisecond).String(),
		}
		if diag != nil {
			if report := diag.latestReport(); report != nil {
				info.Diagnostics = report
			}
		}
		c.JSON(http.StatusOK, info)
	}

	routesHandler := func(c *Context) {
		routes := engine.Routes()
		infos := make([]debugRouteInfo, 0, len(routes))
		for _, route := range routes {
			infos = append(infos, debugRouteInfo{
				Method:  route.Method,
				Path:    route.Path,
				Handler: route.Handler,
			})
		}
		c.JSON(http.StatusOK, H{"routes": infos})
	}

	engine.GET(prefix, summaryHandler)
	engine.GET(prefix+"/routes", routesHandler)
}

func routeAlreadyRegistered(engine *Engine, path string) bool {
	for _, route := range engine.Routes() {
		if route.Path == path {
			return true
		}
	}
	return false
}

// diagnosticsRunner runs the periodic diagnostics ticker and owns its
// lifecycle. stop is synchronous: when it returns the goroutine has exited
// and no sink call is still in flight.
type diagnosticsRunner struct {
	interval      time.Duration
	sink          DiagnosticsFunc
	engine        *Engine
	publishedMode string
	startedAt     time.Time

	tick   atomic.Int64
	latest atomic.Pointer[DiagnosticsReport]

	stopOnce sync.Once
	stopCh   chan struct{}
	doneCh   chan struct{}
}

func newDiagnosticsRunner(interval time.Duration, sink DiagnosticsFunc, engine *Engine, publishedMode string) *diagnosticsRunner {
	if interval <= 0 {
		interval = DefaultDiagnosticsInterval
	}
	runner := &diagnosticsRunner{
		interval:      interval,
		sink:          sink,
		engine:        engine,
		publishedMode: publishedMode,
		startedAt:     time.Now(),
		stopCh:        make(chan struct{}),
		doneCh:        make(chan struct{}),
	}
	return runner
}

// start launches the periodic emission loop. It is separated from construction
// so the startup transaction can finish route-table normalization before the
// runner starts reading the trees.
func (d *diagnosticsRunner) start() {
	go d.loop()
}

func (d *diagnosticsRunner) loop() {
	defer close(d.doneCh)

	ticker := time.NewTicker(d.interval)
	defer ticker.Stop()

	for {
		select {
		case <-d.stopCh:
			return
		case now := <-ticker.C:
			d.emit(now)
		}
	}
}

func (d *diagnosticsRunner) emit(now time.Time) {
	report := DiagnosticsReport{
		Time:          now,
		Uptime:        now.Sub(d.startedAt),
		Mode:          Mode(),
		PublishedMode: d.publishedMode,
		RouteCount:    len(d.engine.Routes()),
		Tick:          d.tick.Add(1),
		Goroutines:    runtime.NumGoroutine(),
	}
	d.latest.Store(&report)

	if d.sink != nil {
		d.sink(report)
		return
	}

	debugPrint("[diagnostics] tick=%d mode=%s published_mode=%s routes=%d uptime=%s goroutines=%d\n",
		report.Tick, report.Mode, report.PublishedMode, report.RouteCount, report.Uptime, report.Goroutines)
}

func (d *diagnosticsRunner) latestReport() *DiagnosticsReport {
	return d.latest.Load()
}

func (d *diagnosticsRunner) stop() {
	d.stopOnce.Do(func() {
		close(d.stopCh)
	})
	<-d.doneCh
}

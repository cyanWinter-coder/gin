// Copyright 2014 Manu Martinez-Almeida. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package gin

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"sort"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// restoreGlobalMode saves the current process-wide gin mode and restores it
// when the test finishes. The mode is global state shared by every test in the
// package, so each startup test must put it back.
func restoreGlobalMode(t *testing.T) {
	t.Helper()
	snapshot := snapshotModeState()
	t.Cleanup(snapshot.restore)
}

func routeSignatures(routes RoutesInfo) []string {
	signatures := make([]string, 0, len(routes))
	for _, route := range routes {
		signatures = append(signatures, route.Method+" "+route.Path)
	}
	sort.Strings(signatures)
	return signatures
}

func testHTTPClient(t *testing.T, insecureTLS bool) *http.Client {
	t.Helper()
	transport := &http.Transport{}
	if insecureTLS {
		transport.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12, InsecureSkipVerify: true}
	}
	return &http.Client{Transport: transport, Timeout: 3 * time.Second}
}

func waitForHTTPStatus(t *testing.T, client *http.Client, url string, wantStatus int) {
	t.Helper()
	require.Eventually(t, func() bool {
		resp, err := client.Get(url)
		if err != nil {
			return false
		}
		defer resp.Body.Close()
		_, _ = io.Copy(io.Discard, resp.Body)
		return resp.StatusCode == wantStatus
	}, 3*time.Second, 10*time.Millisecond, "expected %s to return status %d", url, wantStatus)
}

func httpBodyString(t *testing.T, client *http.Client, url string) (int, string) {
	t.Helper()
	resp, err := client.Get(url)
	require.NoError(t, err)
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp.StatusCode, string(body)
}

// occupyTCPAddress binds a listener on an ephemeral port and returns its
// address. The listener stays open until the test cleanup runs, so a second
// bind to the same address fails exactly like a port conflict.
func occupyTCPAddress(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })
	return listener.Addr().String()
}

// TestEngineStartRollbackOnListenFailure is the core transaction scenario:
// binding fails (port already taken) after the mode change, debug routes and
// the diagnostics goroutine were staged. Rollback must restore the mode and
// route table, stop diagnostics, and leave the engine retry-ready without
// duplicate registration.
func TestEngineStartRollbackOnListenFailure(t *testing.T) {
	restoreGlobalMode(t)
	SetMode(ReleaseMode)

	engine := New()
	engine.GET("/app", func(c *Context) {
		c.String(http.StatusOK, "app-ok")
	})

	occupiedAddr := occupyTCPAddress(t)

	var diagnosticsTicks atomic.Int64
	sink := func(DiagnosticsReport) {
		diagnosticsTicks.Add(1)
	}
	const debugPrefix = "/debug/gin-rollback-listen"

	startup, err := engine.Start(
		WithAddr(occupiedAddr),
		WithStartupMode(DebugMode),
		WithDebugRoutes(debugPrefix),
		WithDiagnostics(5*time.Millisecond, sink),
	)
	require.Nil(t, startup)
	require.Error(t, err)
	require.ErrorContains(t, err, "listen on")
	require.ErrorContains(t, err, "address already in use")

	// The writable global mode is restored to the pre-startup value.
	assert.Equal(t, ReleaseMode, Mode())
	assert.False(t, IsDebugging())

	// The staged debug routes are gone; only the pre-existing app route stays.
	assert.Equal(t, []string{"GET /app"}, routeSignatures(engine.Routes()))

	// The background diagnostics runner was stopped synchronously by
	// rollback: no further reports may arrive.
	time.Sleep(50 * time.Millisecond)
	ticksAfterRollback := diagnosticsTicks.Load()
	time.Sleep(100 * time.Millisecond)
	assert.Equal(t, ticksAfterRollback, diagnosticsTicks.Load(),
		"diagnostics goroutine must not emit after a rolled-back startup")

	// Retry on a free port with the same debug prefix: the rolled-back
	// registration must not cause a duplicate-route panic.
	started, err := engine.Start(
		WithAddr("127.0.0.1:0"),
		WithStartupMode(ReleaseMode),
		WithDebugRoutes(debugPrefix),
		WithDiagnostics(5*time.Millisecond, sink),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = started.Close() })

	client := testHTTPClient(t, false)
	appURL := "http://" + started.Addr() + "/app"
	waitForHTTPStatus(t, client, appURL, http.StatusOK)
	status, body := httpBodyString(t, client, appURL)
	assert.Equal(t, http.StatusOK, status)
	assert.Equal(t, "app-ok", body)

	routesURL := "http://" + started.Addr() + debugPrefix + "/routes"
	waitForHTTPStatus(t, client, routesURL, http.StatusOK)
	_, routesBody := httpBodyString(t, client, routesURL)
	assert.Contains(t, routesBody, debugPrefix)
	assert.Contains(t, routesBody, debugPrefix+"/routes")
	assert.Contains(t, routesBody, "/app")

	signatures := routeSignatures(engine.Routes())
	assert.Contains(t, signatures, "GET "+debugPrefix)
	assert.Contains(t, signatures, "GET "+debugPrefix+"/routes")
	assert.Contains(t, signatures, "GET /app")

	// Graceful shutdown stops the committed diagnostics runner too.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	require.NoError(t, started.Shutdown(ctx))
	select {
	case <-started.diag.doneCh:
	case <-time.After(time.Second):
		t.Fatal("committed diagnostics runner was not stopped by Shutdown")
	}

	// A second in-process retry after a normal shutdown reuses the published
	// debug prefix instead of panicking on duplicate registration.
	restarted, err := engine.Start(
		WithAddr("127.0.0.1:0"),
		WithDebugRoutes(debugPrefix),
	)
	require.NoError(t, err)
	defer func() { _ = restarted.Close() }()

	restartClient := testHTTPClient(t, false)
	summaryURL := "http://" + restarted.Addr() + debugPrefix
	waitForHTTPStatus(t, restartClient, summaryURL, http.StatusOK)
	status, summaryBody := httpBodyString(t, restartClient, summaryURL)
	assert.Equal(t, http.StatusOK, status)
	assert.Contains(t, summaryBody, `"debug_route_prefix":"`+debugPrefix+`"`)

	restartCtx, restartCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer restartCancel()
	require.NoError(t, restarted.Shutdown(restartCtx))
}

// TestEngineStartRollbackOnInvalidTLS verifies that an invalid TLS key pair is
// rejected during transaction preparation and leaves the same clean
// pre-startup state as a bind failure; a valid TLS retry then serves HTTPS.
func TestEngineStartRollbackOnInvalidTLS(t *testing.T) {
	restoreGlobalMode(t)
	SetMode(ReleaseMode)

	engine := New()
	engine.GET("/secure-app", func(c *Context) {
		c.String(http.StatusOK, "secure-ok")
	})

	var ticks atomic.Int64
	const debugPrefix = "/debug/gin-rollback-tls"

	startup, err := engine.Start(
		WithAddr("127.0.0.1:0"),
		WithTLS("./testdata/certificate/does-not-exist.pem", "./testdata/certificate/does-not-exist.key"),
		WithStartupMode(DebugMode),
		WithDebugRoutes(debugPrefix),
		WithDiagnostics(5*time.Millisecond, func(DiagnosticsReport) { ticks.Add(1) }),
	)
	require.Nil(t, startup)
	require.Error(t, err)
	require.ErrorContains(t, err, "invalid TLS configuration")

	assert.Equal(t, ReleaseMode, Mode())
	assert.Equal(t, []string{"GET /secure-app"}, routeSignatures(engine.Routes()))

	time.Sleep(50 * time.Millisecond)
	ticksAfterRollback := ticks.Load()
	time.Sleep(100 * time.Millisecond)
	assert.Equal(t, ticksAfterRollback, ticks.Load())

	// Retry with the repository's valid test certificate.
	started, err := engine.Start(
		WithAddr("127.0.0.1:0"),
		WithTLS("./testdata/certificate/cert.pem", "./testdata/certificate/key.pem"),
		WithDebugRoutes(debugPrefix),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = started.Close() })

	client := testHTTPClient(t, true)
	secureURL := "https://" + started.Addr() + "/secure-app"
	waitForHTTPStatus(t, client, secureURL, http.StatusOK)
	status, body := httpBodyString(t, client, secureURL)
	assert.Equal(t, http.StatusOK, status)
	assert.Equal(t, "secure-ok", body)

	summaryURL := "https://" + started.Addr() + debugPrefix
	waitForHTTPStatus(t, client, summaryURL, http.StatusOK)
	status, summaryBody := httpBodyString(t, client, summaryURL)
	assert.Equal(t, http.StatusOK, status)
	var summary map[string]any
	require.NoError(t, json.Unmarshal([]byte(summaryBody), &summary))
	assert.Equal(t, ReleaseMode, summary["mode"])
	// No WithStartupMode on the retry, so the published mode is the restored one.
	assert.Equal(t, ReleaseMode, summary["published_mode"])

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	require.NoError(t, started.Shutdown(ctx))
}

// TestEngineStartModeSwitchDoesNotChangePublishedRoutes locks the guarantee
// that flipping the global mode while the server is running never mutates the
// published route table or the diagnostic routes.
func TestEngineStartModeSwitchDoesNotChangePublishedRoutes(t *testing.T) {
	restoreGlobalMode(t)
	SetMode(ReleaseMode)

	engine := New()
	engine.GET("/mode-app", func(c *Context) {
		c.String(http.StatusOK, "mode-app-ok")
	})

	const debugPrefix = "/debug/gin-mode-immutable"
	started, err := engine.Start(
		WithAddr("127.0.0.1:0"),
		WithStartupMode(DebugMode),
		WithDebugRoutes(debugPrefix),
		WithDiagnostics(10*time.Millisecond, nil), // default debug-print sink
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = started.Close() })

	assert.Equal(t, DebugMode, Mode())
	routesBeforeSwitch := routeSignatures(engine.Routes())
	require.Contains(t, routesBeforeSwitch, "GET "+debugPrefix)

	// Runtime mode switch: the published routes must stay byte-for-byte equal
	// as method+path signatures, and the debug routes must still be served.
	SetMode(ReleaseMode)
	assert.False(t, IsDebugging())
	assert.Equal(t, routesBeforeSwitch, routeSignatures(engine.Routes()))

	client := testHTTPClient(t, false)
	routesURL := "http://" + started.Addr() + debugPrefix + "/routes"
	waitForHTTPStatus(t, client, routesURL, http.StatusOK)
	status, routesBody := httpBodyString(t, client, routesURL)
	assert.Equal(t, http.StatusOK, status)
	assert.Contains(t, routesBody, debugPrefix)
	assert.Contains(t, routesBody, "/mode-app")

	summaryURL := "http://" + started.Addr() + debugPrefix
	_, summaryBody := httpBodyString(t, client, summaryURL)
	var summary map[string]any
	require.NoError(t, json.Unmarshal([]byte(summaryBody), &summary))
	assert.Equal(t, ReleaseMode, summary["mode"])
	assert.Equal(t, DebugMode, summary["published_mode"])

	// The diagnostics runner keeps emitting and observes the current mode,
	// while the published mode snapshot remains the startup mode.
	require.Eventually(t, func() bool {
		report := started.diag.latestReport()
		return report != nil && report.Mode == ReleaseMode && report.PublishedMode == DebugMode
	}, 2*time.Second, 10*time.Millisecond)

	// Switching back to debug changes neither the route table nor the routes.
	SetMode(DebugMode)
	assert.Equal(t, routesBeforeSwitch, routeSignatures(engine.Routes()))
	waitForHTTPStatus(t, client, routesURL, http.StatusOK)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	require.NoError(t, started.Shutdown(ctx))
}

// TestEngineStartGracefulShutdownDrainsInFlight verifies Shutdown waits for an
// in-flight handler to finish and then returns nil, while diagnostics stop.
func TestEngineStartGracefulShutdownDrainsInFlight(t *testing.T) {
	restoreGlobalMode(t)
	SetMode(TestMode)

	engine := New()
	entered := make(chan struct{})
	release := make(chan struct{})
	engine.GET("/slow", func(c *Context) {
		close(entered)
		<-release
		c.String(http.StatusOK, "slow-done")
	})

	var ticks atomic.Int64
	started, err := engine.Start(
		WithAddr("127.0.0.1:0"),
		WithDiagnostics(5*time.Millisecond, func(DiagnosticsReport) { ticks.Add(1) }),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = started.Close() })

	client := testHTTPClient(t, false)
	responseCh := make(chan *http.Response, 1)
	requestErrCh := make(chan error, 1)
	go func() {
		resp, err := client.Get("http://" + started.Addr() + "/slow")
		if err != nil {
			requestErrCh <- err
			return
		}
		responseCh <- resp
	}()

	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("slow handler was not entered")
	}

	shutdownErrCh := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		shutdownErrCh <- started.Shutdown(ctx)
	}()

	// Let Shutdown reach the connection-draining wait before releasing the
	// handler. The synchronization under test is Server.Shutdown itself.
	time.Sleep(100 * time.Millisecond)
	close(release)

	select {
	case resp := <-responseCh:
		body, readErr := io.ReadAll(resp.Body)
		require.NoError(t, readErr)
		_ = resp.Body.Close()
		assert.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Equal(t, "slow-done", string(body))
	case err := <-requestErrCh:
		t.Fatalf("in-flight request failed during shutdown: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("in-flight request did not complete after releasing handler")
	}

	select {
	case shutdownErr := <-shutdownErrCh:
		require.NoError(t, shutdownErr)
	case <-time.After(3 * time.Second):
		t.Fatal("Shutdown did not return after the in-flight request completed")
	}

	select {
	case <-started.diag.doneCh:
	case <-time.After(time.Second):
		t.Fatal("diagnostics runner was not stopped after graceful shutdown")
	}
}

// TestEngineStartRejectsOverlappingStartup ensures one engine cannot run two
// transactional startups at once and becomes startable again after stop.
func TestEngineStartRejectsOverlappingStartup(t *testing.T) {
	restoreGlobalMode(t)

	engine := New()
	first, err := engine.Start(WithAddr("127.0.0.1:0"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = first.Close() })

	second, err := engine.Start(WithAddr("127.0.0.1:0"))
	require.Nil(t, second)
	require.ErrorIs(t, err, ErrStartupAlreadyRunning)

	require.NoError(t, first.Close())

	third, err := engine.Start(WithAddr("127.0.0.1:0"))
	require.NoError(t, err)
	require.NoError(t, third.Close())
}

// TestEngineStartInvalidModeRollsBack verifies an unknown startup mode is a
// transaction error without mutating the global mode.
func TestEngineStartInvalidModeRollsBack(t *testing.T) {
	restoreGlobalMode(t)
	SetMode(TestMode)

	engine := New()
	engine.GET("/keep", func(c *Context) { c.String(http.StatusOK, "keep") })

	startup, err := engine.Start(
		WithAddr("127.0.0.1:0"),
		WithStartupMode("not-a-real-mode"),
		WithDebugRoutes("/debug/gin-bad-mode"),
	)
	require.Nil(t, startup)
	require.ErrorContains(t, err, "gin mode unknown")
	assert.Equal(t, TestMode, Mode())
	assert.Equal(t, []string{"GET /keep"}, routeSignatures(engine.Routes()))
}

// TestEngineStartDebugOutputRemainsExplainable checks that the transactional
// path keeps emitting the familiar [GIN-debug] route table and listening
// lines through the existing debug writer.
func TestEngineStartDebugOutputRemainsExplainable(t *testing.T) {
	restoreGlobalMode(t)

	var output bytes.Buffer
	originalWriter := DefaultWriter
	DefaultWriter = &output
	t.Cleanup(func() { DefaultWriter = originalWriter })

	SetMode(DebugMode)
	engine := New()
	engine.GET("/explain-app", func(c *Context) { c.String(http.StatusOK, "ok") })

	const debugPrefix = "/debug/gin-explain"
	started, err := engine.Start(
		WithAddr("127.0.0.1:0"),
		WithDebugRoutes(debugPrefix),
	)
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	require.NoError(t, started.Shutdown(ctx))

	logOutput := output.String()
	assert.Contains(t, logOutput, `Running in "debug" mode`)
	assert.Contains(t, logOutput, "[GIN-debug]")
	assert.Contains(t, logOutput, "/explain-app")
	assert.Contains(t, logOutput, debugPrefix)
	assert.Contains(t, logOutput, "Listening and serving HTTP on 127.0.0.1:")
}

// TestDiagnosticsRunnerStops deterministically checks the ticker lifecycle.
func TestDiagnosticsRunnerStops(t *testing.T) {
	restoreGlobalMode(t)
	SetMode(TestMode)

	var ticks atomic.Int64
	runner := newDiagnosticsRunner(2*time.Millisecond, func(DiagnosticsReport) {
		ticks.Add(1)
	}, New(), TestMode)
	runner.start()

	require.Eventually(t, func() bool {
		return ticks.Load() >= 3
	}, time.Second, 5*time.Millisecond)

	runner.stop()
	select {
	case <-runner.doneCh:
	case <-time.After(time.Second):
		t.Fatal("diagnostics runner did not exit after stop")
	}

	ticksAtStop := ticks.Load()
	time.Sleep(30 * time.Millisecond)
	assert.Equal(t, ticksAtStop, ticks.Load(), "ticker must not fire after stop")
}

// Copyright 2026 Manu Martinez-Almeida. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package gin_test

import (
	"context"
	"io"
	"net"
	"net/http"
	"sort"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// routeSignatures returns sorted "METHOD path" strings for the published routes.
func acceptanceRouteSignatures(t *testing.T, engine *gin.Engine) []string {
	t.Helper()
	routes := engine.Routes()
	signatures := make([]string, 0, len(routes))
	for _, route := range routes {
		signatures = append(signatures, route.Method+" "+route.Path)
	}
	sort.Strings(signatures)
	return signatures
}

func acceptanceGet(t *testing.T, url string) (int, string) {
	t.Helper()
	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Get(url)
	require.NoError(t, err)
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp.StatusCode, string(body)
}

func acceptanceWaitReady(t *testing.T, url string, want int) {
	t.Helper()
	client := &http.Client{Timeout: 200 * time.Millisecond}
	require.Eventually(t, func() bool {
		resp, err := client.Get(url)
		if err != nil {
			return false
		}
		defer resp.Body.Close()
		_, _ = io.Copy(io.Discard, resp.Body)
		return resp.StatusCode == want
	}, 3*time.Second, 10*time.Millisecond)
}

// TestStartupTransaction is the end-to-end acceptance scenario for the
// rollbackable startup transaction described in the task:
//
//   - a failed bind (port already in use) rolls back the staged mode change,
//     debug routes and diagnostics, and reports the error;
//   - retrying in the same process on a free port succeeds without duplicate
//     route registration and serves both application and debug routes;
//   - switching the global mode while running does not change the published
//     route table or the debug routes;
//   - graceful shutdown stops the server and background diagnostics.
//
// It exercises only the exported gin API, so it also documents the intended
// usage of Engine.Start.
func TestStartupTransaction(t *testing.T) {
	previousMode := gin.Mode()
	t.Cleanup(func() { gin.SetMode(previousMode) })
	gin.SetMode(gin.ReleaseMode)

	engine := gin.New()
	engine.GET("/orders", func(c *gin.Context) {
		c.String(http.StatusOK, "orders-ok")
	})

	// Hold an ephemeral port so the first transaction fails at bind time.
	occupied, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = occupied.Close() })

	var diagnosticReports atomic.Int64
	prefix := "/debug/gin-acceptance"

	// First attempt: mode change + debug routes + diagnostics are staged,
	// but binding fails. The transaction must roll everything back.
	failed, startErr := engine.Start(
		gin.WithAddr(occupied.Addr().String()),
		gin.WithStartupMode(gin.DebugMode),
		gin.WithDebugRoutes(prefix),
		gin.WithDiagnostics(5*time.Millisecond, func(gin.DiagnosticsReport) {
			diagnosticReports.Add(1)
		}),
	)
	require.Nil(t, failed)
	require.Error(t, startErr)
	assert.Contains(t, startErr.Error(), "listen on")

	// Global mode is restored.
	assert.Equal(t, gin.ReleaseMode, gin.Mode())
	assert.False(t, gin.IsDebugging())

	// Debug routes were rolled back; the application route remains.
	assert.Equal(t, []string{"GET /orders"}, acceptanceRouteSignatures(t, engine))

	// Diagnostics were stopped with the transaction: no further reports.
	time.Sleep(50 * time.Millisecond)
	reportsAfterRollback := diagnosticReports.Load()
	time.Sleep(100 * time.Millisecond)
	assert.Equal(t, reportsAfterRollback, diagnosticReports.Load())

	// Retry on an ephemeral port with the same debug prefix: no duplicate
	// registration panic, and the transaction commits.
	running, err := engine.Start(
		gin.WithAddr("127.0.0.1:0"),
		gin.WithStartupMode(gin.DebugMode),
		gin.WithDebugRoutes(prefix),
		gin.WithDiagnostics(10*time.Millisecond, func(gin.DiagnosticsReport) {
			diagnosticReports.Add(1)
		}),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = running.Close() })

	baseURL := "http://" + running.Addr()
	acceptanceWaitReady(t, baseURL+"/orders", http.StatusOK)
	status, body := acceptanceGet(t, baseURL+"/orders")
	assert.Equal(t, http.StatusOK, status)
	assert.Equal(t, "orders-ok", body)

	routesBeforeModeSwitch := acceptanceRouteSignatures(t, engine)
	assert.Contains(t, routesBeforeModeSwitch, "GET "+prefix)
	assert.Contains(t, routesBeforeModeSwitch, "GET "+prefix+"/routes")

	// Switch mode at runtime: the published route set must not change and the
	// debug routes must keep serving.
	gin.SetMode(gin.ReleaseMode)
	assert.Equal(t, routesBeforeModeSwitch, acceptanceRouteSignatures(t, engine))

	acceptanceWaitReady(t, baseURL+prefix+"/routes", http.StatusOK)
	status, routesBody := acceptanceGet(t, baseURL+prefix+"/routes")
	assert.Equal(t, http.StatusOK, status)
	assert.Contains(t, routesBody, prefix)
	assert.Contains(t, routesBody, "/orders")

	status, summaryBody := acceptanceGet(t, baseURL+prefix)
	assert.Equal(t, http.StatusOK, status)
	assert.Contains(t, summaryBody, `"mode":"release"`)
	assert.Contains(t, summaryBody, `"published_mode":"debug"`)

	// Graceful shutdown drains and stops background work.
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	require.NoError(t, running.Shutdown(shutdownCtx))

	// After shutdown the listener is closed; a fresh transaction on the same
	// engine and prefix starts cleanly (routes are reused, not duplicated).
	restarted, err := engine.Start(gin.WithAddr("127.0.0.1:0"), gin.WithDebugRoutes(prefix))
	require.NoError(t, err)
	defer func() { _ = restarted.Close() }()

	restartBase := "http://" + restarted.Addr()
	acceptanceWaitReady(t, restartBase+prefix, http.StatusOK)
	status, _ = acceptanceGet(t, restartBase+prefix)
	assert.Equal(t, http.StatusOK, status)

	restartCtx, restartCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer restartCancel()
	require.NoError(t, restarted.Shutdown(restartCtx))
}

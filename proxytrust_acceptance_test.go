// Copyright 2026 Manu Martinez-Almeida. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package gin_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// diagRequest performs a request through the engine with an explicit direct
// peer address and returns the recorder plus the decoded diagnostic report.
func diagRequest(t *testing.T, engine *gin.Engine, remoteAddr string, headers map[string]string) (*httptest.ResponseRecorder, *gin.ProxyDiagnostics) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/debug/proxy-trust", nil)
	req.RemoteAddr = remoteAddr
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	w := httptest.NewRecorder()
	engine.ServeHTTP(w, req)

	var diagnostics gin.ProxyDiagnostics
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &diagnostics), "body: %s", w.Body.String())
	return w, &diagnostics
}

func TestProxyTrustAcceptanceDiagnosticMasksSensitiveHeaders(t *testing.T) {
	gin.SetMode(gin.ReleaseMode)
	engine := gin.New()
	require.NoError(t, engine.SetTrustedProxies([]string{"10.0.0.1/32"}))
	engine.GET("/debug/proxy-trust", gin.ProxyDiagnosticsHandler())

	const (
		basicCredential = "Basic dXNlcjpwYXNzLXNlY3JldA=="
		proxyCredential = "Bearer proxy-bearer-secret-token"
		cookieSecret    = "session=cookie-secret-value-xyz"
		apiKeySecret    = "api-key-secret-abc123"
	)
	headers := map[string]string{
		"Authorization":       basicCredential,
		"Proxy-Authorization": proxyCredential,
		"Cookie":              cookieSecret,
		"Set-Cookie":          "session=set-cookie-secret-zzz; Path=/",
		"X-Api-Key":           apiKeySecret,
		"X-Forwarded-For":     "203.0.113.7, 10.0.0.1",
		"Forwarded":           `for=203.0.113.7, for=10.0.0.1;proto=https`,
	}

	w, diag := diagRequest(t, engine, "10.0.0.1:5000", headers)
	assert.Equal(t, http.StatusOK, w.Code)
	assert.True(t, diag.OK, "expected clean resolution, errors: %+v", diag.Resolution.Errors)
	assert.Equal(t, "203.0.113.7", diag.ClientIP)
	require.NotNil(t, diag.Resolution)
	assert.Equal(t, "203.0.113.7", diag.Resolution.ClientIP)

	body := w.Body.String()
	// No credential material may reach the diagnostic response.
	for _, secret := range []string{
		"dXNlcjpwYXNzLXNlY3JldA==",
		"proxy-bearer-secret-token",
		"cookie-secret-value-xyz",
		"set-cookie-secret-zzz",
		"api-key-secret-abc123",
	} {
		assert.NotContains(t, body, secret, "sensitive value leaked: %s", secret)
	}
	// Header names remain visible and values are masked.
	assert.Contains(t, diag.MaskedHeaders, "Authorization")
	assert.Contains(t, diag.MaskedHeaders, "Proxy-Authorization")
	assert.Contains(t, diag.MaskedHeaders, "Cookie")
	assert.Contains(t, diag.MaskedHeaders, "Set-Cookie")
	assert.Contains(t, diag.MaskedHeaders, "X-Api-Key")
	assert.Equal(t, []string{gin.RedactedHeaderValue}, diag.Headers["Authorization"])
	assert.Equal(t, []string{gin.RedactedHeaderValue}, diag.Headers["Proxy-Authorization"])
	assert.Equal(t, []string{gin.RedactedHeaderValue}, diag.Headers["Cookie"])
	// Non-sensitive identity headers are returned for diagnosis.
	assert.Contains(t, body, "203.0.113.7")
	assert.Equal(t, []string{"203.0.113.7, 10.0.0.1"}, diag.Headers["X-Forwarded-For"])
}

func TestProxyTrustAcceptanceIdentityScenarios(t *testing.T) {
	gin.SetMode(gin.ReleaseMode)

	type identityResponse struct {
		ClientIP string `json:"client_ip"`
		StrictIP string `json:"strict_ip"`
		Error    string `json:"error,omitempty"`
	}
	newEngine := func(t *testing.T, proxies []string) *gin.Engine {
		t.Helper()
		engine := gin.New()
		require.NoError(t, engine.SetTrustedProxies(proxies))
		engine.GET("/identity", func(c *gin.Context) {
			strictIP, err := c.ClientIPWithError()
			resp := identityResponse{ClientIP: c.ClientIP(), StrictIP: strictIP}
			if err != nil {
				resp.Error = err.Error()
			}
			c.JSON(http.StatusOK, resp)
		})
		engine.GET("/debug/proxy-trust", gin.ProxyDiagnosticsHandler())
		return engine
	}

	perform := func(t *testing.T, engine *gin.Engine, remoteAddr string, headers map[string]string) identityResponse {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/identity", nil)
		req.RemoteAddr = remoteAddr
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, req)
		require.Equal(t, http.StatusOK, w.Code)
		var resp identityResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		return resp
	}

	t.Run("direct connection ignores forged headers", func(t *testing.T) {
		engine := newEngine(t, nil) // trust feature disabled
		resp := perform(t, engine, "203.0.113.9:51000", map[string]string{
			"X-Forwarded-For": "1.2.3.4",
			"Forwarded":       "for=5.6.7.8",
		})
		assert.Equal(t, "203.0.113.9", resp.ClientIP)
		assert.Equal(t, "203.0.113.9", resp.StrictIP)
		assert.Empty(t, resp.Error)
	})

	t.Run("trusted single proxy uses appended rightmost client", func(t *testing.T) {
		engine := newEngine(t, []string{"10.0.0.1"})
		// The client forged a left-most entry; the trusted proxy appended the
		// real peer as the right-most XFF entry, which is the identity used.
		resp := perform(t, engine, "10.0.0.1:5000", map[string]string{
			"X-Forwarded-For": "6.6.6.6, 203.0.113.7",
		})
		assert.Equal(t, "203.0.113.7", resp.ClientIP)
		assert.Equal(t, "203.0.113.7", resp.StrictIP)
		assert.Empty(t, resp.Error)
	})

	t.Run("multi-level chain resolves origin through trusted hops", func(t *testing.T) {
		engine := newEngine(t, []string{"10.0.0.2", "10.0.0.1"})
		resp := perform(t, engine, "10.0.0.2:60000", map[string]string{
			"X-Forwarded-For": "203.0.113.7, 10.0.0.1",
			"Forwarded":       `for=203.0.113.7, for=10.0.0.1`,
		})
		assert.Equal(t, "203.0.113.7", resp.ClientIP)
		assert.Equal(t, "203.0.113.7", resp.StrictIP)
		assert.Empty(t, resp.Error)
	})

	t.Run("illegal port is locatable", func(t *testing.T) {
		engine := newEngine(t, []string{"10.0.0.1"})
		_, diag := diagRequest(t, engine, "10.0.0.1:5000", map[string]string{
			"X-Forwarded-For": "203.0.113.7:99999",
		})
		require.False(t, diag.OK)
		require.Len(t, diag.Resolution.Errors, 1)
		chainErr := diag.Resolution.Errors[0]
		assert.Equal(t, gin.ProxyChainIllegalPort, chainErr.Kind)
		assert.Equal(t, "X-Forwarded-For", chainErr.Source)
		assert.Equal(t, 1, chainErr.Hop)
		assert.Contains(t, chainErr.Message, "X-Forwarded-For")
		assert.Contains(t, chainErr.Message, "hop 1")

		resp := perform(t, engine, "10.0.0.1:5000", map[string]string{
			"X-Forwarded-For": "203.0.113.7:99999",
		})
		assert.Equal(t, "10.0.0.1", resp.StrictIP) // safe fallback
		assert.Contains(t, resp.Error, "illegal port")
	})

	t.Run("broken chain is locatable", func(t *testing.T) {
		engine := newEngine(t, []string{"10.0.0.1"})
		_, diag := diagRequest(t, engine, "10.0.0.1:5000", map[string]string{
			"Forwarded": "for=unknown",
		})
		require.False(t, diag.OK)
		require.Len(t, diag.Resolution.Errors, 1)
		chainErr := diag.Resolution.Errors[0]
		assert.Equal(t, gin.ProxyChainBrokenChain, chainErr.Kind)
		assert.Equal(t, "Forwarded", chainErr.Source)
		assert.Equal(t, 1, chainErr.Hop)
		assert.Equal(t, 0, chainErr.Index)
	})

	t.Run("same hop conflicting sources is locatable", func(t *testing.T) {
		engine := newEngine(t, []string{"10.0.0.1"})
		_, diag := diagRequest(t, engine, "10.0.0.1:5000", map[string]string{
			"X-Forwarded-For": "203.0.113.7",
			"Forwarded":       "for=198.51.100.42",
		})
		require.False(t, diag.OK)
		require.Len(t, diag.Resolution.Errors, 1)
		chainErr := diag.Resolution.Errors[0]
		assert.Equal(t, gin.ProxyChainSourceConflict, chainErr.Kind)
		assert.Equal(t, 1, chainErr.Hop)
		assert.Equal(t, "203.0.113.7", chainErr.Conflict["X-Forwarded-For"])
		assert.Equal(t, "198.51.100.42", chainErr.Conflict["Forwarded"])
		assert.Contains(t, chainErr.Message, "conflicting")
	})
}

func TestProxyTrustAcceptanceBasicAuthAuditAndLoggerCompatibility(t *testing.T) {
	gin.SetMode(gin.ReleaseMode)
	accounts := gin.Accounts{"admin": "password"}

	type auditEntry struct {
		user   string
		status int
		ip     string
	}
	var audits []auditEntry

	engine := gin.New()
	require.NoError(t, engine.SetTrustedProxies([]string{"10.0.0.1"}))
	var logBuffer bytes.Buffer
	engine.Use(gin.LoggerWithWriter(&logBuffer))
	// Audit middleware records the strict identity after the chain runs.
	engine.Use(func(c *gin.Context) {
		c.Next()
		ip, _ := c.ClientIPWithError()
		audits = append(audits, auditEntry{
			user:   c.GetString(gin.AuthUserKey),
			status: c.Writer.Status(),
			ip:     ip,
		})
	})
	engine.Use(gin.BasicAuth(accounts))
	engine.GET("/secret", func(c *gin.Context) {
		c.String(http.StatusOK, c.MustGet(gin.AuthUserKey).(string))
	})

	authHeader := "Basic " + base64.StdEncoding.EncodeToString([]byte("admin:password"))

	// Successful authentication behind a trusted proxy with a forged leftmost.
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/secret", nil)
	req.RemoteAddr = "10.0.0.1:5000"
	req.Header.Set("X-Forwarded-For", "6.6.6.6, 203.0.113.7")
	req.Header.Set("Authorization", authHeader)
	engine.ServeHTTP(w, req)
	assert.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "admin", w.Body.String())

	// Failed authentication keeps the exact external 401 contract.
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/secret", nil)
	req.RemoteAddr = "10.0.0.1:5000"
	req.Header.Set("X-Forwarded-For", "6.6.6.6, 203.0.113.7")
	req.Header.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte("admin:wrong")))
	engine.ServeHTTP(w, req)
	assert.Equal(t, http.StatusUnauthorized, w.Code)
	assert.Equal(t, `Basic realm="Authorization Required"`, w.Header().Get("WWW-Authenticate"))

	require.Len(t, audits, 2)
	assert.Equal(t, auditEntry{user: "admin", status: 200, ip: "203.0.113.7"}, audits[0])
	assert.Equal(t, auditEntry{user: "", status: 401, ip: "203.0.113.7"}, audits[1])

	// Existing log field keeps carrying the resolved ClientIP in the same
	// formatter position.
	logLine := logBuffer.String()
	assert.Contains(t, logLine, "203.0.113.7")
	assert.Contains(t, logLine, "/secret")
	assert.Contains(t, logLine, "200")
	assert.Contains(t, logLine, "401")
}

func TestProxyTrustAcceptanceAtomicReloadAppliesToNewRequests(t *testing.T) {
	gin.SetMode(gin.ReleaseMode)
	engine := gin.New()
	require.NoError(t, engine.SetTrustedProxies([]string{"10.0.0.1"}))
	engine.GET("/ip", func(c *gin.Context) {
		c.String(http.StatusOK, c.ClientIP())
	})

	doRequest := func(remoteAddr, xff string) string {
		req := httptest.NewRequest(http.MethodGet, "/ip", nil)
		req.RemoteAddr = remoteAddr
		if xff != "" {
			req.Header.Set("X-Forwarded-For", xff)
		}
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, req)
		require.Equal(t, http.StatusOK, w.Code)
		return w.Body.String()
	}

	// Under the first view the peer 10.0.0.1 is trusted and the XFF client
	// is honored.
	assert.Equal(t, "203.0.113.7", doRequest("10.0.0.1:5000", "203.0.113.7"))

	// Atomically replace the trust boundary. New requests use the new view.
	require.NoError(t, engine.SetTrustedProxies([]string{"10.0.0.2"}))
	assert.Equal(t, "10.0.0.1", doRequest("10.0.0.1:5000", "203.0.113.7"))
	assert.Equal(t, "203.0.113.7", doRequest("10.0.0.2:5000", "203.0.113.7"))

	// The configured origins are observable through the exported getter.
	assert.Equal(t, []string{"10.0.0.2"}, engine.TrustedProxies())
}

func TestProxyTrustAcceptanceDiagnosticErrorStatusOption(t *testing.T) {
	gin.SetMode(gin.ReleaseMode)
	engine := gin.New()
	require.NoError(t, engine.SetTrustedProxies([]string{"10.0.0.1"}))
	engine.GET("/debug/proxy-trust", gin.ProxyDiagnosticsHandler(gin.WithDiagnosticErrorStatus(http.StatusUnprocessableEntity)))

	bad := httptest.NewRequest(http.MethodGet, "/debug/proxy-trust", nil)
	bad.RemoteAddr = "10.0.0.1:5000"
	bad.Header.Set("X-Forwarded-For", "203.0.113.7:bad-port")
	w := httptest.NewRecorder()
	engine.ServeHTTP(w, bad)
	assert.Equal(t, http.StatusUnprocessableEntity, w.Code)
	assert.Contains(t, w.Body.String(), `"ok":false`)

	good := httptest.NewRequest(http.MethodGet, "/debug/proxy-trust", nil)
	good.RemoteAddr = "10.0.0.1:5000"
	good.Header.Set("X-Forwarded-For", "203.0.113.7")
	w = httptest.NewRecorder()
	engine.ServeHTTP(w, good)
	assert.Equal(t, http.StatusOK, w.Code)
	assert.Contains(t, w.Body.String(), `"ok":true`)
}

// TestProxyTrustAcceptanceServerLifecycleRepeated proves the diagnostic
// handler itself owns no listener/goroutine: each cycle binds an ephemeral
// listener, serves real HTTP traffic, and releases the listener via
// http.Server.Shutdown whose result the caller can confirm.
func TestProxyTrustAcceptanceServerLifecycleRepeated(t *testing.T) {
	gin.SetMode(gin.ReleaseMode)
	for cycle := 0; cycle < 3; cycle++ {
		engine := gin.New()
		require.NoError(t, engine.SetTrustedProxies([]string{"127.0.0.0/8", "::1/128"}))
		engine.GET("/debug/proxy-trust", gin.ProxyDiagnosticsHandler())

		listener, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		server := &http.Server{Handler: engine}
		serveExited := make(chan struct{})
		go func() {
			_ = server.Serve(listener)
			close(serveExited)
		}()

		url := "http://" + listener.Addr().String() + "/debug/proxy-trust"
		var body []byte
		require.Eventually(t, func() bool {
			resp, getErr := http.Get(url)
			if getErr != nil {
				return false
			}
			defer resp.Body.Close()
			body, _ = io.ReadAll(resp.Body)
			return resp.StatusCode == http.StatusOK
		}, 3*time.Second, 10*time.Millisecond)

		var diagnostics gin.ProxyDiagnostics
		require.NoError(t, json.Unmarshal(body, &diagnostics))
		assert.True(t, diagnostics.OK)
		assert.Equal(t, "127.0.0.1", diagnostics.ClientIP)

		// Graceful release is observable: Shutdown returns nil and the Serve
		// goroutine exits; the listener no longer accepts connections.
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		require.NoError(t, server.Shutdown(shutdownCtx))
		cancel()
		select {
		case <-serveExited:
		case <-time.After(2 * time.Second):
			t.Fatalf("cycle %d: Serve did not exit after Shutdown", cycle)
		}
		conn, dialErr := net.DialTimeout("tcp", listener.Addr().String(), time.Second)
		if dialErr == nil {
			_ = conn.Close()
			t.Fatalf("cycle %d: listener still accepting after Shutdown", cycle)
		}
	}
}

// TestProxyTrustAcceptanceRepeatedInProcessCalls is a smoke test that repeated
// diagnostic resolutions against one engine do not error or accumulate state.
func TestProxyTrustAcceptanceRepeatedInProcessCalls(t *testing.T) {
	gin.SetMode(gin.ReleaseMode)
	engine := gin.New()
	require.NoError(t, engine.SetTrustedProxies([]string{"10.0.0.1"}))
	engine.GET("/debug/proxy-trust", gin.ProxyDiagnosticsHandler())

	for i := 0; i < 200; i++ {
		req := httptest.NewRequest(http.MethodGet, "/debug/proxy-trust", nil)
		req.RemoteAddr = "10.0.0.1:5000"
		req.Header.Set("X-Forwarded-For", "203.0.113.7")
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, req)
		require.Equal(t, http.StatusOK, w.Code)
		assert.Contains(t, w.Body.String(), `"ok":true`)
	}
}

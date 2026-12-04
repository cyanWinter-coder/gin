// Copyright 2026 Manu Martinez-Almeida. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package gin

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newChainTestRequest(t *testing.T, remoteAddr string) *http.Request {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = remoteAddr
	return req
}

func TestProxyTrustViewPublishAndSnapshot(t *testing.T) {
	engine := New()
	initial := engine.currentTrustView()
	require.NotNil(t, initial)
	assert.Equal(t, uint64(1), initial.version)
	assert.Len(t, initial.cidrs, 2) // default trusts all IPv4 + IPv6

	require.NoError(t, engine.SetTrustedProxies([]string{"10.0.0.1/32"}))
	first := engine.currentTrustView()
	assert.Equal(t, uint64(2), first.version)
	assert.NotSame(t, initial, first)

	// The old snapshot keeps its original trust boundary.
	assert.True(t, initial.trusts(net.ParseIP("1.2.3.4")))
	assert.True(t, first.trusts(net.ParseIP("10.0.0.1")))
	assert.False(t, first.trusts(net.ParseIP("1.2.3.4")))

	// Disabling the feature publishes a view that trusts nothing.
	require.NoError(t, engine.SetTrustedProxies(nil))
	disabled := engine.currentTrustView()
	assert.Equal(t, uint64(3), disabled.version)
	assert.Nil(t, disabled.cidrs)
	assert.False(t, disabled.trusts(net.ParseIP("10.0.0.1")))
	assert.Nil(t, engine.trustedCIDRs)

	// An invalid origin still publishes the compiled prefix (historical
	// behavior) and returns the parse error.
	err := engine.SetTrustedProxies([]string{"10.0.0.0/8", "not-an-ip"})
	require.Error(t, err)
	partial := engine.currentTrustView()
	assert.Len(t, partial.cidrs, 1)
	assert.True(t, partial.trusts(net.ParseIP("10.1.2.3")))
}

func TestParseChainAddress(t *testing.T) {
	tests := []struct {
		name     string
		token    string
		wantIP   string
		wantPort string
		wantKind ProxyChainErrorKind
	}{
		{name: "ipv4", token: "203.0.113.7", wantIP: "203.0.113.7"},
		{name: "ipv4 with port", token: "203.0.113.7:51000", wantIP: "203.0.113.7", wantPort: "51000"},
		{name: "bare ipv6", token: "2001:db8::1", wantIP: "2001:db8::1"},
		{name: "bracketed ipv6", token: "[2001:db8::1]", wantIP: "2001:db8::1"},
		{name: "bracketed ipv6 with port", token: "[2001:db8::1]:443", wantIP: "2001:db8::1", wantPort: "443"},
		{name: "quoted bracketed", token: `"[2001:db8::1]:8443"`, wantIP: "2001:db8::1", wantPort: "8443"},
		{name: "whitespace", token: "  203.0.113.9:8080  ", wantIP: "203.0.113.9", wantPort: "8080"},
		{name: "port zero", token: "203.0.113.7:0", wantIP: "203.0.113.7", wantPort: "0"},
		{name: "empty", token: "   ", wantKind: ProxyChainBrokenChain},
		{name: "not an ip", token: "client.example", wantKind: ProxyChainBrokenChain},
		{name: "unknown", token: "unknown", wantKind: ProxyChainBrokenChain},
		{name: "port too large", token: "203.0.113.7:99999", wantKind: ProxyChainIllegalPort},
		{name: "port non numeric", token: "203.0.113.7:abc", wantKind: ProxyChainIllegalPort},
		{name: "empty port", token: "203.0.113.7:", wantKind: ProxyChainIllegalPort},
		{name: "bracketed empty port", token: "[2001:db8::1]:", wantKind: ProxyChainIllegalPort},
		{name: "negative port", token: "203.0.113.7:-1", wantKind: ProxyChainIllegalPort},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ip, port, chainErr := parseChainAddress(tt.token)
			if tt.wantKind != "" {
				require.NotNil(t, chainErr, "expected error for %q", tt.token)
				assert.Equal(t, tt.wantKind, chainErr.Kind)
				return
			}
			require.Nil(t, chainErr, "unexpected error: %v", chainErr)
			require.NotNil(t, ip)
			assert.Equal(t, tt.wantIP, ip.String())
			assert.Equal(t, tt.wantPort, port)
		})
	}
}

func TestParseForwardedFor(t *testing.T) {
	values := []string{
		`for=203.0.113.7;proto=https;by=10.0.0.1`,
		`for="[2001:db8::1]:443", for=10.0.0.1;by=10.0.0.2`,
		`for="198.51.100.1, 203.0.113.9"`, // comma inside quotes is part of the value
	}
	tokens := parseForwardedFor(values)
	require.Len(t, tokens, 4)
	assert.Equal(t, "203.0.113.7", tokens[0].raw)
	assert.Equal(t, 0, tokens[0].wireIndex)
	assert.Equal(t, "[2001:db8::1]:443", tokens[1].raw)
	assert.Equal(t, 1, tokens[1].wireIndex)
	assert.Equal(t, "10.0.0.1", tokens[2].raw)
	assert.Equal(t, 2, tokens[2].wireIndex)
	assert.Equal(t, "198.51.100.1, 203.0.113.9", tokens[3].raw)
	assert.Equal(t, 3, tokens[3].wireIndex)

	// Parameters other than for are ignored but parsing must not choke.
	elements := splitForwardedElements(`for=1.1.1.1;proto=http, for=2.2.2.2;host=example.com`)
	assert.Len(t, elements, 2)
	params := parseForwardedParameters(elements[0])
	assert.Equal(t, "1.1.1.1", params["for"])
	assert.Equal(t, "http", params["proto"])
}

func TestResolveDirectConnection(t *testing.T) {
	engine := New()
	require.NoError(t, engine.SetTrustedProxies(nil))

	req := newChainTestRequest(t, "203.0.113.9:51000")
	req.Header.Set("X-Forwarded-For", "1.2.3.4") // forged: peer is not trusted
	report, err := engine.ResolveClientIP(req)
	require.NoError(t, err)
	assert.Equal(t, "203.0.113.9", report.ClientIP)
	assert.Equal(t, chainSourceRemoteAddr, report.ClientSource)
	assert.False(t, report.TrustedPeer) // disabled trust view trusts nothing
	assert.Empty(t, report.Errors)
	// The forged header hops are still reconstructed for the diagnostic trace,
	// but they never move the resolved identity.
	require.Len(t, report.Hops, 2)
	assert.Equal(t, chainSourceXFF, report.Hops[1].Source)
	assert.False(t, report.Hops[1].Trusted)
}

func TestResolveTrustedSingleProxy(t *testing.T) {
	engine := New()
	require.NoError(t, engine.SetTrustedProxies([]string{"10.0.0.1"}))

	req := newChainTestRequest(t, "10.0.0.1:5000")
	req.Header.Set("X-Forwarded-For", "203.0.113.7")
	report, err := engine.ResolveClientIP(req)
	require.NoError(t, err)
	assert.Equal(t, "203.0.113.7", report.ClientIP)
	assert.Equal(t, chainSourceXFF, report.ClientSource)
	assert.True(t, report.TrustedPeer)
	require.Len(t, report.Hops, 2)
	assert.Equal(t, 1, report.Hops[1].Position)
	assert.Equal(t, "203.0.113.7", report.Hops[1].Address)
	assert.False(t, report.Hops[1].Trusted) // the client is not a proxy hop
}

func TestResolveMultiHopXFF(t *testing.T) {
	engine := New()
	require.NoError(t, engine.SetTrustedProxies([]string{"10.0.0.2", "10.0.0.1"}))

	// Client 203.0.113.7 -> proxyA 10.0.0.1 -> proxyB 10.0.0.2 -> gin.
	req := newChainTestRequest(t, "10.0.0.2:60000")
	req.Header.Set("X-Forwarded-For", "203.0.113.7, 10.0.0.1")
	report, err := engine.ResolveClientIP(req)
	require.NoError(t, err)
	assert.Equal(t, "203.0.113.7", report.ClientIP)
	require.Len(t, report.Hops, 3)
	assert.Equal(t, "10.0.0.1", report.Hops[1].Address)
	assert.True(t, report.Hops[1].Trusted)
	assert.Equal(t, "203.0.113.7", report.Hops[2].Address)
	assert.False(t, report.Hops[2].Trusted)
}

func TestResolveForwardedChainAndAgreement(t *testing.T) {
	engine := New()
	require.NoError(t, engine.SetTrustedProxies([]string{"10.0.0.2", "10.0.0.1"}))

	req := newChainTestRequest(t, "10.0.0.2:60000")
	req.Header.Set("Forwarded", `for=203.0.113.7;proto=https, for=10.0.0.1;by=10.0.0.2`)
	report, err := engine.ResolveClientIP(req)
	require.NoError(t, err)
	assert.Equal(t, "203.0.113.7", report.ClientIP)
	assert.Equal(t, chainSourceForwarded, report.ClientSource)

	// XFF and Forwarded agreeing hop-by-hop resolve cleanly.
	req2 := newChainTestRequest(t, "10.0.0.2:60000")
	req2.Header.Set("X-Forwarded-For", "203.0.113.7, 10.0.0.1")
	req2.Header.Set("Forwarded", `for=203.0.113.7, for=10.0.0.1`)
	report2, err := engine.ResolveClientIP(req2)
	require.NoError(t, err)
	assert.Equal(t, "203.0.113.7", report2.ClientIP)
	assert.Empty(t, report2.Errors)
}

func TestResolveBrokenChainErrorsAreLocatable(t *testing.T) {
	tests := []struct {
		name         string
		remoteAddr   string
		headers      map[string]string
		wantSource   string
		wantHop      int
		wantIndex    int
		wantSentinel error
	}{
		{
			name:         "empty XFF token",
			remoteAddr:   "10.0.0.1:5000",
			headers:      map[string]string{"X-Forwarded-For": "203.0.113.7,"},
			wantSource:   chainSourceXFF,
			wantHop:      1,
			wantIndex:    1,
			wantSentinel: ErrProxyChainBroken,
		},
		{
			name:         "unparseable XFF hop",
			remoteAddr:   "10.0.0.1:5000",
			headers:      map[string]string{"X-Forwarded-For": "203.0.113.7, not-an-ip"},
			wantSource:   chainSourceXFF,
			wantHop:      1,
			wantIndex:    1,
			wantSentinel: ErrProxyChainBroken,
		},
		{
			name:         "forwarded unknown",
			remoteAddr:   "10.0.0.1:5000",
			headers:      map[string]string{"Forwarded": "for=unknown"},
			wantSource:   chainSourceForwarded,
			wantHop:      1,
			wantIndex:    0,
			wantSentinel: ErrProxyChainBroken,
		},
		{
			name:         "invalid direct peer",
			remoteAddr:   "not-an-addr",
			headers:      map[string]string{},
			wantSource:   chainSourceRemoteAddr,
			wantHop:      0,
			wantIndex:    0,
			wantSentinel: ErrProxyChainBroken,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			engine := New()
			require.NoError(t, engine.SetTrustedProxies([]string{"10.0.0.1/32"}))
			req := newChainTestRequest(t, tt.remoteAddr)
			for key, value := range tt.headers {
				req.Header.Set(key, value)
			}
			report, err := engine.ResolveClientIP(req)
			require.Error(t, err)
			require.NotNil(t, report)
			assert.NotEmpty(t, report.Errors)

			var chainErr *ProxyChainError
			require.True(t, errors.As(err, &chainErr), "expected *ProxyChainError, got %T", err)
			assert.Equal(t, tt.wantSource, chainErr.Source)
			assert.Equal(t, tt.wantHop, chainErr.Hop)
			assert.Equal(t, tt.wantIndex, chainErr.Index)
			assert.Contains(t, chainErr.Error(), chainErr.Source)
			assert.Contains(t, chainErr.Error(), "hop")
			assert.True(t, errors.Is(err, tt.wantSentinel))
		})
	}
}

func TestResolveIllegalPortErrorsAreLocatable(t *testing.T) {
	engine := New()
	require.NoError(t, engine.SetTrustedProxies([]string{"10.0.0.1/32"}))

	req := newChainTestRequest(t, "10.0.0.1:5000")
	req.Header.Set("X-Forwarded-For", "203.0.113.7:99999")
	report, err := engine.ResolveClientIP(req)
	require.Error(t, err)
	require.NotNil(t, report)

	var chainErr *ProxyChainError
	require.True(t, errors.As(err, &chainErr))
	assert.Equal(t, ProxyChainIllegalPort, chainErr.Kind)
	assert.Equal(t, chainSourceXFF, chainErr.Source)
	assert.Equal(t, 1, chainErr.Hop)
	assert.Contains(t, chainErr.Error(), "99999")
	assert.True(t, errors.Is(err, ErrProxyIllegalPort))

	// Best-effort identity falls back to the trusted direct peer.
	assert.Equal(t, "10.0.0.1", report.ClientIP)
}

func TestResolveConflictingSourcesAtSameHop(t *testing.T) {
	engine := New()
	require.NoError(t, engine.SetTrustedProxies([]string{"10.0.0.1/32"}))

	req := newChainTestRequest(t, "10.0.0.1:5000")
	req.Header.Set("X-Forwarded-For", "203.0.113.7")
	req.Header.Set("Forwarded", "for=198.51.100.42")
	report, err := engine.ResolveClientIP(req)
	require.Error(t, err)
	require.NotNil(t, report)
	// Conflict at the client hop is unusable, so the safe best-effort
	// identity is the trusted direct peer.
	assert.Equal(t, "10.0.0.1", report.ClientIP)

	var chainErr *ProxyChainError
	require.True(t, errors.As(err, &chainErr))
	assert.Equal(t, ProxyChainSourceConflict, chainErr.Kind)
	assert.Equal(t, 1, chainErr.Hop)
	assert.Equal(t, "203.0.113.7", chainErr.Conflict[chainSourceXFF])
	assert.Equal(t, "198.51.100.42", chainErr.Conflict[chainSourceForwarded])
	assert.Contains(t, chainErr.Error(), "203.0.113.7")
	assert.Contains(t, chainErr.Error(), "198.51.100.42")
	assert.True(t, errors.Is(err, ErrProxySourceConflict))
}

func TestResolvePlatformHeaderPriority(t *testing.T) {
	engine := New()
	engine.TrustedPlatform = PlatformCloudflare
	require.NoError(t, engine.SetTrustedProxies([]string{"10.0.0.1/32"}))

	req := newChainTestRequest(t, "10.0.0.1:5000")
	req.Header.Set(PlatformCloudflare, "60.60.60.60")
	req.Header.Set("X-Forwarded-For", "203.0.113.7")
	report, err := engine.ResolveClientIP(req)
	require.NoError(t, err)
	assert.Equal(t, "60.60.60.60", report.ClientIP)
	assert.Equal(t, "TrustedPlatform:"+PlatformCloudflare, report.ClientSource)
}

func TestContextClientIPWithError(t *testing.T) {
	w := httptest.NewRecorder()
	c, engine := CreateTestContext(w)
	require.NoError(t, engine.SetTrustedProxies([]string{"10.0.0.1/32"}))

	c.Request = newChainTestRequest(t, "10.0.0.1:5000")
	c.Request.Header.Set("X-Forwarded-For", "203.0.113.7")

	// Historical API stays string-only and compatible.
	assert.Equal(t, "203.0.113.7", c.ClientIP())

	ip, err := c.ClientIPWithError()
	require.NoError(t, err)
	assert.Equal(t, "203.0.113.7", ip)

	strictIP, strictErr := c.ClientIPStrict()
	require.NoError(t, strictErr)
	assert.Equal(t, ip, strictIP)

	// Conflict is observable through the Context API.
	c.Request.Header.Set("Forwarded", "for=198.51.100.42")
	ip, err = c.ClientIPWithError()
	require.Error(t, err)
	assert.Equal(t, "10.0.0.1", ip) // safe fallback to the direct peer
	var chainErr *ProxyChainError
	require.True(t, errors.As(err, &chainErr))
	assert.Equal(t, ProxyChainSourceConflict, chainErr.Kind)
}

func TestContextClientIPForwardedFallback(t *testing.T) {
	c, engine := CreateTestContext(httptest.NewRecorder())
	require.NoError(t, engine.SetTrustedProxies([]string{"10.0.0.1/32"}))
	engine.RemoteIPHeaders = []string{"X-Forwarded-For", "X-Real-IP"}

	c.Request = newChainTestRequest(t, "10.0.0.1:5000")
	c.Request.Header.Set("Forwarded", `for=203.0.113.20`)
	assert.Equal(t, "203.0.113.20", c.ClientIP())
}

func TestMaskedHeaders(t *testing.T) {
	h := http.Header{}
	h.Set("Authorization", "Basic YWRtaW46cGFzc3dvcmQ=")
	h.Set("Proxy-Authorization", "Bearer proxy-token")
	h.Set("Cookie", "session=abcdef")
	h.Set("Set-Cookie", "session=abcdef; HttpOnly")
	h.Set("X-Api-Key", "secret-key-123")
	h.Set("X-Forwarded-For", "203.0.113.7, 10.0.0.1")
	h.Set("X-Real-IP", "203.0.113.7")
	h.Set("Content-Type", "application/json")

	masked := MaskedHeaders(h)
	assert.Equal(t, []string{RedactedHeaderValue}, masked["Authorization"])
	assert.Equal(t, []string{RedactedHeaderValue}, masked["Proxy-Authorization"])
	assert.Equal(t, []string{RedactedHeaderValue}, masked["Cookie"])
	assert.Equal(t, []string{RedactedHeaderValue}, masked["Set-Cookie"])
	assert.Equal(t, []string{RedactedHeaderValue}, masked["X-Api-Key"])
	assert.Equal(t, []string{"203.0.113.7, 10.0.0.1"}, masked["X-Forwarded-For"])
	assert.Equal(t, []string{"203.0.113.7"}, masked[http.CanonicalHeaderKey("X-Real-IP")])
	assert.Equal(t, []string{"application/json"}, masked["Content-Type"])

	// The original header map must not be mutated.
	assert.Equal(t, "Basic YWRtaW46cGFzc3dvcmQ=", h.Get("Authorization"))

	sanitized := SanitizeHeaders(h)
	assert.Equal(t, RedactedHeaderValue, sanitized.Get("Authorization"))
	assert.Equal(t, "Basic YWRtaW46cGFzc3dvcmQ=", h.Get("Authorization")) // original untouched

	// Additional denylist entries are honored case-insensitively.
	custom := MaskedHeaders(h, map[string]struct{}{http.CanonicalHeaderKey("X-Forwarded-For"): {}})
	assert.Equal(t, []string{RedactedHeaderValue}, custom["X-Forwarded-For"])

	names := SensitiveHeaderNames()
	assert.Contains(t, names, "Authorization")
	assert.Contains(t, names, "Proxy-Authorization")
	assert.Contains(t, names, "Cookie")
}

func TestValidateHeaderChainParity(t *testing.T) {
	// The right-most XFF hop (30.30.30.30) is a trusted proxy, so the walk
	// continues to the left-most terminal entry (20.20.20.20).
	_, cidr30, err := net.ParseCIDR("30.30.30.30/32")
	require.NoError(t, err)
	ip, ok := validateHeaderChain("  20.20.20.20, 30.30.30.30", []*net.IPNet{cidr30})
	assert.True(t, ok)
	assert.Equal(t, "20.20.20.20", ip) // left-most terminal entry

	// A single token is always the terminal client entry.
	ip, ok = validateHeaderChain("30.30.30.30", []*net.IPNet{cidr30})
	assert.True(t, ok)
	assert.Equal(t, "30.30.30.30", ip)

	// An untrusted right-most hop is itself the client.
	ip, ok = validateHeaderChain("20.20.20.20, 30.30.30.30", nil)
	assert.True(t, ok)
	assert.Equal(t, "30.30.30.30", ip)

	_, ok = validateHeaderChain(" blah ", []*net.IPNet{cidr30})
	assert.False(t, ok)

	_, ok = validateHeaderChain("", []*net.IPNet{cidr30})
	assert.False(t, ok)
}

// TestProxyChainConcurrentReload exercises atomic view swaps while requests
// resolve concurrently. Run with -race. Every request uses a chain that
// resolves to the same client under either published configuration.
func TestProxyChainConcurrentReload(t *testing.T) {
	engine := New()
	require.NoError(t, engine.SetTrustedProxies([]string{"10.0.0.1/32"}))

	stop := make(chan struct{})
	var wg sync.WaitGroup

	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			_ = engine.SetTrustedProxies([]string{"10.0.0.1/32"})
			_ = engine.SetTrustedProxies([]string{"10.0.0.0/8"})
		}
	}()

	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				req := newChainTestRequest(t, "10.0.0.1:51234")
				req.Header.Set("X-Forwarded-For", "203.0.113.7")
				report, err := engine.ResolveClientIP(req)
				if !assert.NoError(t, err) {
					return
				}
				assert.Equal(t, "203.0.113.7", report.ClientIP)
			}
		}()
	}

	time.Sleep(200 * time.Millisecond)
	close(stop)
	wg.Wait()
}

// TestProxyChainRepeatedResolutionDoesNotAccumulateState ensures repeated
// config updates publish exactly one view per call and resolution allocates
// no package-level cache.
func TestProxyChainRepeatedExecution(t *testing.T) {
	engine := New()
	for i := 0; i < 500; i++ {
		require.NoError(t, engine.SetTrustedProxies([]string{"10.0.0.1/32"}))
		req := newChainTestRequest(t, "10.0.0.1:5000")
		req.Header.Set("X-Forwarded-For", "203.0.113.7")
		report, err := engine.ResolveClientIP(req)
		require.NoError(t, err)
		assert.Equal(t, "203.0.113.7", report.ClientIP)
		assert.Equal(t, uint64(1+i+1), report.ViewVersion) // initial view is version 1
	}
	assert.Equal(t, []string{"10.0.0.1/32"}, engine.TrustedProxies())
}

// TestProxyDiagnosticsHandlerInternal runs the handler in-package so it can
// inspect the structured report directly.
func TestProxyDiagnosticsHandlerInternal(t *testing.T) {
	engine := New()
	require.NoError(t, engine.SetTrustedProxies([]string{"10.0.0.1/32"}))
	engine.GET("/debug/proxy", ProxyDiagnosticsHandler())

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/debug/proxy", nil)
	req.RemoteAddr = "10.0.0.1:5000"
	req.Header.Set("X-Forwarded-For", "203.0.113.7")
	req.Header.Set("Authorization", "Basic YWRtaW46cGFzc3dvcmQ=")
	engine.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	body := w.Body.String()
	assert.NotContains(t, body, "YWRtaW46cGFzc3dvcmQ=")
	assert.Contains(t, body, RedactedHeaderValue)
	assert.Contains(t, body, "203.0.113.7")
	assert.Contains(t, body, `"ok":true`)
}

// Ensure the request context cancellation path does not interfere with the
// synchronous resolver: a cancelled context still yields a complete report
// because resolution only reads headers.
func TestResolveWithCancelledContext(t *testing.T) {
	engine := New()
	require.NoError(t, engine.SetTrustedProxies([]string{"10.0.0.1/32"}))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	req := httptest.NewRequest(http.MethodGet, "/", nil).WithContext(ctx)
	req.RemoteAddr = "10.0.0.1:5000"
	req.Header.Set("X-Forwarded-For", "203.0.113.7")
	report, err := engine.ResolveClientIP(req)
	require.NoError(t, err)
	assert.Equal(t, "203.0.113.7", report.ClientIP)
}

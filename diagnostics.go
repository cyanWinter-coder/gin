// Copyright 2014 Manu Martinez-Almeida. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package gin

import (
	"net/http"
	"sort"
	"time"
)

// RedactedHeaderValue replaces the values of sensitive headers in diagnostic
// output. The header name is still reported so operators can tell that a
// credential header was present, but its value never leaves the process.
const RedactedHeaderValue = "***"

// defaultSensitiveHeaderNames is the default denylist of header names whose
// values must be masked in diagnostic output. Matching is
// case-insensitive (names are canonicalized with http.CanonicalHeaderKey).
var defaultSensitiveHeaderNames = []string{
	"Authorization",
	"Proxy-Authorization",
	"Cookie",
	"Set-Cookie",
	"X-Api-Key",
	"X-Auth-Key",
	"X-Auth-Token",
	"X-Access-Token",
	"X-Authentication-Token",
	"X-API-Token",
	"X-Secret",
	"X-Secret-Key",
	"X-Client-Secret",
	"X-Token",
}

func defaultSensitiveHeaderSet() map[string]struct{} {
	set := make(map[string]struct{}, len(defaultSensitiveHeaderNames))
	for _, name := range defaultSensitiveHeaderNames {
		set[http.CanonicalHeaderKey(name)] = struct{}{}
	}
	return set
}

// ProxyDiagnosticOption configures ProxyDiagnosticsHandler.
type ProxyDiagnosticOption func(*proxyDiagnosticConfig)

type proxyDiagnosticConfig struct {
	sensitive   map[string]struct{}
	errorStatus int
}

func defaultProxyDiagnosticConfig() *proxyDiagnosticConfig {
	return &proxyDiagnosticConfig{sensitive: defaultSensitiveHeaderSet()}
}

// WithAdditionalSensitiveHeaders adds header names to the default masking
// denylist. Names are canonicalized, so "x-api-key" and "X-API-Key" match the
// same header.
func WithAdditionalSensitiveHeaders(names ...string) ProxyDiagnosticOption {
	return func(cfg *proxyDiagnosticConfig) {
		for _, name := range names {
			cfg.sensitive[http.CanonicalHeaderKey(name)] = struct{}{}
		}
	}
}

// WithDiagnosticErrorStatus makes ProxyDiagnosticsHandler answer with the
// given HTTP status when strict proxy-chain resolution reports an error.
// The default (zero) keeps status 200: the diagnostic request itself succeeds
// and the chain problem is reported in the JSON body's ok/errors fields. Use
// 400 or 422 if upstream tooling prefers a non-2xx status for bad chains.
func WithDiagnosticErrorStatus(status int) ProxyDiagnosticOption {
	return func(cfg *proxyDiagnosticConfig) {
		cfg.errorStatus = status
	}
}

// IsSensitiveHeader reports whether name is masked according to the supplied
// set. A nil set selects the built-in defaults.
func IsSensitiveHeader(name string, sensitive map[string]struct{}) bool {
	if sensitive == nil {
		sensitive = defaultSensitiveHeaderSet()
	}
	_, ok := sensitive[http.CanonicalHeaderKey(name)]
	return ok
}

// MaskedHeaders returns a JSON-friendly copy of h with every sensitive
// header value replaced by RedactedHeaderValue. The original header map is
// never modified. Non-sensitive values are copied verbatim, including their
// order and multiplicity.
func MaskedHeaders(h http.Header, sensitive ...map[string]struct{}) map[string][]string {
	var set map[string]struct{}
	if len(sensitive) > 0 {
		set = sensitive[0]
	}
	out := make(map[string][]string, len(h))
	for name, values := range h {
		if IsSensitiveHeader(name, set) {
			masked := make([]string, len(values))
			for i := range values {
				masked[i] = RedactedHeaderValue
			}
			out[name] = masked
			continue
		}
		out[name] = append([]string(nil), values...)
	}
	return out
}

// SanitizeHeaders returns a cloned http.Header with the default sensitive
// headers masked in place on the clone. The original header map is untouched.
func SanitizeHeaders(h http.Header) http.Header {
	sanitized := h.Clone()
	for name, values := range sanitized {
		if IsSensitiveHeader(name, nil) {
			for i := range values {
				values[i] = RedactedHeaderValue
			}
		}
	}
	return sanitized
}

// ProxyDiagnostics is the JSON report written by ProxyDiagnosticsHandler.
type ProxyDiagnostics struct {
	// Time is the UTC timestamp at which the report was produced (RFC 3339).
	Time string `json:"time"`
	// Method is the request HTTP method.
	Method string `json:"method"`
	// Path is the request URL path (query string is intentionally omitted;
	// callers that need it should use the masked Headers/raw request).
	Path string `json:"path"`
	// RemoteAddr is the raw Request.RemoteAddr of the direct peer.
	RemoteAddr string `json:"remote_addr"`
	// ClientIP is the historical best-effort Context.ClientIP result,
	// preserving the exact identity used by the logger and existing code.
	ClientIP string `json:"client_ip"`
	// OK is true when strict proxy-chain resolution returned no error.
	OK bool `json:"ok"`
	// MaskedHeaders lists the header names whose values were redacted.
	MaskedHeaders []string `json:"masked_headers"`
	// Headers is the full request header map with sensitive values masked.
	Headers map[string][]string `json:"headers"`
	// Resolution is the structured trusted-chain reconstruction.
	Resolution *ProxyChainReport `json:"resolution"`
}

// ProxyDiagnosticsHandler returns a gin HandlerFunc that exposes a safe
// diagnostic view of the request's client identity:
//
//   - ClientIP follows the long-standing Context.ClientIP contract (so the
//     value matches logger fields and application code);
//   - Resolution reconstructs the Forwarded/X-Forwarded-For/X-Real-IP chain
//     against the engine's current immutable trusted-proxy view and reports
//     locatable broken-chain, illegal-port and conflict errors;
//   - Headers contains every request header but masks sensitive values
//     (Authorization, Proxy-Authorization, Cookie, Set-Cookie and common
//     token/key headers), so credentials are never returned.
//
// Mount it explicitly, for example:
//
//	router := gin.New()
//	router.SetTrustedProxies([]string{"10.0.0.1"})
//	router.GET("/debug/proxy-trust", gin.ProxyDiagnosticsHandler())
//
// The endpoint is not mounted by default because echoing request data is a
// sensitive operation; protect it with authentication or network policy when
// exposed in production.
func ProxyDiagnosticsHandler(opts ...ProxyDiagnosticOption) HandlerFunc {
	cfg := defaultProxyDiagnosticConfig()
	for _, opt := range opts {
		opt(cfg)
	}
	return func(c *Context) {
		report, resolveErr := c.ResolveProxyChain()

		headers := MaskedHeaders(c.Request.Header, cfg.sensitive)
		maskedNames := make([]string, 0)
		for name := range headers {
			if IsSensitiveHeader(name, cfg.sensitive) {
				maskedNames = append(maskedNames, name)
			}
		}
		sort.Strings(maskedNames)

		diagnostics := &ProxyDiagnostics{
			Time:          time.Now().UTC().Format(time.RFC3339Nano),
			Method:        c.Request.Method,
			Path:          c.Request.URL.Path,
			RemoteAddr:    c.Request.RemoteAddr,
			ClientIP:      c.ClientIP(),
			OK:            resolveErr == nil,
			MaskedHeaders: maskedNames,
			Headers:       headers,
			Resolution:    report,
		}

		status := http.StatusOK
		if resolveErr != nil && cfg.errorStatus >= 100 && cfg.errorStatus <= 599 {
			status = cfg.errorStatus
		}
		c.JSON(status, diagnostics)
	}
}

// SensitiveHeaderNames returns a sorted copy of the default sensitive-header
// denylist in canonical form.
func SensitiveHeaderNames() []string {
	names := append([]string(nil), defaultSensitiveHeaderNames...)
	for i, name := range names {
		names[i] = http.CanonicalHeaderKey(name)
	}
	sort.Strings(names)
	return names
}

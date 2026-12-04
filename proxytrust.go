// Copyright 2014 Manu Martinez-Almeida. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package gin

import (
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"strconv"
	"strings"
)

// This file implements the security-hardened client-address resolution for
// deployments with multiple proxy hops.
//
// The historical Context.ClientIP algorithm walks X-Forwarded-For from right
// to left and stops at the first address that is not a configured trusted
// proxy. It is deliberately best-effort: malformed input falls back to the
// direct peer and it only understands the headers listed in
// Engine.RemoteIPHeaders.
//
// The resolver in this file adds the missing pieces called for by multi-level
// proxy deployments:
//
//   - RFC 7239 Forwarded (the "for" parameter) is parsed together with
//     X-Forwarded-For and X-Real-IP;
//   - every hop is only traversed when its address belongs to the immutable
//     trusted-proxy view captured for the request;
//   - broken chains, illegal ports and conflicting sources for the same hop
//     produce a locatable *ProxyChainError (source header, hop position and
//     token);
//   - Engine.SetTrustedProxies publishes a new immutable view atomically; a
//     request captures one view for its whole lifetime, so in-flight requests
//     keep the trust rules they started with.
//
// Context.ClientIP keeps its historical string-only, best-effort contract and
// therefore remains compatible with direct connections, single trusted
// proxies, the logger's LogFormatterParams.ClientIP field and BasicAuth
// results. Callers that need to distinguish a trustworthy identity from a
// chain problem (rate limiting identity, audit logs) should use
// Context.ClientIPWithError or Context.ResolveProxyChain and the
// ProxyDiagnosticsHandler diagnostic endpoint.

// ProxyChainErrorKind classifies a proxy-chain resolution failure.
type ProxyChainErrorKind string

const (
	// ProxyChainBrokenChain means the chain cannot be followed: an empty or
	// unparseable address token, an RFC 7239 "for=unknown" value, or a
	// malformed bracketed IPv6 literal at a chain hop.
	ProxyChainBrokenChain ProxyChainErrorKind = "broken_chain"

	// ProxyChainIllegalPort means an address token carries a port that is
	// empty, contains non-digit characters or is outside the valid
	// 0..65535 range.
	ProxyChainIllegalPort ProxyChainErrorKind = "illegal_port"

	// ProxyChainSourceConflict means two forwarding sources
	// (Forwarded, X-Forwarded-For or X-Real-IP) name different addresses for
	// the same chain hop.
	ProxyChainSourceConflict ProxyChainErrorKind = "conflicting_source"
)

// Sentinel errors allow callers to classify a *ProxyChainError with
// errors.Is without depending on the human-readable message.
var (
	// ErrProxyChainBroken is wrapped by every ProxyChainError of kind
	// ProxyChainBrokenChain.
	ErrProxyChainBroken = errors.New("gin: broken trusted proxy chain")

	// ErrProxyIllegalPort is wrapped by every ProxyChainError of kind
	// ProxyChainIllegalPort.
	ErrProxyIllegalPort = errors.New("gin: illegal port in trusted proxy chain")

	// ErrProxySourceConflict is wrapped by every ProxyChainError of kind
	// ProxyChainSourceConflict.
	ErrProxySourceConflict = errors.New("gin: conflicting sources at trusted proxy chain hop")
)

// Header source names reported on ProxyChainError.Source and
// ProxyHopSource.Header.
const (
	chainSourceRemoteAddr = "RemoteAddr"
	chainSourceXFF        = "X-Forwarded-For"
	chainSourceForwarded  = "Forwarded"
	chainSourceXRealIP    = "X-Real-IP"
)

// maxChainTokenLength bounds the offending token echoed in an error so a
// pathological header cannot produce an unbounded error message.
const maxChainTokenLength = 128

// ProxyChainError is a locatable resolution error. Every field besides the
// message is structured so callers can log, metric or alert on the exact
// failing hop instead of parsing prose.
//
// Hop is the position of the failing address counting backwards from the
// direct TCP peer: 0 is Request.RemoteAddr itself, 1 is the first header hop
// (the right-most X-Forwarded-For entry / the last Forwarded element), and
// so on. Index is the zero-based position of the token inside its source
// header in wire order.
type ProxyChainError struct {
	// Kind is the stable machine-readable failure class.
	Kind ProxyChainErrorKind `json:"kind"`

	// Source is the header or peer where the problem was observed.
	Source string `json:"source"`

	// Hop is the chain position (0 = direct peer, 1 = first header hop).
	Hop int `json:"hop"`

	// Index is the token index within Source (0-based, wire order).
	Index int `json:"index,omitempty"`

	// Token is the offending raw token, truncated for safety.
	Token string `json:"token,omitempty"`

	// Message is the full human-readable, location-bearing description.
	Message string `json:"message"`

	// Conflict holds the source -> normalized IP mapping for a
	// ProxyChainSourceConflict error.
	Conflict map[string]string `json:"conflict,omitempty"`
}

// Error implements the error interface.
func (e *ProxyChainError) Error() string {
	if e == nil {
		return "gin: proxy chain resolution failed"
	}
	return e.Message
}

// Unwrap maps the structured kind to its sentinel error, enabling
// errors.Is(err, gin.ErrProxyIllegalPort) and friends.
func (e *ProxyChainError) Unwrap() error {
	switch e.Kind {
	case ProxyChainIllegalPort:
		return ErrProxyIllegalPort
	case ProxyChainSourceConflict:
		return ErrProxySourceConflict
	case ProxyChainBrokenChain:
		return ErrProxyChainBroken
	default:
		return ErrProxyChainBroken
	}
}

// ProxyHopSource is one address observation contributed by a single header
// source at a chain hop.
type ProxyHopSource struct {
	// Header is the source header name (or RemoteAddr).
	Header string `json:"header"`
	// Value is the raw token as received.
	Value string `json:"value"`
	// IP is the normalized address when the token parsed successfully.
	IP string `json:"ip,omitempty"`
	// Port is the validated port when the token carried one.
	Port string `json:"port,omitempty"`
}

// ProxyChainHop is one reconstructed position in the proxy chain.
type ProxyChainHop struct {
	// Position is 0 for the direct peer and increments backwards through
	// the forwarded headers.
	Position int `json:"position"`

	// Source is the primary source that supplied the hop address.
	Source string `json:"source"`

	// Address is the normalized hop IP (empty when the token was invalid).
	Address string `json:"address,omitempty"`

	// Port is the validated port attached to the hop address, if any.
	Port string `json:"port,omitempty"`

	// Trusted reports whether Address belongs to the captured trust view.
	Trusted bool `json:"trusted"`

	// Raw is the primary raw token.
	Raw string `json:"raw,omitempty"`

	// Sources lists every header observation aligned at this hop.
	Sources []ProxyHopSource `json:"sources,omitempty"`
}

// ProxyChainReport is the immutable result of resolving a request's client
// address through one captured trust view.
type ProxyChainReport struct {
	// ClientIP is the best-effort resolved client address. On resolution
	// errors it contains the safest fallback identity (usually the direct
	// peer); the error returned alongside the report explains the failure.
	ClientIP string `json:"client_ip"`

	// ClientSource names the source that produced ClientIP.
	ClientSource string `json:"client_source"`

	// Peer is the normalized host part of Request.RemoteAddr.
	Peer string `json:"peer"`

	// PeerPort is the port part of Request.RemoteAddr, when present.
	PeerPort string `json:"peer_port,omitempty"`

	// TrustedPeer reports whether the direct peer is in the trust view
	// (or the connection arrived over a Unix socket).
	TrustedPeer bool `json:"trusted_peer"`

	// UnixSocket reports that the request arrived over a Unix domain socket,
	// which gin historically treats as a trusted local hop.
	UnixSocket bool `json:"unix_socket,omitempty"`

	// Hops is the full reconstructed chain from the direct peer outwards.
	Hops []ProxyChainHop `json:"hops"`

	// Errors is the set of locatable problems that made strict resolution
	// fail. It is empty when resolution succeeded.
	Errors []*ProxyChainError `json:"errors,omitempty"`

	// ViewVersion is the monotonically increasing version of the trust view
	// used for this resolution. It lets callers confirm which configuration
	// a request was resolved against.
	ViewVersion uint64 `json:"trust_view_version"`
}

// proxyTrustView is an immutable snapshot of the trusted-proxy configuration.
// A view is published atomically by Engine.SetTrustedProxies and never mutated
// afterwards; requests capture a single pointer and therefore keep a stable
// trust view even when configuration changes mid-request.
type proxyTrustView struct {
	version uint64
	proxies []string
	cidrs   []*net.IPNet
}

// trusts reports whether ip is contained in one of the view's CIDRs. A nil
// view, nil IP or empty CIDR list trusts nothing (the SetTrustedProxies(nil)
// disable semantics).
func (v *proxyTrustView) trusts(ip net.IP) bool {
	if v == nil || ip == nil || len(v.cidrs) == 0 {
		return false
	}
	for _, cidr := range v.cidrs {
		if cidr != nil && cidr.Contains(ip) {
			return true
		}
	}
	return false
}

// publishTrustView builds and atomically stores a new immutable view. The
// cidrs slice is owned by the new view and must not be mutated after
// publication.
func (engine *Engine) publishTrustView(proxies []string, cidrs []*net.IPNet) *proxyTrustView {
	view := &proxyTrustView{
		version: engine.trustSeq.Add(1),
		proxies: append([]string(nil), proxies...),
		cidrs:   cidrs,
	}
	engine.trustView.Store(view)
	return view
}

// currentTrustView returns the view published by the most recent
// SetTrustedProxies/New. For a zero-value Engine it derives a one-off view
// from the legacy fields so direct unit construction still works.
func (engine *Engine) currentTrustView() *proxyTrustView {
	if view := engine.trustView.Load(); view != nil {
		return view
	}
	view := &proxyTrustView{
		version: 1,
		proxies: append([]string(nil), engine.trustedProxies...),
		cidrs:   engine.trustedCIDRs,
	}
	engine.trustView.CompareAndSwap(nil, view)
	return engine.trustView.Load()
}

// TrustedProxies returns a copy of the proxy origins currently configured
// via SetTrustedProxies. It returns nil when the trusted-proxy feature is
// disabled (SetTrustedProxies(nil)).
func (engine *Engine) TrustedProxies() []string {
	view := engine.currentTrustView()
	return append([]string(nil), view.proxies...)
}

// ResolveClientIP reconstructs the client address for req using only the
// immutable trusted-proxy view currently published by the engine. The view is
// captured once for the whole resolution, so a concurrent
// SetTrustedProxies call cannot change the trust rules applied to this
// request; new requests pick up the new view atomically.
//
// It mirrors Context.ClientIP's priority for the explicitly configured
// TrustedPlatform header (and the legacy AppEngine flag), then performs the
// multi-source reverse chain walk described in ProxyChainReport. The report
// is always non-nil. A non-nil error (possibly wrapping several
// *ProxyChainError values via errors.Join) means the trusted chain contains a
// broken hop, an illegal port or conflicting sources; classify individual
// failures with errors.As and errors.Is against the ErrProxy* sentinels.
func (engine *Engine) ResolveClientIP(req *http.Request) (*ProxyChainReport, error) {
	return resolveRequestChain(req, engine.currentTrustView(), engine.TrustedPlatform, engine.AppEngine)
}

// ResolveProxyChain is the Context-bound entry point of
// Engine.ResolveClientIP.
func (c *Context) ResolveProxyChain() (*ProxyChainReport, error) {
	return c.engine.ResolveClientIP(c.Request)
}

// ClientIPWithError behaves like ClientIP but additionally returns the
// locatable chain error when strict multi-source resolution detects a broken
// chain, an illegal port or conflicting same-hop sources. On error the
// returned string is the safest best-effort identity (normally the direct
// peer); callers such as rate limiters and audit logs should decide whether
// to trust it or reject/flag the request.
func (c *Context) ClientIPWithError() (string, error) {
	report, err := c.ResolveProxyChain()
	return report.ClientIP, err
}

// ClientIPStrict is an alias for ClientIPWithError for callers that prefer
// the "strict" naming.
func (c *Context) ClientIPStrict() (string, error) {
	return c.ClientIPWithError()
}

// chainObservation is one parsed address token from one source header.
type chainObservation struct {
	source    string
	wireIndex int
	raw       string
	ip        net.IP
	port      string
	parseErr  *ProxyChainError
}

// chainSlot aligns all source observations that describe the same hop.
type chainSlot struct {
	position  int
	obs       []chainObservation
	errors    []*ProxyChainError
	consensus net.IP
}

func (s *chainSlot) add(o chainObservation) {
	s.obs = append(s.obs, o)
}

// resolveRequestChain is the pure core of the resolver.
func resolveRequestChain(req *http.Request, view *proxyTrustView, platformHeader string, appEngine bool) (*ProxyChainReport, error) {
	report := &ProxyChainReport{
		ViewVersion: view.version,
		Hops:        make([]ProxyChainHop, 0, 4),
	}

	// Explicit platform header keeps its historical highest priority; the
	// platform is responsible for preventing client-supplied values.
	if platformHeader != "" {
		if addr := req.Header.Get(platformHeader); addr != "" {
			report.ClientIP = strings.TrimSpace(addr)
			report.ClientSource = "TrustedPlatform:" + platformHeader
			return report, nil
		}
	}
	if appEngine {
		log.Println(`The AppEngine flag is going to be deprecated. Please check issues #2723 and #2739 and use 'TrustedPlatform: gin.PlatformGoogleAppEngine' instead.`)
		if addr := req.Header.Get(PlatformGoogleAppEngine); addr != "" {
			report.ClientIP = strings.TrimSpace(addr)
			report.ClientSource = "TrustedPlatform:" + PlatformGoogleAppEngine
			return report, nil
		}
	}

	unixTrusted := false
	if localAddr, ok := req.Context().Value(http.LocalAddrContextKey).(net.Addr); ok {
		if strings.HasPrefix(localAddr.Network(), "unix") {
			unixTrusted = true
		}
	}

	var errs []*ProxyChainError

	// Hop 0: the direct TCP peer from Request.RemoteAddr.
	peerRaw := strings.TrimSpace(req.RemoteAddr)
	peerHost, peerPort, peerHasPort := splitChainHostPort(peerRaw)
	if peerHasPort {
		if portErr := validateChainPort(peerPort); portErr != nil {
			errs = append(errs, locatedChainError(ProxyChainIllegalPort, chainSourceRemoteAddr, 0, 0, peerRaw, portErr.Error()))
		}
	}
	peerIP := parseIP(peerHost)
	if peerIP == nil {
		errs = append(errs, locatedChainError(ProxyChainBrokenChain, chainSourceRemoteAddr, 0, 0, peerRaw,
			fmt.Sprintf("gin: invalid direct peer address %q", peerRaw)))
	}
	peerTrusted := unixTrusted || view.trusts(peerIP)
	report.Peer = peerHost
	report.PeerPort = peerPort
	report.TrustedPeer = peerTrusted
	report.UnixSocket = unixTrusted
	report.Hops = append(report.Hops, ProxyChainHop{
		Position: 0,
		Source:   chainSourceRemoteAddr,
		Address:  peerHost,
		Port:     peerPort,
		Trusted:  peerTrusted,
		Raw:      peerRaw,
		Sources:  []ProxyHopSource{{Header: chainSourceRemoteAddr, Value: peerRaw, IP: ipStringOrEmpty(peerIP), Port: peerPort}},
	})

	// Collect header observations in wire order (left = original client,
	// right = nearest the direct peer).
	xffObs := collectXFFObservations(strings.Join(req.Header.Values(chainSourceXFF), ","))
	fwdTokens := parseForwardedFor(req.Header.Values(chainSourceForwarded))
	fwdObs := make([]chainObservation, 0, len(fwdTokens))
	for _, token := range fwdTokens {
		fwdObs = append(fwdObs, parseChainObservation(chainSourceForwarded, token.wireIndex, token.raw))
	}
	var xrealObs []chainObservation
	if xrealValue := strings.TrimSpace(req.Header.Get(chainSourceXRealIP)); xrealValue != "" {
		xrealObs = []chainObservation{parseChainObservation(chainSourceXRealIP, 0, xrealValue)}
	}

	maxHops := len(xffObs)
	if len(fwdObs) > maxHops {
		maxHops = len(fwdObs)
	}
	if len(xrealObs) > 0 && maxHops == 0 {
		maxHops = 1
	}

	slots := make([]*chainSlot, 0, maxHops)
	for position := 1; position <= maxHops; position++ {
		slot := &chainSlot{position: position}
		// Reverse indexing: the last wire token is the hop nearest the peer.
		if position <= len(xffObs) {
			slot.add(xffObs[len(xffObs)-position])
		}
		if position <= len(fwdObs) {
			slot.add(fwdObs[len(fwdObs)-position])
		}
		if position == 1 && len(xrealObs) == 1 {
			slot.add(xrealObs[0])
		}
		slots = append(slots, slot)
	}

	var slotErrors []*ProxyChainError
	for _, slot := range slots {
		hop := ProxyChainHop{Position: slot.position}
		seenIPs := make([]net.IP, 0, len(slot.obs))
		sourceIPs := make(map[string]string, len(slot.obs))
		for _, obs := range slot.obs {
			hop.Sources = append(hop.Sources, ProxyHopSource{
				Header: obs.source,
				Value:  obs.raw,
				IP:     ipStringOrEmpty(obs.ip),
				Port:   obs.port,
			})
			if obs.parseErr != nil {
				located := annotateObservationError(obs.parseErr, obs.source, slot.position, obs.wireIndex, obs.raw)
				slot.errors = append(slot.errors, located)
				slotErrors = append(slotErrors, located)
				continue
			}
			if obs.ip != nil {
				seenIPs = append(seenIPs, obs.ip)
				sourceIPs[obs.source] = obs.ip.String()
				if hop.Address == "" {
					hop.Address = obs.ip.String()
					hop.Port = obs.port
					hop.Raw = obs.raw
					hop.Source = obs.source
				}
			}
		}
		if conflict := detectSlotConflict(slot.position, seenIPs, sourceIPs); conflict != nil {
			slot.errors = append(slot.errors, conflict)
			slotErrors = append(slotErrors, conflict)
		}
		slot.consensus = consensusIP(seenIPs)
		if slot.consensus != nil {
			hop.Trusted = view.trusts(slot.consensus)
		}
		report.Hops = append(report.Hops, hop)
	}

	// Identity selection. Header hops are only authoritative when the direct
	// peer (or the Unix socket) is part of the configured trusted view.
	if peerIP != nil && peerTrusted {
		errs = append(errs, slotErrors...)
		for _, slot := range slots {
			if len(slot.errors) > 0 || slot.consensus == nil {
				// Stop at the first unusable hop; the peer remains the safe
				// best-effort identity. All located errors were collected.
				break
			}
			terminal := slot.position == len(slots)
			if terminal || !view.trusts(slot.consensus) {
				report.ClientIP = slot.consensus.String()
				report.ClientSource = primarySlotSource(slot)
				break
			}
		}
		if report.ClientIP == "" {
			report.ClientIP = peerIP.String()
			report.ClientSource = chainSourceRemoteAddr
		}
	} else if peerIP != nil {
		// Direct or untrusted-peer connection: never let forwarded headers
		// move the identity. Header defects are untrusted input and are not
		// resolution errors.
		report.ClientIP = peerIP.String()
		report.ClientSource = chainSourceRemoteAddr
	}

	var resolveErr error
	if len(errs) > 0 {
		report.Errors = errs
		errorList := make([]error, len(errs))
		for i, e := range errs {
			errorList[i] = e
		}
		resolveErr = errors.Join(errorList...)
	}
	return report, resolveErr
}

// collectXFFObservations splits a joined X-Forwarded-For value into wire-order
// observations.
func collectXFFObservations(headerValue string) []chainObservation {
	if headerValue == "" {
		return nil
	}
	parts := strings.Split(headerValue, ",")
	observations := make([]chainObservation, 0, len(parts))
	for i, part := range parts {
		observations = append(observations, parseChainObservation(chainSourceXFF, i, part))
	}
	return observations
}

func parseChainObservation(source string, wireIndex int, raw string) chainObservation {
	ip, port, parseErr := parseChainAddress(raw)
	obs := chainObservation{
		source:    source,
		wireIndex: wireIndex,
		raw:       strings.TrimSpace(raw),
		ip:        ip,
		port:      port,
	}
	if parseErr != nil {
		obs.parseErr = parseErr
	}
	return obs
}

// detectSlotConflict returns a locatable conflict error when at least two
// sources at one hop supply distinct IP literals.
func detectSlotConflict(hop int, seen []net.IP, sourceIPs map[string]string) *ProxyChainError {
	if len(seen) < 2 {
		return nil
	}
	first := seen[0]
	for _, candidate := range seen[1:] {
		if candidate.Equal(first) {
			continue
		}
		orderedSources := []string{chainSourceXFF, chainSourceForwarded, chainSourceXRealIP}
		parts := make([]string, 0, len(sourceIPs))
		conflict := make(map[string]string, len(sourceIPs))
		primary := ""
		for _, name := range orderedSources {
			ip, ok := sourceIPs[name]
			if !ok {
				continue
			}
			if primary == "" {
				primary = name
			}
			parts = append(parts, name+"="+ip)
			conflict[name] = ip
		}
		return &ProxyChainError{
			Kind:     ProxyChainSourceConflict,
			Source:   primary,
			Hop:      hop,
			Conflict: conflict,
			Message: fmt.Sprintf("gin: conflicting client address sources at proxy chain hop %d: %s (sources must agree on the hop address)",
				hop, strings.Join(parts, " vs ")),
		}
	}
	return nil
}

func consensusIP(ips []net.IP) net.IP {
	if len(ips) == 0 {
		return nil
	}
	first := ips[0]
	for _, ip := range ips[1:] {
		if !ip.Equal(first) {
			return nil
		}
	}
	return first
}

func primarySlotSource(slot *chainSlot) string {
	for _, preferred := range []string{chainSourceXFF, chainSourceForwarded, chainSourceXRealIP} {
		for _, obs := range slot.obs {
			if obs.source == preferred && obs.ip != nil {
				return obs.source
			}
		}
	}
	if len(slot.obs) > 0 {
		return slot.obs[0].source
	}
	return chainSourceRemoteAddr
}

func annotateObservationError(base *ProxyChainError, source string, hop, index int, raw string) *ProxyChainError {
	return locatedChainError(base.Kind, source, hop, index, raw, base.Message)
}

// locatedChainError builds a fully located ProxyChainError from an already
// rendered detail message.
func locatedChainError(kind ProxyChainErrorKind, source string, hop, index int, token, detail string) *ProxyChainError {
	location := fmt.Sprintf("at %s hop %d", source, hop)
	if index >= 0 {
		location += fmt.Sprintf(" entry %d", index)
	}
	return &ProxyChainError{
		Kind:    kind,
		Source:  source,
		Hop:     hop,
		Index:   index,
		Token:   truncateChainToken(strings.TrimSpace(token)),
		Message: detail + " (" + location + ")",
	}
}

func truncateChainToken(token string) string {
	if len(token) <= maxChainTokenLength {
		return token
	}
	return token[:maxChainTokenLength] + "..."
}

func ipStringOrEmpty(ip net.IP) string {
	if ip == nil {
		return ""
	}
	return ip.String()
}

// parseChainAddress parses one address token from a forwarding header.
// Accepted forms are a bare IPv4/IPv6 literal, IPv4:port, [IPv6] and
// [IPv6]:port. A present port is validated as a decimal 0..65535 number.
// The returned error is location-less; callers annotate it with the source
// and hop.
func parseChainAddress(token string) (net.IP, string, *ProxyChainError) {
	raw := strings.TrimSpace(token)
	if raw == "" {
		return nil, "", &ProxyChainError{
			Kind:    ProxyChainBrokenChain,
			Token:   token,
			Message: "gin: empty address token in proxy chain",
		}
	}
	// RFC 7239 quotes for= values; the parameter parser usually removes the
	// quotes, but tolerate them here as well.
	if len(raw) >= 2 && raw[0] == '"' && raw[len(raw)-1] == '"' {
		raw = strings.TrimSpace(raw[1 : len(raw)-1])
	}

	host, port, hasPort := splitChainHostPort(raw)
	if hasPort {
		if portErr := validateChainPort(port); portErr != nil {
			return nil, port, &ProxyChainError{
				Kind:    ProxyChainIllegalPort,
				Token:   token,
				Message: portErr.Error(),
			}
		}
	}
	ip := parseIP(host)
	if ip == nil {
		return nil, port, &ProxyChainError{
			Kind:    ProxyChainBrokenChain,
			Token:   token,
			Message: fmt.Sprintf("gin: invalid IP address %q in proxy chain", host),
		}
	}
	return ip, port, nil
}

// splitChainHostPort splits an address token into host and optional port.
// Unlike net.SplitHostPort it also accepts a bare bracketed IPv6 literal and
// leaves an empty port detectable so it can be reported as an illegal port.
func splitChainHostPort(raw string) (host, port string, hasPort bool) {
	if strings.HasPrefix(raw, "[") {
		if closeBracket := strings.IndexByte(raw, ']'); closeBracket > 0 {
			host = raw[1:closeBracket]
			tail := raw[closeBracket+1:]
			if strings.HasPrefix(tail, ":") {
				return host, tail[1:], true
			}
			return host, "", false
		}
		return raw, "", false
	}
	if strings.Count(raw, ":") == 1 {
		if colon := strings.LastIndexByte(raw, ':'); colon >= 0 {
			return raw[:colon], raw[colon+1:], true
		}
	}
	return raw, "", false
}

// validateChainPort checks that port is a non-empty decimal integer in the
// valid port range.
func validateChainPort(port string) error {
	if port == "" {
		return errors.New(`gin: illegal port "" in proxy chain: port is empty`)
	}
	for _, r := range port {
		if r < '0' || r > '9' {
			return fmt.Errorf("gin: illegal port %q in proxy chain: port must be a decimal number", port)
		}
	}
	if _, err := strconv.ParseUint(port, 10, 16); err != nil {
		return fmt.Errorf("gin: illegal port %q in proxy chain: port must be in 0..65535", port)
	}
	return nil
}

// forwardedForToken is one RFC 7239 "for" value in wire order.
type forwardedForToken struct {
	raw       string
	wireIndex int
}

// parseForwardedFor extracts the "for" parameters from all Forwarded header
// values in wire order. Elements are comma-separated and commas inside quoted
// parameter values are respected.
func parseForwardedFor(values []string) []forwardedForToken {
	tokens := make([]forwardedForToken, 0)
	wireIndex := 0
	for _, value := range values {
		for _, element := range splitForwardedElements(value) {
			params := parseForwardedParameters(element)
			if forValue, ok := params["for"]; ok {
				tokens = append(tokens, forwardedForToken{raw: forValue, wireIndex: wireIndex})
				wireIndex++
			}
		}
	}
	return tokens
}

// splitForwardedElements splits a Forwarded header value into elements on
// commas that are not inside double-quoted strings.
func splitForwardedElements(header string) []string {
	elements := make([]string, 0)
	var builder strings.Builder
	inQuotes := false
	escaped := false
	for _, r := range header {
		switch {
		case escaped:
			builder.WriteRune(r)
			escaped = false
		case r == '\\' && inQuotes:
			escaped = true
			builder.WriteRune(r)
		case r == '"':
			inQuotes = !inQuotes
			builder.WriteRune(r)
		case r == ',' && !inQuotes:
			elements = append(elements, builder.String())
			builder.Reset()
		default:
			builder.WriteRune(r)
		}
	}
	if builder.Len() > 0 {
		elements = append(elements, builder.String())
	}
	return elements
}

// parseForwardedParameters parses the semicolon-separated parameter list of
// one Forwarded element. Parameter names are lower-cased and quoted values
// are unquoted and unescaped.
func parseForwardedParameters(element string) map[string]string {
	params := make(map[string]string, 3)
	for _, part := range strings.Split(element, ";") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		key, value, ok := strings.Cut(part, "=")
		if !ok {
			continue
		}
		key = strings.ToLower(strings.TrimSpace(key))
		value = strings.TrimSpace(value)
		if len(value) >= 2 && value[0] == '"' && value[len(value)-1] == '"' {
			value = unquoteForwardedValue(value[1 : len(value)-1])
		}
		params[key] = value
	}
	return params
}

// unquoteForwardedValue removes RFC quoted-pair backslashes from a quoted
// Forwarded parameter value.
func unquoteForwardedValue(value string) string {
	if !strings.Contains(value, `\`) {
		return value
	}
	var builder strings.Builder
	builder.Grow(len(value))
	for i := 0; i < len(value); i++ {
		if value[i] == '\\' && i+1 < len(value) {
			i++
			builder.WriteByte(value[i])
			continue
		}
		builder.WriteByte(value[i])
	}
	return builder.String()
}

// validateHeaderChain is the historical X-Forwarded-For reverse walk against
// an explicit immutable CIDR list. It returns the left-most terminal client
// token exactly like Engine.validateHeader did before the snapshot refactor.
func validateHeaderChain(header string, cidrs []*net.IPNet) (clientIP string, valid bool) {
	if header == "" {
		return "", false
	}
	items := strings.Split(header, ",")
	for i := len(items) - 1; i >= 0; i-- {
		ipStr := strings.TrimSpace(items[i])
		ip := net.ParseIP(ipStr)
		if ip == nil {
			break
		}
		// X-Forwarded-For is appended by proxy; walk in reverse and stop at
		// the first untrusted proxy (or at the left-most terminal entry).
		if (i == 0) || !cidrContains(cidrs, ip) {
			return ipStr, true
		}
	}
	return "", false
}

// cidrContains reports whether ip is contained in any of cidrs.
func cidrContains(cidrs []*net.IPNet, ip net.IP) bool {
	for _, cidr := range cidrs {
		if cidr != nil && cidr.Contains(ip) {
			return true
		}
	}
	return false
}

// validateForwardedBestEffort runs the historical reverse-walk selection over
// RFC 7239 Forwarded "for" tokens. It is used by Context.ClientIP as a
// fallback after the configured RemoteIPHeaders yield no address.
func validateForwardedBestEffort(values []string, cidrs []*net.IPNet) (string, bool) {
	if len(values) == 0 {
		return "", false
	}
	tokens := parseForwardedFor(values)
	for i := len(tokens) - 1; i >= 0; i-- {
		ip, _, parseErr := parseChainAddress(tokens[i].raw)
		if parseErr != nil || ip == nil {
			break
		}
		if (i == 0) || !cidrContains(cidrs, ip) {
			return ip.String(), true
		}
	}
	return "", false
}

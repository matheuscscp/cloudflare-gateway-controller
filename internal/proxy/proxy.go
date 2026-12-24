// Copyright 2026 Matheus Pimenta.
// SPDX-License-Identifier: AGPL-3.0

package proxy

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"log"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/fluxcd/pkg/spiffe"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/rs/zerolog"
	"github.com/spiffe/go-spiffe/v2/mtls"
	"k8s.io/client-go/kubernetes"

	apiv1 "github.com/matheuscscp/cloudflare-gateway-controller/api/v1"
)

const (
	// HeaderConfigNotLoaded is set on responses when the proxy has no configuration
	// loaded yet. The health check uses this to distinguish an internal 503 from a
	// proxied one.
	HeaderConfigNotLoaded = "X-Proxy-Config-Not-Loaded"
)

const (
	// FlagNamespace is the tunnel command flag for the namespace.
	FlagNamespace = "namespace"

	// FlagConfigMapName is the tunnel command flag for the ConfigMap name.
	FlagConfigMapName = "configmap-name"
)

const (
	// HealthPath is the HTTP path used by all probes (startup, liveness,
	// readiness). The tunnel serves a single handler at this path.
	HealthPath = "/healthz"
)

// noKeepAliveTransport is a shared http.Transport with keep-alives disabled.
// Each request opens a fresh TCP connection through kube-proxy.
var noKeepAliveTransport = &http.Transport{DisableKeepAlives: true}

// h2cTransport is a shared HTTP/2 cleartext transport for gRPC backends.
var h2cTransport = func() http.RoundTripper {
	protocols := new(http.Protocols)
	protocols.SetUnencryptedHTTP2(true)
	return &http.Transport{Protocols: protocols}
}()

// Proxy is a reverse proxy that routes requests based on hostname and path
// prefix matching. The routing table is swapped atomically when the ConfigMap
// watcher detects a change.
type Proxy struct {
	config atomic.Pointer[Config]

	// errorLog is used by httputil.ReverseProxy for proxy error messages.
	// When nil, the default log package logger is used.
	errorLog *log.Logger

	// spiffeSource provides the X.509-SVID and trust bundles for SPIFFE mTLS
	// to backends configured with SPIFFE IDs. It is nil when SPIFFE is not
	// configured.
	spiffeSource mtls.Source

	// kubeClient is the in-cluster Kubernetes client used by virtual services
	// that serve Kubernetes API server endpoints.
	kubeClient kubernetes.Interface

	tlsTransportsMu sync.Mutex
	tlsTransports   map[tlsTransportKey]*http.Transport
}

// Option configures a Proxy.
type Option func(*Proxy)

// WithSPIFFESource configures the SPIFFE Workload API source used to
// authenticate to backends that require SPIFFE mTLS.
func WithSPIFFESource(source mtls.Source) Option {
	return func(p *Proxy) {
		p.spiffeSource = source
	}
}

// WithKubernetesClient configures the Kubernetes client used by virtual services.
func WithKubernetesClient(client kubernetes.Interface) Option {
	return func(p *Proxy) {
		p.kubeClient = client
	}
}

// NewProxy creates a Proxy with the given logger and options.
func NewProxy(zlog *zerolog.Logger, opts ...Option) *Proxy {
	var errorLog *log.Logger
	if zlog == nil {
		errorLog = log.Default()
	} else {
		errorLog = log.New(zlog, "", 0)
	}
	p := &Proxy{
		errorLog:      errorLog,
		tlsTransports: make(map[tlsTransportKey]*http.Transport),
	}
	for _, opt := range opts {
		opt(p)
	}
	return p
}

// StartHealthServer starts the health and Prometheus metrics server on addr.
// The cloudflaredHealth handler is called after the proxy health check passes
// to check cloudflared's own connection state. The server is shut down when
// ctx is cancelled.
func (p *Proxy) StartHealthServer(ctx context.Context, addr string, cloudflaredHealth http.Handler) {
	mux := http.NewServeMux()
	mux.HandleFunc(HealthPath, func(w http.ResponseWriter, r *http.Request) {
		if p.config.Load() == nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		cloudflaredHealth.ServeHTTP(w, r)
	})
	mux.Handle("/metrics", promhttp.InstrumentMetricHandler(
		prometheus.DefaultRegisterer, promhttp.HandlerFor(prometheus.DefaultGatherer, promhttp.HandlerOpts{
			EnableOpenMetrics: true,
			ProcessStartTime:  time.Now(),
		}),
	))
	server := &http.Server{Addr: addr, Handler: mux}
	go func() {
		<-ctx.Done()
		_ = server.Close()
	}()
	go func() {
		if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			p.errorLog.Fatalf("health server error: %v", err)
		}
	}()
}

// SetConfig atomically replaces the routing table.
func (p *Proxy) SetConfig(cfg *Config) {
	p.config.Store(cfg)

	// Configuration may have changed backend TLS settings or protocols. Drop
	// cached TLS transports so stale settings cannot be reused.
	p.tlsTransportsMu.Lock()
	old := p.tlsTransports
	p.tlsTransports = make(map[tlsTransportKey]*http.Transport)
	p.tlsTransportsMu.Unlock()
	for _, tr := range old {
		tr.CloseIdleConnections()
	}
}

// isGRPC reports whether the request is a gRPC request by checking if the
// Content-Type header starts with "application/grpc".
func isGRPC(r *http.Request) bool {
	return strings.HasPrefix(r.Header.Get("Content-Type"), "application/grpc")
}

// resolveBackend matches a request to a route and picks a backend.
// Returns the route, backend, whether a session was hit, and the
// session createdAt timestamp (for cookie re-issue).
func (p *Proxy) resolveBackend(r *http.Request) (*Route, *Backend, bool, int64, error) {
	cfg := p.config.Load()
	if cfg == nil {
		return nil, nil, false, 0, errConfigNotLoaded
	}

	route := matchRoute(cfg, r, isGRPC(r))
	if route == nil {
		return nil, nil, false, 0, errNoRoute
	}
	if route.VirtualService != "" {
		return route, nil, false, 0, nil
	}

	// Session persistence: try to resolve an existing session.
	var backend *Backend
	var sessionHit bool
	var sessionCreatedAt int64
	if route.SessionPersistence != nil {
		backend, sessionCreatedAt, sessionHit = resolveSession(route, r)
	}

	// Fall back to weighted random selection.
	if backend == nil {
		backend = pickBackend(route)
	}
	if backend == nil {
		return nil, nil, false, 0, errNoBackend
	}

	return route, backend, sessionHit, sessionCreatedAt, nil
}

var (
	errConfigNotLoaded = fmt.Errorf("no configuration loaded")
	errNoRoute         = fmt.Errorf("no matching route")
	errNoBackend       = fmt.Errorf("no available backend")
)

// ServeHTTP implements http.Handler. It is called by cloudflared's origin proxy
// for regular HTTP requests (not WebSocket or gRPC). It matches the request by
// hostname (exact) then longest PathPrefix, picks a weighted backend, and
// forwards the request via httputil.ReverseProxy.
func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	route, backend, sessionHit, sessionCreatedAt, err := p.resolveBackend(r)
	if err != nil {
		switch err {
		case errConfigNotLoaded:
			w.Header().Set(HeaderConfigNotLoaded, "true")
			http.Error(w, err.Error(), http.StatusServiceUnavailable)
		case errNoRoute:
			http.NotFound(w, r)
		case errNoBackend:
			http.Error(w, err.Error(), http.StatusBadGateway)
		}
		return
	}

	if route.VirtualService != "" {
		p.serveVirtualService(w, r, route)
		return
	}

	rt, err := p.transportFor(route, backend)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}

	proxy := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetXForwarded()
			pr.Out.URL.Scheme = backend.serviceURL.Scheme
			pr.Out.URL.Host = backend.serviceURL.Host
			if backend.HostHeader != "" {
				pr.Out.Host = backend.HostHeader
			}
		},
		Transport: rt,
		ErrorLog:  p.errorLog,
	}

	// Set or re-issue cookie (cookie-based persistence only).
	// Re-issue on every response when idleTimeout is configured to refresh lastActivity.
	if needsSessionCookie(route, sessionHit) {
		proxy.ModifyResponse = func(resp *http.Response) error {
			setSessionCookie(resp.Header, route, backend, sessionHit, sessionCreatedAt)
			return nil
		}
	}

	proxy.ServeHTTP(w, r)
}

// serveVirtualService handles a matched controller-provided virtual service.
func (p *Proxy) serveVirtualService(w http.ResponseWriter, r *http.Request, route *Route) {
	if route.VirtualService != apiv1.VirtualServiceKubernetesOIDCDiscovery {
		http.Error(w, "unsupported virtual service", http.StatusBadGateway)
		return
	}
	if p.kubeClient == nil {
		http.Error(w, "kubernetes client is not configured", http.StatusServiceUnavailable)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	res := p.kubeClient.Discovery().RESTClient().Get().
		AbsPath(r.URL.Path).
		Do(r.Context())
	var status int
	var contentType string
	res.StatusCode(&status)
	res.ContentType(&contentType)
	body, err := res.Raw()
	if err != nil {
		p.errorLog.Printf("virtual service %s: fetching %s: %v", route.VirtualService, r.URL.Path, err)
		http.Error(w, "failed to fetch Kubernetes OIDC discovery document", http.StatusBadGateway)
		return
	}
	if status == 0 {
		status = http.StatusOK
	}
	if contentType != "" {
		w.Header().Set("Content-Type", contentType)
	}
	w.WriteHeader(status)
	if r.Method != http.MethodHead {
		_, _ = w.Write(body)
	}
}

// RoundTrip implements http.RoundTripper. It is called by cloudflared's origin
// proxy for WebSocket upgrades and gRPC requests, which require direct control
// over the HTTP round-trip (httputil.ReverseProxy's Hijack-based WebSocket
// handling doesn't work with cloudflared's streams, and gRPC needs HTTP/2
// framing with body flushing for streaming RPCs). It resolves the backend using
// the same routing logic as ServeHTTP and rewrites the request URL.
func (p *Proxy) RoundTrip(r *http.Request) (*http.Response, error) {
	route, backend, sessionHit, sessionCreatedAt, err := p.resolveBackend(r)
	if err != nil {
		return nil, err
	}
	if route.VirtualService != "" {
		return nil, fmt.Errorf("virtual service %q does not support streaming or gRPC", route.VirtualService)
	}

	r.URL.Scheme = backend.serviceURL.Scheme
	r.URL.Host = backend.serviceURL.Host
	if backend.HostHeader != "" {
		r.Host = backend.HostHeader
	}
	rt, err := p.transportFor(route, backend)
	if err != nil {
		return nil, err
	}
	resp, err := rt.RoundTrip(r)
	if err != nil {
		return nil, err
	}

	if needsSessionCookie(route, sessionHit) {
		setSessionCookie(resp.Header, route, backend, sessionHit, sessionCreatedAt)
	}
	return resp, nil
}

// ProtocolGRPC is the Protocol value for gRPC routes.
const ProtocolGRPC = "grpc"

// transportForRoute returns the appropriate HTTP transport for the route's protocol.
// gRPC routes use h2c (HTTP/2 cleartext); everything else uses HTTP/1.1.
func transportForRoute(route *Route) http.RoundTripper {
	if route.Protocol == ProtocolGRPC {
		return h2cTransport
	}
	return noKeepAliveTransport
}

type tlsTransportKey struct {
	protocol    string
	spiffeIDs   string
	hostname    string
	caCert      string
	subjectAlts string
}

// transportFor returns the HTTP transport for a backend. Backends with SPIFFE
// IDs or standard TLS settings use TLS; other backends use the plain transport
// for the route protocol.
func (p *Proxy) transportFor(route *Route, backend *Backend) (http.RoundTripper, error) {
	if len(backend.SPIFFEIDs) == 0 && backend.TLS == nil {
		return transportForRoute(route), nil
	}

	key := tlsTransportKey{protocol: route.Protocol}
	if len(backend.SPIFFEIDs) > 0 {
		key.spiffeIDs = strings.Join(backend.SPIFFEIDs, "\x00")
	} else {
		key.hostname = backend.TLS.Hostname
		key.caCert = backend.TLS.CACertificate
		sans := make([]string, 0, len(backend.TLS.SubjectAltNames))
		for _, san := range backend.TLS.SubjectAltNames {
			sans = append(sans, san.Type+"\x00"+san.Hostname+"\x00"+san.URI)
		}
		key.subjectAlts = strings.Join(sans, "\x00")
	}
	p.tlsTransportsMu.Lock()
	defer p.tlsTransportsMu.Unlock()
	if tr, ok := p.tlsTransports[key]; ok {
		return tr, nil
	}

	grpc := route.Protocol == ProtocolGRPC
	if len(backend.SPIFFEIDs) > 0 {
		if p.spiffeSource == nil {
			return nil, fmt.Errorf("backend %s requires SPIFFE mTLS but SPIFFE Workload API is not configured", backend.Service)
		}
		tlsConfig, err := spiffe.BuildTLSConfig(p.spiffeSource, backend.SPIFFEIDs...)
		if err != nil {
			return nil, fmt.Errorf("building SPIFFE TLS config for backend %s: %w", backend.Service, err)
		}
		tr := newTLSTransport(tlsConfig, grpc, true)
		p.tlsTransports[key] = tr
		return tr, nil
	}

	tlsConfig, err := buildStandardTLSConfig(backend.TLS)
	if err != nil {
		return nil, fmt.Errorf("building TLS config for backend %s: %w", backend.Service, err)
	}
	tr := newTLSTransport(tlsConfig, grpc, false)
	p.tlsTransports[key] = tr
	return tr, nil
}

// buildStandardTLSConfig builds a standard TLS client configuration for a
// backend. Hostname is used for SNI and certificate hostname verification. If
// SubjectAltNames are configured, the certificate chain is verified against
// the CA roots and the leaf certificate must match at least one SAN instead of
// Hostname.
func buildStandardTLSConfig(backendTLS *BackendTLS) (*tls.Config, error) {
	roots, err := parseCACertPool(backendTLS.CACertificate)
	if err != nil {
		return nil, err
	}
	cfg := &tls.Config{
		MinVersion: tls.VersionTLS12,
		ServerName: backendTLS.Hostname,
		RootCAs:    roots,
	}
	if len(backendTLS.SubjectAltNames) == 0 {
		return cfg, nil
	}

	sans := make([]BackendTLSSAN, len(backendTLS.SubjectAltNames))
	copy(sans, backendTLS.SubjectAltNames)
	cfg.InsecureSkipVerify = true //nolint:gosec // certificate chain and SANs are verified by VerifyConnection
	cfg.VerifyConnection = func(state tls.ConnectionState) error {
		if len(state.PeerCertificates) == 0 {
			return fmt.Errorf("backend presented no certificates")
		}
		leaf := state.PeerCertificates[0]
		intermediates := x509.NewCertPool()
		for _, cert := range state.PeerCertificates[1:] {
			intermediates.AddCert(cert)
		}
		if _, err := leaf.Verify(x509.VerifyOptions{
			Roots:         roots,
			Intermediates: intermediates,
			KeyUsages:     []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		}); err != nil {
			return fmt.Errorf("verifying backend certificate chain: %w", err)
		}
		for _, san := range sans {
			switch san.Type {
			case BackendTLSSANTypeHostname:
				if err := leaf.VerifyHostname(san.Hostname); err == nil {
					return nil
				}
			case BackendTLSSANTypeURI:
				for _, uri := range leaf.URIs {
					if uri.String() == san.URI {
						return nil
					}
				}
			}
		}
		return fmt.Errorf("backend certificate does not match any configured subjectAltNames")
	}
	return cfg, nil
}

// newTLSTransport creates an HTTP transport that performs TLS with the given
// configuration. When suppressSNI is true, a custom dialer is used so the
// backend hostname is not sent as SNI (used for SPIFFE, where identity
// verification replaces hostname verification).
func newTLSTransport(tlsConfig *tls.Config, grpc, suppressSNI bool) *http.Transport {
	if suppressSNI {
		tlsConfig.ServerName = ""
	}
	protocols := new(http.Protocols)
	if grpc {
		protocols.SetHTTP2(true)
	} else {
		protocols.SetHTTP1(true)
		tlsConfig.NextProtos = []string{"http/1.1"}
	}

	tr := &http.Transport{
		TLSClientConfig:   tlsConfig,
		Protocols:         protocols,
		DisableKeepAlives: !grpc,
	}
	if suppressSNI {
		tr.DialTLSContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			conn, err := (&net.Dialer{}).DialContext(ctx, network, addr)
			if err != nil {
				return nil, err
			}
			cfg := tr.TLSClientConfig.Clone()
			cfg.ServerName = ""
			return tls.Client(conn, cfg), nil
		}
	}
	return tr
}

// resolveSession attempts to find the backend for an existing session.
// Returns the backend, the original createdAt timestamp (for cookie re-issue),
// and true if the session is valid, or nil/0/false otherwise.
func resolveSession(route *Route, r *http.Request) (*Backend, int64, bool) {
	sp := route.SessionPersistence

	switch sp.Type {
	case "Cookie":
		cookie, err := r.Cookie(sp.SessionName)
		if err != nil {
			return nil, 0, false
		}
		backendID, createdAt, lastActivity, ok := parseSessionCookie(cookie.Value)
		if !ok {
			return nil, 0, false
		}
		now := time.Now().Unix()
		// Check absolute timeout.
		if sp.absoluteTimeout > 0 {
			elapsed := time.Duration(now-createdAt) * time.Second
			if elapsed > sp.absoluteTimeout {
				return nil, 0, false
			}
		}
		// Check idle timeout.
		if sp.idleTimeout > 0 {
			elapsed := time.Duration(now-lastActivity) * time.Second
			if elapsed > sp.idleTimeout {
				return nil, 0, false
			}
		}
		backend := findBackendByID(route, backendID)
		if backend == nil {
			return nil, 0, false
		}
		return backend, createdAt, true

	case "Header":
		backendID := r.Header.Get(sp.SessionName)
		if backendID == "" {
			return nil, 0, false
		}
		backend := findBackendByID(route, backendID)
		if backend == nil {
			return nil, 0, false
		}
		return backend, 0, true
	}

	return nil, 0, false
}

// findBackendByID finds a backend with the given ID and weight > 0.
func findBackendByID(route *Route, id string) *Backend {
	for i := range route.Backends {
		if route.Backends[i].id == id && route.Backends[i].Weight > 0 {
			return &route.Backends[i]
		}
	}
	return nil
}

// sessionCookieValue creates a cookie value. When withLastActivity is false the
// format is "backendID.createdAt"; when true it is "backendID.createdAt.now"
// where now is the current Unix timestamp used as the last-activity marker.
func sessionCookieValue(backendID string, createdAt int64, withLastActivity bool) string {
	if withLastActivity {
		return backendID + "." + strconv.FormatInt(createdAt, 10) + "." + strconv.FormatInt(time.Now().Unix(), 10)
	}
	return backendID + "." + strconv.FormatInt(createdAt, 10)
}

// parseSessionCookie parses a cookie value in the format "backendID.createdAt"
// or "backendID.createdAt.lastActivity". When the lastActivity segment is
// absent, lastActivity is set equal to createdAt.
func parseSessionCookie(value string) (backendID string, createdAt, lastActivity int64, ok bool) {
	// First cut: backendID . rest
	id, rest, found := strings.Cut(value, ".")
	if !found {
		return "", 0, 0, false
	}

	// Second cut: createdAt [ . lastActivity ]
	createdStr, lastActStr, hasLastAct := strings.Cut(rest, ".")

	created, err := strconv.ParseInt(createdStr, 10, 64)
	if err != nil {
		return "", 0, 0, false
	}

	if !hasLastAct {
		return id, created, created, true
	}

	// Reject extra dots (e.g. "a.1.2.3").
	if strings.ContainsRune(lastActStr, '.') {
		return "", 0, 0, false
	}

	lastAct, err := strconv.ParseInt(lastActStr, 10, 64)
	if err != nil {
		return "", 0, 0, false
	}
	return id, created, lastAct, true
}

// cookieMaxAge computes the Max-Age for a Permanent cookie. When only
// absoluteTimeout is set, Max-Age equals absoluteTimeout. When only idleTimeout
// is set, Max-Age equals idleTimeout. When both are set, Max-Age is the minimum
// of the remaining absolute timeout and idleTimeout.
func cookieMaxAge(sp *SessionPersistence, createdAt int64) int {
	abs := sp.absoluteTimeout > 0
	idle := sp.idleTimeout > 0
	switch {
	case abs && idle:
		remaining := int(sp.absoluteTimeout.Seconds()) - int(time.Now().Unix()-createdAt)
		idleSec := int(sp.idleTimeout.Seconds())
		if remaining < idleSec {
			return remaining
		}
		return idleSec
	case abs:
		return int(sp.absoluteTimeout.Seconds())
	case idle:
		return int(sp.idleTimeout.Seconds())
	default:
		return 0
	}
}

// needsSessionCookie reports whether a session cookie should be set or
// re-issued on the response.
func needsSessionCookie(route *Route, sessionHit bool) bool {
	sp := route.SessionPersistence
	return sp != nil && sp.Type == "Cookie" && (!sessionHit || sp.idleTimeout > 0)
}

// setSessionCookie adds a Set-Cookie header for session persistence.
func setSessionCookie(h http.Header, route *Route, backend *Backend, sessionHit bool, sessionCreatedAt int64) {
	sp := route.SessionPersistence
	createdAt := sessionCreatedAt
	if !sessionHit {
		createdAt = time.Now().Unix()
	}
	cookiePath := route.PathPrefix
	if cookiePath == "" {
		cookiePath = "/"
	}
	cookie := &http.Cookie{
		Name:     sp.SessionName,
		Value:    sessionCookieValue(backend.id, createdAt, sp.idleTimeout > 0),
		Path:     cookiePath,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	}
	if sp.CookieLifetimeType == "Permanent" {
		cookie.MaxAge = cookieMaxAge(sp, createdAt)
	}
	if v := cookie.String(); v != "" {
		h.Add("Set-Cookie", v)
	}
}

// pickBackend selects a backend from the route using weighted random selection.
// Backends with weight 0 are never selected. Returns nil if no backend is
// available (empty slice or all weights are 0).
func pickBackend(route *Route) *Backend {
	if route.totalWeight <= 0 {
		return nil
	}

	r := rand.Int32N(route.totalWeight)
	var cumulative int32
	for i := range route.Backends {
		cumulative += route.Backends[i].Weight
		if r < cumulative {
			return &route.Backends[i]
		}
	}
	return nil // unreachable
}

// matchRoute finds the best matching route for the request: exact hostname
// match via the precomputed index, protocol match, and then match precedence
// (exact path, longest prefix path, method, header/query/gRPC method
// specificity). Returns nil if no route matches.
func matchRoute(cfg *Config, r *http.Request, grpc bool) *Route {
	host := r.Host
	// Strip port from host if present.
	if i := strings.LastIndex(host, ":"); i != -1 {
		host = host[:i]
	}

	path := r.URL.Path
	query := r.URL.Query()
	routes := cfg.routesByHost[host]
	var best *Route
	var bestScore routeMatchScore
	for _, route := range routes {
		if grpc != (route.Protocol == ProtocolGRPC) {
			continue
		}
		if route.Method != "" && route.Method != r.Method {
			continue
		}
		if !routeMatchesPath(route, path) ||
			!routeMatchesHeaders(route, r.Header) ||
			!routeMatchesQueryParams(route, query) ||
			!routeMatchesGRPCMethod(route, path) {
			continue
		}
		score := scoreRouteMatch(route)
		if best == nil || score.betterThan(bestScore) {
			best = route
			bestScore = score
		}
	}
	return best
}

// routeMatchesPath matches the request path according to the route's path type.
func routeMatchesPath(route *Route, path string) bool {
	value := route.PathPrefix
	if value == "" {
		value = "/"
	}
	switch route.PathType {
	case PathMatchTypeExact:
		return path == value
	case PathMatchTypeRegularExpression:
		return route.pathRegexp != nil && route.pathRegexp.MatchString(path)
	}
	if value == "/" {
		return strings.HasPrefix(path, "/")
	}
	prefix := strings.TrimRight(value, "/")
	if prefix == "" {
		return strings.HasPrefix(path, "/")
	}
	return path == prefix || strings.HasPrefix(path, prefix+"/")
}

// routeMatchesHeaders checks all header matches, case-insensitively on header
// names and case-sensitively on values (exact or regular expression).
func routeMatchesHeaders(route *Route, headers http.Header) bool {
	for i := range route.Headers {
		match := &route.Headers[i]
		matched := false
		for name, values := range headers {
			if !strings.EqualFold(name, match.Name) {
				continue
			}
			for _, value := range values {
				if match.Type == MatchTypeRegularExpression {
					if match.regexp != nil && match.regexp.MatchString(value) {
						matched = true
						break
					}
				} else if value == match.Value {
					matched = true
					break
				}
			}
			if matched {
				break
			}
		}
		if !matched {
			return false
		}
	}
	return true
}

// routeMatchesQueryParams checks all query parameter matches. When a query
// parameter is repeated, the first value is considered.
func routeMatchesQueryParams(route *Route, query url.Values) bool {
	for i := range route.QueryParams {
		match := &route.QueryParams[i]
		values, ok := query[match.Name]
		if !ok || len(values) == 0 {
			return false
		}
		if match.Type == MatchTypeRegularExpression {
			if match.regexp == nil || !match.regexp.MatchString(values[0]) {
				return false
			}
		} else if values[0] != match.Value {
			return false
		}
	}
	return true
}

// routeMatchesGRPCMethod checks a gRPC service and/or method match against the
// request path (/<service>/<method>).
func routeMatchesGRPCMethod(route *Route, path string) bool {
	if route.GRPCMethod == nil {
		return true
	}
	trimmed := strings.TrimPrefix(path, "/")
	service, method, ok := strings.Cut(trimmed, "/")
	if !ok || service == "" || method == "" || strings.Contains(method, "/") {
		return false
	}
	match := route.GRPCMethod
	if match.Type == MatchTypeRegularExpression {
		if match.Service != "" && (match.serviceRegexp == nil || !match.serviceRegexp.MatchString(service)) {
			return false
		}
		if match.Method != "" && (match.methodRegexp == nil || !match.methodRegexp.MatchString(method)) {
			return false
		}
		return true
	}
	if match.Service != "" && match.Service != service {
		return false
	}
	if match.Method != "" && match.Method != method {
		return false
	}
	return true
}

type routeMatchScore struct {
	pathRank       int
	pathLen        int
	method         bool
	headerCount    int
	queryCount     int
	grpcServiceLen int
	grpcMethodLen  int
}

func scoreRouteMatch(route *Route) routeMatchScore {
	pathRank := 2 // PathPrefix
	switch route.PathType {
	case PathMatchTypeExact:
		pathRank = 3
	case PathMatchTypeRegularExpression:
		pathRank = 1
	}
	pathLen := len(route.PathPrefix)
	if route.PathType == PathMatchTypeRegularExpression {
		pathLen = 0 // all regular expression paths share the same path precedence
	}
	score := routeMatchScore{
		pathRank:    pathRank,
		pathLen:     pathLen,
		method:      route.Method != "",
		headerCount: len(route.Headers),
		queryCount:  len(route.QueryParams),
	}
	if score.pathLen == 0 {
		score.pathLen = 1
	}
	if route.GRPCMethod != nil {
		score.grpcServiceLen = len(route.GRPCMethod.Service)
		score.grpcMethodLen = len(route.GRPCMethod.Method)
	}
	return score
}

func (s routeMatchScore) betterThan(other routeMatchScore) bool {
	switch {
	case s.pathRank != other.pathRank:
		return s.pathRank > other.pathRank
	case s.pathLen != other.pathLen:
		return s.pathLen > other.pathLen
	case s.method != other.method:
		return s.method
	case s.grpcServiceLen != other.grpcServiceLen:
		return s.grpcServiceLen > other.grpcServiceLen
	case s.grpcMethodLen != other.grpcMethodLen:
		return s.grpcMethodLen > other.grpcMethodLen
	case s.headerCount != other.headerCount:
		return s.headerCount > other.headerCount
	default:
		return s.queryCount > other.queryCount
	}
}

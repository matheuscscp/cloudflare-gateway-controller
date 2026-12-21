// Copyright 2026 Matheus Pimenta.
// SPDX-License-Identifier: AGPL-3.0

package proxy

import (
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"fmt"
	"net/url"
	"time"

	cryptov1 "github.com/fluxcd/pkg/apis/crypto/v1"
)

const (
	// BackendTLSSANTypeHostname is a Hostname subjectAltName for standard TLS.
	BackendTLSSANTypeHostname = "Hostname"

	// BackendTLSSANTypeURI is a URI subjectAltName for standard TLS.
	BackendTLSSANTypeURI = "URI"
)

// Config is the top-level proxy configuration, serialized as YAML
// in the per-Gateway ConfigMap.
type Config struct {
	Routes []Route `json:"routes"`

	routesByHost map[string][]*Route // hostname -> routes index, populated by Config.Parse
}

// Parse validates and parses every backend's Service URL, computes backend IDs,
// and parses session persistence timeouts. It must be called before the Config
// is used by the Proxy. Returns an error if any URL is invalid.
func (c *Config) Parse() error {
	for i := range c.Routes {
		var totalWeight int32
		for j := range c.Routes[i].Backends {
			b := &c.Routes[i].Backends[j]
			u, err := url.Parse(b.Service)
			if err != nil {
				return fmt.Errorf("route %d (%s) backend %d: invalid service URL %q: %w",
					i, c.Routes[i].Hostname, j, b.Service, err)
			}
			b.serviceURL = u
			if b.TLS != nil {
				if len(b.SPIFFEIDs) > 0 {
					return fmt.Errorf("route %d (%s) backend %d: SPIFFE mTLS and standard TLS are mutually exclusive",
						i, c.Routes[i].Hostname, j)
				}
				if b.TLS.Hostname == "" {
					return fmt.Errorf("route %d (%s) backend %d: standard TLS hostname is required",
						i, c.Routes[i].Hostname, j)
				}
				for k, san := range b.TLS.SubjectAltNames {
					switch san.Type {
					case BackendTLSSANTypeHostname:
						if san.Hostname == "" {
							return fmt.Errorf("route %d (%s) backend %d: standard TLS subjectAltNames[%d] hostname is required",
								i, c.Routes[i].Hostname, j, k)
						}
					case BackendTLSSANTypeURI:
						if san.URI == "" {
							return fmt.Errorf("route %d (%s) backend %d: standard TLS subjectAltNames[%d] uri is required",
								i, c.Routes[i].Hostname, j, k)
						}
					default:
						return fmt.Errorf("route %d (%s) backend %d: invalid standard TLS subjectAltNames[%d] type %q",
							i, c.Routes[i].Hostname, j, k, san.Type)
					}
				}
				if _, err := parseCACertPool(b.TLS.CACertificate); err != nil {
					return fmt.Errorf("route %d (%s) backend %d: invalid CA certificate: %w",
						i, c.Routes[i].Hostname, j, err)
				}
			}
			for _, id := range b.SPIFFEIDs {
				if _, err := cryptov1.ParseSPIFFEID(id); err != nil {
					return fmt.Errorf("route %d (%s) backend %d: invalid SPIFFE peer %q: %w",
						i, c.Routes[i].Hostname, j, id, err)
				}
			}
			if len(b.SPIFFEIDs) > 0 && u.Scheme != "https" {
				return fmt.Errorf("route %d (%s) backend %d: SPIFFE mTLS requires an https service URL, got %q",
					i, c.Routes[i].Hostname, j, b.Service)
			}
			if b.TLS != nil && u.Scheme != "https" {
				return fmt.Errorf("route %d (%s) backend %d: standard TLS requires an https service URL, got %q",
					i, c.Routes[i].Hostname, j, b.Service)
			}
			h := sha256.Sum256([]byte(b.Service))
			b.id = hex.EncodeToString(h[:])[:16]
			totalWeight += b.Weight
		}
		c.Routes[i].totalWeight = totalWeight
		if sp := c.Routes[i].SessionPersistence; sp != nil {
			if sp.AbsoluteTimeout != "" {
				d, err := time.ParseDuration(sp.AbsoluteTimeout)
				if err != nil {
					return fmt.Errorf("route %d (%s): invalid absoluteTimeout %q: %w",
						i, c.Routes[i].Hostname, sp.AbsoluteTimeout, err)
				}
				sp.absoluteTimeout = d
			}
			if sp.IdleTimeout != "" {
				d, err := time.ParseDuration(sp.IdleTimeout)
				if err != nil {
					return fmt.Errorf("route %d (%s): invalid idleTimeout %q: %w",
						i, c.Routes[i].Hostname, sp.IdleTimeout, err)
				}
				sp.idleTimeout = d
			}
		}
	}

	// Build hostname index for O(1) lookup in matchRoute.
	c.routesByHost = make(map[string][]*Route, len(c.Routes))
	for i := range c.Routes {
		h := c.Routes[i].Hostname
		c.routesByHost[h] = append(c.routesByHost[h], &c.Routes[i])
	}

	return nil
}

// SessionPersistence configures session affinity for a route.
type SessionPersistence struct {
	Type               string `json:"type"`                         // "Cookie" or "Header"
	SessionName        string `json:"sessionName"`                  // cookie/header name
	AbsoluteTimeout    string `json:"absoluteTimeout,omitempty"`    // Go duration string
	IdleTimeout        string `json:"idleTimeout,omitempty"`        // Go duration string
	CookieLifetimeType string `json:"cookieLifetimeType,omitempty"` // "Session" or "Permanent"

	absoluteTimeout time.Duration
	idleTimeout     time.Duration
}

// parseCACertPool parses a PEM-encoded CA certificate bundle. An empty bundle
// returns a nil pool, which uses the system trust store.
func parseCACertPool(pemData string) (*x509.CertPool, error) {
	if pemData == "" {
		return nil, nil
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM([]byte(pemData)) {
		return nil, fmt.Errorf("CA certificate bundle does not contain any valid PEM certificates")
	}
	return pool, nil
}

// BackendTLS configures standard TLS to a backend.
type BackendTLS struct {
	Hostname        string          `json:"hostname"`                  // SNI and certificate verification hostname
	CACertificate   string          `json:"caCertificate,omitempty"`   // PEM bundle; empty uses system roots
	SubjectAltNames []BackendTLSSAN `json:"subjectAltNames,omitempty"` // optional explicit certificate authentication
}

// BackendTLSSAN is an expected Subject Alternative Name on a backend
// certificate when standard TLS uses explicit subjectAltNames.
type BackendTLSSAN struct {
	Type     string `json:"type"`               // "Hostname" or "URI"
	Hostname string `json:"hostname,omitempty"` // set when Type is Hostname
	URI      string `json:"uri,omitempty"`      // set when Type is URI
}

// Backend maps a service URL and weight for weighted traffic splitting.
type Backend struct {
	Service    string      `json:"service"`              // e.g. "http://my-svc.ns.svc.cluster.local:8080"
	Weight     int32       `json:"weight"`               // default 1, range 0–1,000,000
	SPIFFEIDs  []string    `json:"spiffeIDs,omitempty"`  // expected SPIFFE IDs for SPIFFE mTLS
	TLS        *BackendTLS `json:"tls,omitempty"`        // standard TLS configuration
	HostHeader string      `json:"hostHeader,omitempty"` // optional outbound Host header override

	serviceURL *url.URL // pre-parsed Service URL, populated by Config.Parse
	id         string   // hex(sha256(Service))[:16], populated by Config.Parse
}

// Route maps a hostname + optional path prefix to one or more weighted backend
// service URLs.
type Route struct {
	Hostname           string              `json:"hostname"`             // e.g. "app.example.com"
	PathPrefix         string              `json:"pathPrefix,omitempty"` // e.g. "/api" (match only, forwarded as-is)
	Protocol           string              `json:"protocol,omitempty"`   // "" for HTTP, "grpc" for gRPC
	Owner              string              `json:"owner,omitempty"`      // "namespace/name" of the owning route
	OwnerKind          string              `json:"ownerKind,omitempty"`  // "HTTPRoute" or "GRPCRoute"
	Backends           []Backend           `json:"backends"`
	SessionPersistence *SessionPersistence `json:"sessionPersistence,omitempty"`

	totalWeight int32 // sum of backend weights, populated by Config.Parse
}

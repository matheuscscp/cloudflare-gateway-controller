// Copyright 2026 Matheus Pimenta.
// SPDX-License-Identifier: AGPL-3.0

package proxy_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"io"
	"log"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	. "github.com/onsi/gomega"
	"github.com/rs/zerolog"

	"github.com/matheuscscp/cloudflare-gateway-controller/internal/proxy"
)

func (ca *testCA) newServerCertificate(t *testing.T, dnsNames, uris []string) tls.Certificate {
	t.Helper()
	g := NewWithT(t)

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	g.Expect(err).NotTo(HaveOccurred())
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(100),
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     dnsNames,
	}
	for _, rawURI := range uris {
		u, err := url.Parse(rawURI)
		g.Expect(err).NotTo(HaveOccurred())
		tmpl.URIs = append(tmpl.URIs, u)
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, &key.PublicKey, ca.key)
	g.Expect(err).NotTo(HaveOccurred())
	return tls.Certificate{
		Certificate: [][]byte{der},
		PrivateKey:  key,
	}
}

func (ca *testCA) pem(t *testing.T) string {
	t.Helper()
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ca.cert.Raw}))
}

func startStandardTLSServer(t *testing.T, cert tls.Certificate, enableHTTP2 bool, handler http.Handler) (*httptest.Server, <-chan string) {
	t.Helper()
	sniCh := make(chan string, 16)
	server := httptest.NewUnstartedServer(handler)
	server.EnableHTTP2 = enableHTTP2
	server.Config.ErrorLog = log.New(io.Discard, "", 0)
	server.TLS = &tls.Config{
		MinVersion:   tls.VersionTLS12,
		Certificates: []tls.Certificate{cert},
		GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
			sniCh <- hello.ServerName
			return nil, nil
		},
	}
	server.StartTLS()
	t.Cleanup(server.Close)
	return server, sniCh
}

func newDiscardProxy(t *testing.T) *proxy.Proxy {
	t.Helper()
	zlog := zerolog.New(io.Discard)
	return proxy.NewProxy(&zlog)
}

func TestProxy_StandardTLSCustomCA(t *testing.T) {
	g := NewWithT(t)

	ca := newProxyTestCA(t)
	cert := ca.newServerCertificate(t, []string{"backend.internal"}, nil)
	server, sniCh := startStandardTLSServer(t, cert, false, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))

	p := newDiscardProxy(t)
	setConfig(t, p, &proxy.Config{
		Routes: []proxy.Route{{
			Hostname: "app.example.com",
			Backends: []proxy.Backend{{
				Service: server.URL,
				Weight:  1,
				TLS: &proxy.BackendTLS{
					Hostname:      "backend.internal",
					CACertificate: ca.pem(t),
				},
			}},
		}},
	})

	req := httptest.NewRequest(http.MethodGet, "http://app.example.com/", nil)
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, req)
	g.Expect(rec.Code).To(Equal(http.StatusOK))
	g.Expect(rec.Body.String()).To(Equal("ok"))
	g.Expect(<-sniCh).To(Equal("backend.internal"))
}

func TestProxy_StandardTLSWrongHostname(t *testing.T) {
	g := NewWithT(t)

	ca := newProxyTestCA(t)
	cert := ca.newServerCertificate(t, []string{"backend.internal"}, nil)
	server, _ := startStandardTLSServer(t, cert, false, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))

	p := newDiscardProxy(t)
	setConfig(t, p, &proxy.Config{
		Routes: []proxy.Route{{
			Hostname: "app.example.com",
			Backends: []proxy.Backend{{
				Service: server.URL,
				Weight:  1,
				TLS: &proxy.BackendTLS{
					Hostname:      "other.internal",
					CACertificate: ca.pem(t),
				},
			}},
		}},
	})

	req := httptest.NewRequest(http.MethodGet, "http://app.example.com/", nil)
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, req)
	g.Expect(rec.Code).To(Equal(http.StatusBadGateway))
}

func TestProxy_StandardTLSSubjectAltNames(t *testing.T) {
	ca := newProxyTestCA(t)
	cert := ca.newServerCertificate(t, []string{"alt.internal"}, []string{"https://backend.example.com/id"})
	caPEM := ca.pem(t)

	tests := []struct {
		name   string
		sans   []proxy.BackendTLSSAN
		wantOK bool
	}{
		{
			name:   "matching hostname SAN",
			sans:   []proxy.BackendTLSSAN{{Type: proxy.BackendTLSSANTypeHostname, Hostname: "alt.internal"}},
			wantOK: true,
		},
		{
			name: "non-matching hostname SAN",
			sans: []proxy.BackendTLSSAN{{Type: proxy.BackendTLSSANTypeHostname, Hostname: "wrong.internal"}},
		},
		{
			name:   "matching URI SAN",
			sans:   []proxy.BackendTLSSAN{{Type: proxy.BackendTLSSANTypeURI, URI: "https://backend.example.com/id"}},
			wantOK: true,
		},
		{
			name: "non-matching URI SAN",
			sans: []proxy.BackendTLSSAN{{Type: proxy.BackendTLSSANTypeURI, URI: "https://backend.example.com/other"}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			server, sniCh := startStandardTLSServer(t, cert, false, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte("ok"))
			}))
			p := newDiscardProxy(t)
			setConfig(t, p, &proxy.Config{
				Routes: []proxy.Route{{
					Hostname: "app.example.com",
					Backends: []proxy.Backend{{
						Service: server.URL,
						Weight:  1,
						TLS: &proxy.BackendTLS{
							Hostname:        "backend.internal", // intentionally does not match cert DNS
							CACertificate:   caPEM,
							SubjectAltNames: tt.sans,
						},
					}},
				}},
			})
			req := httptest.NewRequest(http.MethodGet, "http://app.example.com/", nil)
			rec := httptest.NewRecorder()
			p.ServeHTTP(rec, req)
			if tt.wantOK {
				g.Expect(rec.Code).To(Equal(http.StatusOK))
				g.Expect(rec.Body.String()).To(Equal("ok"))
				g.Expect(<-sniCh).To(Equal("backend.internal"))
			} else {
				g.Expect(rec.Code).To(Equal(http.StatusBadGateway))
			}
		})
	}
}

func TestProxy_StandardTLSHostHeaderOverride(t *testing.T) {
	g := NewWithT(t)

	ca := newProxyTestCA(t)
	cert := ca.newServerCertificate(t, []string{"backend.internal"}, nil)
	var receivedHost string
	server, _ := startStandardTLSServer(t, cert, false, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedHost = r.Host
		_, _ = w.Write([]byte("ok"))
	}))

	p := newDiscardProxy(t)
	setConfig(t, p, &proxy.Config{
		Routes: []proxy.Route{{
			Hostname: "app.example.com",
			Backends: []proxy.Backend{{
				Service:    server.URL,
				Weight:     1,
				HostHeader: "backend.internal",
				TLS: &proxy.BackendTLS{
					Hostname:      "backend.internal",
					CACertificate: ca.pem(t),
				},
			}},
		}},
	})

	req := httptest.NewRequest(http.MethodGet, "http://app.example.com/", nil)
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, req)
	g.Expect(rec.Code).To(Equal(http.StatusOK))
	g.Expect(receivedHost).To(Equal("backend.internal"))
}

func TestProxy_StandardTLSGRPCHTTP2(t *testing.T) {
	g := NewWithT(t)

	ca := newProxyTestCA(t)
	cert := ca.newServerCertificate(t, []string{"backend.internal"}, nil)
	protoCh := make(chan int, 1)
	hostCh := make(chan string, 1)
	server, _ := startStandardTLSServer(t, cert, true, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		protoCh <- r.ProtoMajor
		hostCh <- r.Host
		_, _ = w.Write([]byte("grpc-ok"))
	}))

	p := newDiscardProxy(t)
	setConfig(t, p, &proxy.Config{
		Routes: []proxy.Route{{
			Hostname: "grpc.example.com",
			Protocol: proxy.ProtocolGRPC,
			Backends: []proxy.Backend{{
				Service:    server.URL,
				Weight:     1,
				HostHeader: "backend.internal",
				TLS: &proxy.BackendTLS{
					Hostname:      "backend.internal",
					CACertificate: ca.pem(t),
				},
			}},
		}},
	})

	req := httptest.NewRequest(http.MethodPost, "http://grpc.example.com/service/Method", nil)
	req.Header.Set("Content-Type", "application/grpc")
	resp, err := p.RoundTrip(req.WithContext(context.Background()))
	g.Expect(err).NotTo(HaveOccurred())
	defer resp.Body.Close()
	g.Expect(resp.ProtoMajor).To(Equal(2))
	g.Expect(<-protoCh).To(Equal(2))
	g.Expect(<-hostCh).To(Equal("backend.internal"))
}

func TestConfigParse_StandardTLSValidation(t *testing.T) {
	baseBackend := func() *proxy.Backend {
		return &proxy.Backend{
			Service: "https://backend.default.svc.cluster.local:8443",
			Weight:  1,
		}
	}

	t.Run("mutually exclusive with SPIFFE", func(t *testing.T) {
		g := NewWithT(t)
		b := baseBackend()
		b.SPIFFEIDs = []string{"spiffe://example.org/backend"}
		b.TLS = &proxy.BackendTLS{Hostname: "backend.internal"}
		cfg := &proxy.Config{Routes: []proxy.Route{{Hostname: "app.example.com", Backends: []proxy.Backend{*b}}}}
		err := cfg.Parse()
		g.Expect(err).To(HaveOccurred())
		g.Expect(err.Error()).To(ContainSubstring("mutually exclusive"))
	})

	t.Run("empty hostname", func(t *testing.T) {
		g := NewWithT(t)
		b := baseBackend()
		b.TLS = &proxy.BackendTLS{}
		cfg := &proxy.Config{Routes: []proxy.Route{{Hostname: "app.example.com", Backends: []proxy.Backend{*b}}}}
		err := cfg.Parse()
		g.Expect(err).To(HaveOccurred())
		g.Expect(err.Error()).To(ContainSubstring("hostname is required"))
	})

	t.Run("invalid CA certificate", func(t *testing.T) {
		g := NewWithT(t)
		b := baseBackend()
		b.TLS = &proxy.BackendTLS{Hostname: "backend.internal", CACertificate: "not a pem"}
		cfg := &proxy.Config{Routes: []proxy.Route{{Hostname: "app.example.com", Backends: []proxy.Backend{*b}}}}
		err := cfg.Parse()
		g.Expect(err).To(HaveOccurred())
		g.Expect(err.Error()).To(ContainSubstring("invalid CA certificate"))
	})

	t.Run("requires https", func(t *testing.T) {
		g := NewWithT(t)
		b := baseBackend()
		b.Service = "http://backend.default.svc.cluster.local:8080"
		b.TLS = &proxy.BackendTLS{Hostname: "backend.internal"}
		cfg := &proxy.Config{Routes: []proxy.Route{{Hostname: "app.example.com", Backends: []proxy.Backend{*b}}}}
		err := cfg.Parse()
		g.Expect(err).To(HaveOccurred())
		g.Expect(err.Error()).To(ContainSubstring("requires an https"))
	})

	t.Run("invalid subjectAltName type", func(t *testing.T) {
		g := NewWithT(t)
		b := baseBackend()
		b.TLS = &proxy.BackendTLS{
			Hostname:        "backend.internal",
			SubjectAltNames: []proxy.BackendTLSSAN{{Type: "IP", URI: "x"}},
		}
		cfg := &proxy.Config{Routes: []proxy.Route{{Hostname: "app.example.com", Backends: []proxy.Backend{*b}}}}
		err := cfg.Parse()
		g.Expect(err).To(HaveOccurred())
		g.Expect(err.Error()).To(ContainSubstring("subjectAltNames"))
	})
}

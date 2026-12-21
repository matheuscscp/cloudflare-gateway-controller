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
	"crypto/x509/pkix"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"
	"time"

	. "github.com/onsi/gomega"
	"github.com/spiffe/go-spiffe/v2/bundle/x509bundle"
	"github.com/spiffe/go-spiffe/v2/spiffeid"
	"github.com/spiffe/go-spiffe/v2/svid/x509svid"

	"github.com/matheuscscp/cloudflare-gateway-controller/internal/proxy"
)

type testSVIDSource struct {
	svid   *x509svid.SVID
	bundle *x509bundle.Bundle
}

func (s *testSVIDSource) GetX509SVID() (*x509svid.SVID, error) {
	return s.svid, nil
}

func (s *testSVIDSource) GetX509BundleForTrustDomain(td spiffeid.TrustDomain) (*x509bundle.Bundle, error) {
	if td != s.svid.ID.TrustDomain() {
		return nil, fmt.Errorf("unexpected trust domain %q", td)
	}
	return s.bundle, nil
}

type testCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
}

func newProxyTestCA(t *testing.T) *testCA {
	t.Helper()
	g := NewWithT(t)

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	g.Expect(err).NotTo(HaveOccurred())
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "test-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	g.Expect(err).NotTo(HaveOccurred())
	cert, err := x509.ParseCertificate(der)
	g.Expect(err).NotTo(HaveOccurred())
	return &testCA{cert: cert, key: key}
}

func (ca *testCA) newCertificate(t *testing.T, id spiffeid.ID, serial int64) (*x509.Certificate, *ecdsa.PrivateKey) {
	t.Helper()
	g := NewWithT(t)

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	g.Expect(err).NotTo(HaveOccurred())
	uri, err := url.Parse(id.String())
	g.Expect(err).NotTo(HaveOccurred())
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(serial),
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth, x509.ExtKeyUsageServerAuth},
		URIs:         []*url.URL{uri},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, &key.PublicKey, ca.key)
	g.Expect(err).NotTo(HaveOccurred())
	cert, err := x509.ParseCertificate(der)
	g.Expect(err).NotTo(HaveOccurred())
	return cert, key
}

func (ca *testCA) newSource(t *testing.T, id spiffeid.ID, serial int64) (*testSVIDSource, *tls.Certificate) {
	t.Helper()
	g := NewWithT(t)

	cert, key := ca.newCertificate(t, id, serial)
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	g.Expect(err).NotTo(HaveOccurred())
	svid, err := x509svid.ParseRaw(cert.Raw, keyDER)
	g.Expect(err).NotTo(HaveOccurred())
	bundle := x509bundle.FromX509Authorities(id.TrustDomain(), []*x509.Certificate{ca.cert})
	return &testSVIDSource{svid: svid, bundle: bundle}, &tls.Certificate{
		Certificate: [][]byte{cert.Raw},
		PrivateKey:  key,
	}
}

func TestProxy_SPIFFEmTLSSuccess(t *testing.T) {
	g := NewWithT(t)

	ca := newProxyTestCA(t)
	clientID := spiffeid.RequireFromString("spiffe://example.org/tunnel")
	serverID := spiffeid.RequireFromString("spiffe://example.org/backend")
	clientSource, _ := ca.newSource(t, clientID, 10)
	_, serverCert := ca.newSource(t, serverID, 11)

	var sniMu sync.Mutex
	var seenSNI []string
	var peerMu sync.Mutex
	var peerURIs []string
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		peerMu.Lock()
		peerURIs = peerURIs[:0]
		for _, cert := range r.TLS.PeerCertificates {
			for _, uri := range cert.URIs {
				peerURIs = append(peerURIs, uri.String())
			}
		}
		peerMu.Unlock()
		_, _ = w.Write([]byte("ok"))
	})
	server := httptest.NewUnstartedServer(handler)
	server.EnableHTTP2 = false
	server.TLS = &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{*serverCert},
		ClientAuth:   tls.RequireAnyClientCert,
		GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
			sniMu.Lock()
			seenSNI = append(seenSNI, hello.ServerName)
			sniMu.Unlock()
			return nil, nil
		},
	}
	server.StartTLS()
	defer server.Close()

	p := proxy.NewProxy(nil, proxy.WithSPIFFESource(clientSource))
	setConfig(t, p, &proxy.Config{
		Routes: []proxy.Route{{
			Hostname: "app.example.com",
			Backends: []proxy.Backend{{
				Service:   server.URL,
				Weight:    1,
				SPIFFEIDs: []string{serverID.String()},
			}},
		}},
	})

	req := httptest.NewRequest(http.MethodGet, "http://app.example.com/", nil)
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, req)

	g.Expect(rec.Code).To(Equal(http.StatusOK))
	g.Expect(rec.Body.String()).To(Equal("ok"))
	peerMu.Lock()
	g.Expect(peerURIs).To(ContainElement(clientID.String()))
	peerMu.Unlock()
	sniMu.Lock()
	g.Expect(seenSNI).NotTo(BeEmpty())
	for _, sni := range seenSNI {
		g.Expect(sni).To(BeEmpty())
	}
	sniMu.Unlock()
}

func TestProxy_SPIFFEmTLSRejectsWrongID(t *testing.T) {
	g := NewWithT(t)

	ca := newProxyTestCA(t)
	clientID := spiffeid.RequireFromString("spiffe://example.org/tunnel")
	serverID := spiffeid.RequireFromString("spiffe://example.org/backend")
	wrongID := spiffeid.RequireFromString("spiffe://example.org/other")
	clientSource, _ := ca.newSource(t, clientID, 20)
	_, serverCert := ca.newSource(t, serverID, 21)

	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
	server.EnableHTTP2 = false
	server.TLS = &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{*serverCert},
		ClientAuth:   tls.RequireAnyClientCert,
	}
	server.StartTLS()
	defer server.Close()

	p := proxy.NewProxy(nil, proxy.WithSPIFFESource(clientSource))
	setConfig(t, p, &proxy.Config{
		Routes: []proxy.Route{{
			Hostname: "app.example.com",
			Backends: []proxy.Backend{{
				Service:   server.URL,
				Weight:    1,
				SPIFFEIDs: []string{wrongID.String()},
			}},
		}},
	})

	req := httptest.NewRequest(http.MethodGet, "http://app.example.com/", nil)
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, req)
	g.Expect(rec.Code).To(Equal(http.StatusBadGateway))
}

func TestProxy_SPIFFEmTLSRequiresSource(t *testing.T) {
	g := NewWithT(t)

	p := proxy.NewProxy(nil)
	setConfig(t, p, &proxy.Config{
		Routes: []proxy.Route{{
			Hostname: "app.example.com",
			Backends: []proxy.Backend{{
				Service:   "https://backend.default.svc.cluster.local:8443",
				Weight:    1,
				SPIFFEIDs: []string{"spiffe://example.org/backend"},
			}},
		}},
	})
	req := httptest.NewRequest(http.MethodGet, "http://app.example.com/", nil)
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, req)
	g.Expect(rec.Code).To(Equal(http.StatusBadGateway))
}

func TestProxy_SPIFFEmTLSGRPCHTTP2(t *testing.T) {
	g := NewWithT(t)

	ca := newProxyTestCA(t)
	clientID := spiffeid.RequireFromString("spiffe://example.org/tunnel")
	serverID := spiffeid.RequireFromString("spiffe://example.org/backend")
	clientSource, _ := ca.newSource(t, clientID, 30)
	_, serverCert := ca.newSource(t, serverID, 31)

	protoCh := make(chan int, 1)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		protoCh <- r.ProtoMajor
		_, _ = w.Write([]byte("grpc-ok"))
	}))
	server.EnableHTTP2 = true
	server.TLS = &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{*serverCert},
		ClientAuth:   tls.RequireAnyClientCert,
	}
	server.StartTLS()
	defer server.Close()

	p := proxy.NewProxy(nil, proxy.WithSPIFFESource(clientSource))
	setConfig(t, p, &proxy.Config{
		Routes: []proxy.Route{{
			Hostname: "grpc.example.com",
			Protocol: proxy.ProtocolGRPC,
			Backends: []proxy.Backend{{
				Service:   server.URL,
				Weight:    1,
				SPIFFEIDs: []string{serverID.String()},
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
}

func TestConfigParse_InvalidSPIFFEID(t *testing.T) {
	g := NewWithT(t)

	cfg := &proxy.Config{
		Routes: []proxy.Route{{
			Hostname: "app.example.com",
			Backends: []proxy.Backend{{
				Service:   "https://backend.default.svc.cluster.local:8443",
				Weight:    1,
				SPIFFEIDs: []string{"not-a-spiffe-id"},
			}},
		}},
	}
	err := cfg.Parse()
	g.Expect(err).To(HaveOccurred())
	g.Expect(err.Error()).To(ContainSubstring("invalid SPIFFE peer"))
}

func TestConfigParse_SPIFFEPeerFormats(t *testing.T) {
	ids := []string{
		"spiffe://example.org/backends/backend",
		"spiffe://example.org/backends/",
		"spiffe://example.org",
		"spiffe://self",
		"spiffe://self/backends/",
		"spiffe://self/backends/backend",
	}
	for _, id := range ids {
		t.Run(id, func(t *testing.T) {
			g := NewWithT(t)
			cfg := &proxy.Config{
				Routes: []proxy.Route{{
					Hostname: "app.example.com",
					Backends: []proxy.Backend{{
						Service:   "https://backend.default.svc.cluster.local:8443",
						Weight:    1,
						SPIFFEIDs: []string{id},
					}},
				}},
			}
			g.Expect(cfg.Parse()).To(Succeed())
		})
	}
}

func TestConfigParse_SPIFFEIDRequiresHTTPS(t *testing.T) {
	g := NewWithT(t)

	cfg := &proxy.Config{
		Routes: []proxy.Route{{
			Hostname: "app.example.com",
			Backends: []proxy.Backend{{
				Service:   "http://backend.default.svc.cluster.local:8080",
				Weight:    1,
				SPIFFEIDs: []string{"spiffe://example.org/backend"},
			}},
		}},
	}
	err := cfg.Parse()
	g.Expect(err).To(HaveOccurred())
	g.Expect(err.Error()).To(ContainSubstring("requires an https"))
}

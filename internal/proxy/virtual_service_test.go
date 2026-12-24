// Copyright 2026 Matheus Pimenta.
// SPDX-License-Identifier: AGPL-3.0

package proxy_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	. "github.com/onsi/gomega"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	apiv1 "github.com/matheuscscp/cloudflare-gateway-controller/api/v1"
	"github.com/matheuscscp/cloudflare-gateway-controller/internal/proxy"
)

func TestProxy_VirtualServiceKubernetesOIDCDiscovery(t *testing.T) {
	g := NewWithT(t)

	apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case proxy.PathKubernetesOIDCConfiguration:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"issuer":"https://oidc.example.com"}`))
		case proxy.PathKubernetesOIDCJWKS:
			w.Header().Set("Content-Type", "application/jwk-set+json")
			_, _ = w.Write([]byte(`{"keys":[]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(apiServer.Close)

	clientset, err := kubernetes.NewForConfig(&rest.Config{Host: apiServer.URL})
	g.Expect(err).NotTo(HaveOccurred())

	p := proxy.NewProxy(nil, proxy.WithKubernetesClient(clientset))
	setConfig(t, p, &proxy.Config{
		Routes: []proxy.Route{
			{
				Hostname:       "oidc.example.com",
				PathPrefix:     proxy.PathKubernetesOIDCConfiguration,
				PathType:       proxy.PathMatchTypeExact,
				VirtualService: apiv1.VirtualServiceKubernetesOIDCDiscovery,
			},
			{
				Hostname:       "oidc.example.com",
				PathPrefix:     proxy.PathKubernetesOIDCJWKS,
				PathType:       proxy.PathMatchTypeExact,
				VirtualService: apiv1.VirtualServiceKubernetesOIDCDiscovery,
			},
		},
	})

	tests := []struct {
		name        string
		method      string
		path        string
		status      int
		body        string
		contentType string
	}{
		{
			name:        "discovery configuration",
			method:      http.MethodGet,
			path:        proxy.PathKubernetesOIDCConfiguration,
			status:      http.StatusOK,
			body:        `{"issuer":"https://oidc.example.com"}`,
			contentType: "application/json",
		},
		{
			name:        "discovery jwks",
			method:      http.MethodGet,
			path:        proxy.PathKubernetesOIDCJWKS,
			status:      http.StatusOK,
			body:        `{"keys":[]}`,
			contentType: "application/jwk-set+json",
		},
		{
			name:   "method not allowed",
			method: http.MethodPost,
			path:   proxy.PathKubernetesOIDCConfiguration,
			status: http.StatusMethodNotAllowed,
		},
		{
			name:   "unmatched path",
			method: http.MethodGet,
			path:   "/other",
			status: http.StatusNotFound,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			req := httptest.NewRequest(tt.method, "http://oidc.example.com"+tt.path, nil)
			rec := httptest.NewRecorder()
			p.ServeHTTP(rec, req)
			g.Expect(rec.Code).To(Equal(tt.status))
			if tt.status == http.StatusOK {
				g.Expect(rec.Header().Get("Cache-Control")).To(Equal("no-store"))
			}
			if tt.body != "" {
				g.Expect(rec.Body.String()).To(Equal(tt.body))
				g.Expect(rec.Header().Get("Content-Type")).To(Equal(tt.contentType))
			}
		})
	}
}

func TestProxy_VirtualServiceRequiresKubernetesClient(t *testing.T) {
	g := NewWithT(t)

	p := proxy.NewProxy(nil)
	setConfig(t, p, &proxy.Config{
		Routes: []proxy.Route{{
			Hostname:       "oidc.example.com",
			PathPrefix:     proxy.PathKubernetesOIDCConfiguration,
			PathType:       proxy.PathMatchTypeExact,
			VirtualService: apiv1.VirtualServiceKubernetesOIDCDiscovery,
		}},
	})
	req := httptest.NewRequest(http.MethodGet, "http://oidc.example.com"+proxy.PathKubernetesOIDCConfiguration, nil)
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, req)
	g.Expect(rec.Code).To(Equal(http.StatusServiceUnavailable))
}

func TestProxy_VirtualServiceRoundTripUnsupported(t *testing.T) {
	g := NewWithT(t)

	clientset, err := kubernetes.NewForConfig(&rest.Config{Host: "http://127.0.0.1:1"})
	g.Expect(err).NotTo(HaveOccurred())
	p := proxy.NewProxy(nil, proxy.WithKubernetesClient(clientset))
	setConfig(t, p, &proxy.Config{
		Routes: []proxy.Route{{
			Hostname:       "oidc.example.com",
			PathPrefix:     proxy.PathKubernetesOIDCConfiguration,
			PathType:       proxy.PathMatchTypeExact,
			VirtualService: apiv1.VirtualServiceKubernetesOIDCDiscovery,
		}},
	})
	req := httptest.NewRequest(http.MethodGet, "http://oidc.example.com"+proxy.PathKubernetesOIDCConfiguration, nil)
	resp, err := p.RoundTrip(req)
	g.Expect(err).To(HaveOccurred())
	g.Expect(resp).To(BeNil())
	g.Expect(err.Error()).To(ContainSubstring("does not support streaming or gRPC"))
}

// Copyright 2026 Matheus Pimenta.
// SPDX-License-Identifier: AGPL-3.0

package proxy_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	. "github.com/onsi/gomega"

	apiv1 "github.com/matheuscscp/cloudflare-gateway-controller/api/v1"
	"github.com/matheuscscp/cloudflare-gateway-controller/internal/proxy"
)

func newNamedBackend(t *testing.T, body string) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(server.Close)
	return server
}

func newNamedH2CBackend(t *testing.T, body string) *httptest.Server {
	t.Helper()
	handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(body))
	})
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	protocols.SetUnencryptedHTTP2(true)
	server := httptest.NewUnstartedServer(handler)
	server.Config.Protocols = protocols
	server.Start()
	t.Cleanup(server.Close)
	return server
}

func TestProxy_PathMatchSemantics(t *testing.T) {
	g := NewWithT(t)

	prefixBackend := newNamedBackend(t, "prefix")
	exactBackend := newNamedBackend(t, "exact")
	p := newDiscardProxy(t)
	setConfig(t, p, &proxy.Config{
		Routes: []proxy.Route{
			{
				Hostname:   "app.example.com",
				PathPrefix: "/api",
				PathType:   proxy.PathMatchTypePrefix,
				Backends:   []proxy.Backend{{Service: prefixBackend.URL, Weight: 1}},
			},
			{
				Hostname:   "app.example.com",
				PathPrefix: "/api",
				PathType:   proxy.PathMatchTypeExact,
				Backends:   []proxy.Backend{{Service: exactBackend.URL, Weight: 1}},
			},
		},
	})

	tests := []struct {
		path   string
		status int
		body   string
	}{
		{path: "/api", status: http.StatusOK, body: "exact"},
		{path: "/api/", status: http.StatusOK, body: "prefix"},
		{path: "/api/v1", status: http.StatusOK, body: "prefix"},
		{path: "/apix", status: http.StatusNotFound},
		{path: "/", status: http.StatusNotFound},
	}
	for _, tt := range tests {
		req := httptest.NewRequest(http.MethodGet, "http://app.example.com"+tt.path, nil)
		rec := httptest.NewRecorder()
		p.ServeHTTP(rec, req)
		g.Expect(rec.Code).To(Equal(tt.status), tt.path)
		if tt.body != "" {
			g.Expect(rec.Body.String()).To(Equal(tt.body), tt.path)
		}
	}
}

func TestProxy_HeaderQueryMethodMatching(t *testing.T) {
	headerBackend := newNamedBackend(t, "header")
	queryBackend := newNamedBackend(t, "query")
	methodBackend := newNamedBackend(t, "method")
	genericBackend := newNamedBackend(t, "generic")
	p := newDiscardProxy(t)
	setConfig(t, p, &proxy.Config{
		Routes: []proxy.Route{
			{
				Hostname: "app.example.com",
				Headers:  []proxy.HeaderMatch{{Name: "X-Test", Value: "true"}},
				Backends: []proxy.Backend{{Service: headerBackend.URL, Weight: 1}},
			},
			{
				Hostname:    "app.example.com",
				QueryParams: []proxy.QueryParamMatch{{Name: "key", Value: "val"}},
				Backends:    []proxy.Backend{{Service: queryBackend.URL, Weight: 1}},
			},
			{
				Hostname: "app.example.com",
				Method:   http.MethodPost,
				Backends: []proxy.Backend{{Service: methodBackend.URL, Weight: 1}},
			},
			{
				Hostname: "app.example.com",
				Backends: []proxy.Backend{{Service: genericBackend.URL, Weight: 1}},
			},
		},
	})

	tests := []struct {
		name   string
		method string
		url    string
		header map[string]string
		body   string
	}{
		{name: "header match", method: http.MethodGet, url: "http://app.example.com/", header: map[string]string{"X-Test": "true"}, body: "header"},
		{name: "query match", method: http.MethodGet, url: "http://app.example.com/?key=val", body: "query"},
		{name: "method match beats generic", method: http.MethodPost, url: "http://app.example.com/", body: "method"},
		{name: "method beats header", method: http.MethodPost, url: "http://app.example.com/", header: map[string]string{"X-Test": "true"}, body: "method"},
		{name: "generic fallback", method: http.MethodGet, url: "http://app.example.com/", header: map[string]string{"X-Test": "false"}, body: "generic"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			req := httptest.NewRequest(tt.method, tt.url, nil)
			for k, v := range tt.header {
				req.Header.Set(k, v)
			}
			rec := httptest.NewRecorder()
			p.ServeHTTP(rec, req)
			g.Expect(rec.Code).To(Equal(http.StatusOK))
			g.Expect(rec.Body.String()).To(Equal(tt.body))
		})
	}
}

func TestProxy_RegularExpressionMatching(t *testing.T) {
	pathBackend := newNamedBackend(t, "path-regex")
	headerBackend := newNamedBackend(t, "header-regex")
	queryBackend := newNamedBackend(t, "query-regex")
	p := newDiscardProxy(t)
	setConfig(t, p, &proxy.Config{
		Routes: []proxy.Route{
			{
				Hostname:   "regex.example.com",
				PathPrefix: `^/items/[0-9]+$`,
				PathType:   proxy.PathMatchTypeRegularExpression,
				Backends:   []proxy.Backend{{Service: pathBackend.URL, Weight: 1}},
			},
			{
				Hostname:   "regex.example.com",
				PathPrefix: "/headers",
				Headers:    []proxy.HeaderMatch{{Type: proxy.MatchTypeRegularExpression, Name: "X-Version", Value: `^v[0-9]+$`}},
				Backends:   []proxy.Backend{{Service: headerBackend.URL, Weight: 1}},
			},
			{
				Hostname:    "regex.example.com",
				PathPrefix:  "/query",
				QueryParams: []proxy.QueryParamMatch{{Type: proxy.MatchTypeRegularExpression, Name: "key", Value: `^[a-z]+[0-9]+$`}},
				Backends:    []proxy.Backend{{Service: queryBackend.URL, Weight: 1}},
			},
		},
	})

	tests := []struct {
		name   string
		path   string
		header map[string]string
		status int
		body   string
	}{
		{name: "path regex match", path: "/items/42", status: http.StatusOK, body: "path-regex"},
		{name: "path regex mismatch", path: "/items/abc", status: http.StatusNotFound},
		{name: "header regex match", path: "/headers", header: map[string]string{"x-version": "v123"}, status: http.StatusOK, body: "header-regex"},
		{name: "header regex mismatch", path: "/headers", header: map[string]string{"x-version": "V123"}, status: http.StatusNotFound},
		{name: "query regex match", path: "/query?key=abc42", status: http.StatusOK, body: "query-regex"},
		{name: "query regex mismatch", path: "/query?key=ABC42", status: http.StatusNotFound},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			req := httptest.NewRequest(http.MethodGet, "http://regex.example.com"+tt.path, nil)
			for k, v := range tt.header {
				req.Header.Set(k, v)
			}
			rec := httptest.NewRecorder()
			p.ServeHTTP(rec, req)
			g.Expect(rec.Code).To(Equal(tt.status))
			if tt.body != "" {
				g.Expect(rec.Body.String()).To(Equal(tt.body))
			}
		})
	}
}

func TestProxy_GRPCMethodAndHeaderMatching(t *testing.T) {
	g := NewWithT(t)

	methodBackend := newNamedH2CBackend(t, "service-method")
	serviceBackend := newNamedH2CBackend(t, "service-only")
	headerBackend := newNamedH2CBackend(t, "header")
	regexBackend := newNamedH2CBackend(t, "regex")
	p := newDiscardProxy(t)
	setConfig(t, p, &proxy.Config{
		Routes: []proxy.Route{
			{
				Hostname:   "grpc.example.com",
				Protocol:   proxy.ProtocolGRPC,
				GRPCMethod: &proxy.GRPCMethodMatch{Service: "pkg.Service", Method: "MethodA"},
				Backends:   []proxy.Backend{{Service: methodBackend.URL, Weight: 1}},
			},
			{
				Hostname:   "grpc.example.com",
				Protocol:   proxy.ProtocolGRPC,
				GRPCMethod: &proxy.GRPCMethodMatch{Service: "pkg.Service"},
				Backends:   []proxy.Backend{{Service: serviceBackend.URL, Weight: 1}},
			},
			{
				Hostname: "grpc.example.com",
				Protocol: proxy.ProtocolGRPC,
				Headers:  []proxy.HeaderMatch{{Name: "x-test", Value: "v"}},
				Backends: []proxy.Backend{{Service: headerBackend.URL, Weight: 1}},
			},
			{
				Hostname: "grpc-regex.example.com",
				Protocol: proxy.ProtocolGRPC,
				GRPCMethod: &proxy.GRPCMethodMatch{
					Type:    proxy.MatchTypeRegularExpression,
					Service: `^pkg\.Reg[0-9]+$`,
					Method:  `^M.*$`,
				},
				Headers:  []proxy.HeaderMatch{{Type: proxy.MatchTypeRegularExpression, Name: "x-version", Value: `^v[0-9]+$`}},
				Backends: []proxy.Backend{{Service: regexBackend.URL, Weight: 1}},
			},
		},
	})

	makeReq := func(path string, header bool) *http.Request {
		req := httptest.NewRequest(http.MethodPost, "http://grpc.example.com"+path, nil)
		req = req.WithContext(context.Background())
		req.Header.Set("Content-Type", "application/grpc")
		if header {
			req.Header.Set("X-Test", "v")
		}
		return req
	}
	roundTrip := func(path string, header bool) (string, error) {
		resp, err := p.RoundTrip(makeReq(path, header))
		if err != nil {
			return "", err
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		return string(body), err
	}

	body, err := roundTrip("/pkg.Service/MethodA", false)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(body).To(Equal("service-method"))

	body, err = roundTrip("/pkg.Service/OtherMethod", false)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(body).To(Equal("service-only"))

	body, err = roundTrip("/other.Service/Method", true)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(body).To(Equal("header"))

	_, err = roundTrip("/other.Service/Method", false)
	g.Expect(err).To(HaveOccurred())
	g.Expect(err.Error()).To(ContainSubstring("no matching route"))

	regexReq := func(path, version string) (*http.Response, error) {
		req := httptest.NewRequest(http.MethodPost, "http://grpc-regex.example.com"+path, nil)
		req.Header.Set("Content-Type", "application/grpc")
		req.Header.Set("x-version", version)
		return p.RoundTrip(req)
	}
	resp, err := regexReq("/pkg.Reg42/MethodB", "v123")
	g.Expect(err).NotTo(HaveOccurred())
	defer resp.Body.Close()
	bodyBytes, err := io.ReadAll(resp.Body)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(string(bodyBytes)).To(Equal("regex"))

	_, err = regexReq("/pkg.Reg42/MethodB", "bad")
	g.Expect(err).To(HaveOccurred())
	_, err = regexReq("/pkg.RegX/MethodB", "v123")
	g.Expect(err).To(HaveOccurred())
}

func TestConfigParse_MatchValidation(t *testing.T) {
	tests := []struct {
		name  string
		route proxy.Route
	}{
		{
			name: "invalid regex path",
			route: proxy.Route{
				Hostname:   "app.example.com",
				PathPrefix: "[",
				PathType:   proxy.PathMatchTypeRegularExpression,
			},
		},
		{
			name: "invalid header regex",
			route: proxy.Route{
				Hostname: "app.example.com",
				Headers:  []proxy.HeaderMatch{{Type: proxy.MatchTypeRegularExpression, Name: "X-Test", Value: "("}},
			},
		},
		{
			name: "invalid query regex",
			route: proxy.Route{
				Hostname:    "app.example.com",
				QueryParams: []proxy.QueryParamMatch{{Type: proxy.MatchTypeRegularExpression, Name: "key", Value: "("}},
			},
		},
		{
			name: "invalid grpc method regex",
			route: proxy.Route{
				Hostname: "app.example.com",
				Protocol: proxy.ProtocolGRPC,
				GRPCMethod: &proxy.GRPCMethodMatch{
					Type:    proxy.MatchTypeRegularExpression,
					Service: "(",
				},
			},
		},
		{
			name: "path without leading slash",
			route: proxy.Route{
				Hostname:   "app.example.com",
				PathPrefix: "api",
			},
		},
		{
			name: "empty header name",
			route: proxy.Route{
				Hostname: "app.example.com",
				Headers:  []proxy.HeaderMatch{{Name: "", Value: "v"}},
			},
		},
		{
			name: "empty query value",
			route: proxy.Route{
				Hostname:    "app.example.com",
				QueryParams: []proxy.QueryParamMatch{{Name: "key", Value: ""}},
			},
		},
		{
			name: "grpc method on http route",
			route: proxy.Route{
				Hostname:   "app.example.com",
				GRPCMethod: &proxy.GRPCMethodMatch{Service: "pkg.Service"},
			},
		},
		{
			name: "virtual service wrong path",
			route: proxy.Route{
				Hostname:       "app.example.com",
				PathPrefix:     "/other",
				PathType:       proxy.PathMatchTypeExact,
				VirtualService: apiv1.VirtualServiceKubernetesOIDCDiscovery,
			},
		},
		{
			name: "virtual service with backends",
			route: proxy.Route{
				Hostname:       "app.example.com",
				PathPrefix:     proxy.PathKubernetesOIDCConfiguration,
				PathType:       proxy.PathMatchTypeExact,
				VirtualService: apiv1.VirtualServiceKubernetesOIDCDiscovery,
				Backends:       []proxy.Backend{{Service: "http://backend:8080", Weight: 1}},
			},
		},
		{
			name: "virtual service with method match",
			route: proxy.Route{
				Hostname:       "app.example.com",
				PathPrefix:     proxy.PathKubernetesOIDCConfiguration,
				PathType:       proxy.PathMatchTypeExact,
				VirtualService: apiv1.VirtualServiceKubernetesOIDCDiscovery,
				Method:         http.MethodGet,
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			cfg := &proxy.Config{Routes: []proxy.Route{tt.route}}
			g.Expect(cfg.Parse()).NotTo(Succeed())
		})
	}
}

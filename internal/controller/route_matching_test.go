// Copyright 2026 Matheus Pimenta.
// SPDX-License-Identifier: AGPL-3.0

package controller_test

import (
	"testing"
	"time"

	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/matheuscscp/cloudflare-gateway-controller/internal/conditions"
	"github.com/matheuscscp/cloudflare-gateway-controller/internal/proxy"
)

func TestGatewayReconciler_HTTPRouteMatchFeatures(t *testing.T) {
	g := NewWithT(t)

	ns := createTestNamespace(g)
	t.Cleanup(func() { _ = testClient.Delete(testCtx, ns) })

	createTestSecret(g, ns.Name)
	gc := createTestGatewayClass(g, "test-gw-class-match-features", ns.Name)
	t.Cleanup(func() {
		var latest gatewayv1.GatewayClass
		if err := testClient.Get(testCtx, client.ObjectKeyFromObject(gc), &latest); err == nil {
			_ = testClient.Delete(testCtx, &latest)
		}
	})
	waitForGatewayClassReady(g, gc)

	gw := createTestGateway(g, "test-gw-match-features", ns.Name, gc.Name)
	t.Cleanup(func() {
		var latest gatewayv1.Gateway
		if err := testClient.Get(testCtx, client.ObjectKeyFromObject(gw), &latest); err == nil {
			_ = testClient.Delete(testCtx, &latest)
		}
	})
	waitForGatewayProgrammed(g, gw)

	exactMatch := gatewayv1.PathMatchExact
	prefixMatch := gatewayv1.PathMatchPathPrefix
	regexMatch := gatewayv1.PathMatchRegularExpression
	regexHeader := gatewayv1.HeaderMatchRegularExpression
	regexQuery := gatewayv1.QueryParamMatchRegularExpression
	method := gatewayv1.HTTPMethodGet
	path1 := "/.well-known/openid-configuration"
	path2 := "/openid/v1/jwks"
	path3 := "/api"
	path4 := `^/regex/[0-9]+$`
	route := &gatewayv1.HTTPRoute{
		ObjectMeta: metav1.ObjectMeta{Name: "test-route-match-features", Namespace: ns.Name},
		Spec: gatewayv1.HTTPRouteSpec{
			CommonRouteSpec: gatewayv1.CommonRouteSpec{ParentRefs: []gatewayv1.ParentReference{{
				Name: gatewayv1.ObjectName(gw.Name),
			}}},
			Hostnames: []gatewayv1.Hostname{"match.example.com"},
			Rules: []gatewayv1.HTTPRouteRule{
				{
					Matches: []gatewayv1.HTTPRouteMatch{
						{Path: &gatewayv1.HTTPPathMatch{Type: &exactMatch, Value: &path1}},
						{Path: &gatewayv1.HTTPPathMatch{Type: &exactMatch, Value: &path2}},
					},
					BackendRefs: []gatewayv1.HTTPBackendRef{{
						BackendRef: gatewayv1.BackendRef{BackendObjectReference: gatewayv1.BackendObjectReference{
							Name: "exact-svc", Port: new(gatewayv1.PortNumber(8080)),
						}},
					}},
				},
				{
					Matches: []gatewayv1.HTTPRouteMatch{{
						Path:        &gatewayv1.HTTPPathMatch{Type: &prefixMatch, Value: &path3},
						Headers:     []gatewayv1.HTTPHeaderMatch{{Name: "X-Test", Value: "true"}},
						QueryParams: []gatewayv1.HTTPQueryParamMatch{{Name: "key", Value: "val"}},
						Method:      &method,
					}},
					BackendRefs: []gatewayv1.HTTPBackendRef{{
						BackendRef: gatewayv1.BackendRef{BackendObjectReference: gatewayv1.BackendObjectReference{
							Name: "filtered-svc", Port: new(gatewayv1.PortNumber(8080)),
						}},
					}},
				},
				{
					Matches: []gatewayv1.HTTPRouteMatch{{
						Path:        &gatewayv1.HTTPPathMatch{Type: &regexMatch, Value: &path4},
						Headers:     []gatewayv1.HTTPHeaderMatch{{Type: &regexHeader, Name: "X-Regex", Value: `^v[0-9]+$`}},
						QueryParams: []gatewayv1.HTTPQueryParamMatch{{Type: &regexQuery, Name: "q", Value: `^[a-z]+$`}},
					}},
					BackendRefs: []gatewayv1.HTTPBackendRef{{
						BackendRef: gatewayv1.BackendRef{BackendObjectReference: gatewayv1.BackendObjectReference{
							Name: "regex-svc", Port: new(gatewayv1.PortNumber(8080)),
						}},
					}},
				},
			},
		},
	}
	g.Expect(testClient.Create(testCtx, route)).To(Succeed())
	t.Cleanup(func() {
		var latest gatewayv1.HTTPRoute
		if err := testClient.Get(testCtx, client.ObjectKeyFromObject(route), &latest); err == nil {
			_ = testClient.Delete(testCtx, &latest)
		}
	})

	routeKey := client.ObjectKeyFromObject(route)
	g.Eventually(func(g Gomega) {
		var result gatewayv1.HTTPRoute
		g.Expect(testClient.Get(testCtx, routeKey, &result)).To(Succeed())
		g.Expect(result.Status.Parents).To(HaveLen(1))
		accepted := conditions.Find(result.Status.Parents[0].Conditions, string(gatewayv1.RouteConditionAccepted))
		g.Expect(accepted).NotTo(BeNil())
		g.Expect(accepted.Status).To(Equal(metav1.ConditionTrue))
	}).WithTimeout(10 * time.Second).WithPolling(100 * time.Millisecond).Should(Succeed())

	expectedExact := "http://exact-svc." + ns.Name + ".svc.cluster.local:8080"
	expectedFiltered := "http://filtered-svc." + ns.Name + ".svc.cluster.local:8080"
	expectedRegex := "http://regex-svc." + ns.Name + ".svc.cluster.local:8080"
	g.Eventually(func(g Gomega) {
		cfg := getRouteConfig(g, gw)
		g.Expect(cfg.Parse()).To(Succeed())
		g.Expect(cfg.Routes).To(HaveLen(4))
		byPath := make(map[string]proxy.Route, len(cfg.Routes))
		for _, r := range cfg.Routes {
			byPath[r.PathPrefix] = r
		}
		for _, path := range []string{path1, path2} {
			r := byPath[path]
			g.Expect(r.PathType).To(Equal(proxy.PathMatchTypeExact))
			g.Expect(r.Backends).To(HaveLen(1))
			g.Expect(r.Backends[0].Service).To(Equal(expectedExact))
			g.Expect(r.Headers).To(BeEmpty())
			g.Expect(r.QueryParams).To(BeEmpty())
			g.Expect(r.Method).To(BeEmpty())
		}
		r := byPath[path3]
		g.Expect(r.PathType).To(Equal(proxy.PathMatchTypePrefix))
		g.Expect(r.Backends).To(HaveLen(1))
		g.Expect(r.Backends[0].Service).To(Equal(expectedFiltered))
		g.Expect(r.Headers).To(ConsistOf(proxy.HeaderMatch{Type: proxy.MatchTypeExact, Name: "X-Test", Value: "true"}))
		g.Expect(r.QueryParams).To(ConsistOf(proxy.QueryParamMatch{Type: proxy.MatchTypeExact, Name: "key", Value: "val"}))
		g.Expect(r.Method).To(Equal("GET"))
		regexRoute := byPath[path4]
		g.Expect(regexRoute.PathType).To(Equal(proxy.PathMatchTypeRegularExpression))
		g.Expect(regexRoute.Backends).To(HaveLen(1))
		g.Expect(regexRoute.Backends[0].Service).To(Equal(expectedRegex))
		g.Expect(regexRoute.Headers).To(HaveLen(1))
		g.Expect(regexRoute.Headers[0].Type).To(Equal(proxy.MatchTypeRegularExpression))
		g.Expect(regexRoute.Headers[0].Name).To(Equal("X-Regex"))
		g.Expect(regexRoute.Headers[0].Value).To(Equal(`^v[0-9]+$`))
		g.Expect(regexRoute.QueryParams).To(HaveLen(1))
		g.Expect(regexRoute.QueryParams[0].Type).To(Equal(proxy.MatchTypeRegularExpression))
		g.Expect(regexRoute.QueryParams[0].Name).To(Equal("q"))
		g.Expect(regexRoute.QueryParams[0].Value).To(Equal(`^[a-z]+$`))
	}).WithTimeout(10 * time.Second).WithPolling(100 * time.Millisecond).Should(Succeed())

	// Invalid regular expressions are rejected with UnsupportedValue.
	invalidPattern := "["
	invalidRoute := &gatewayv1.HTTPRoute{
		ObjectMeta: metav1.ObjectMeta{Name: "test-route-invalid-regex", Namespace: ns.Name},
		Spec: gatewayv1.HTTPRouteSpec{
			CommonRouteSpec: gatewayv1.CommonRouteSpec{ParentRefs: []gatewayv1.ParentReference{{
				Name: gatewayv1.ObjectName(gw.Name),
			}}},
			Hostnames: []gatewayv1.Hostname{"invalid-regex.example.com"},
			Rules: []gatewayv1.HTTPRouteRule{{
				Matches: []gatewayv1.HTTPRouteMatch{{
					Path: &gatewayv1.HTTPPathMatch{Type: &regexMatch, Value: &invalidPattern},
				}},
				BackendRefs: []gatewayv1.HTTPBackendRef{{
					BackendRef: gatewayv1.BackendRef{BackendObjectReference: gatewayv1.BackendObjectReference{
						Name: "regex-svc", Port: new(gatewayv1.PortNumber(8080)),
					}},
				}},
			}},
		},
	}
	g.Expect(testClient.Create(testCtx, invalidRoute)).To(Succeed())
	t.Cleanup(func() {
		var latest gatewayv1.HTTPRoute
		if err := testClient.Get(testCtx, client.ObjectKeyFromObject(invalidRoute), &latest); err == nil {
			_ = testClient.Delete(testCtx, &latest)
		}
	})
	invalidKey := client.ObjectKeyFromObject(invalidRoute)
	g.Eventually(func(g Gomega) {
		var result gatewayv1.HTTPRoute
		g.Expect(testClient.Get(testCtx, invalidKey, &result)).To(Succeed())
		g.Expect(result.Status.Parents).To(HaveLen(1))
		accepted := conditions.Find(result.Status.Parents[0].Conditions, string(gatewayv1.RouteConditionAccepted))
		g.Expect(accepted).NotTo(BeNil())
		g.Expect(accepted.Status).To(Equal(metav1.ConditionFalse))
		g.Expect(accepted.Reason).To(Equal(string(gatewayv1.RouteReasonUnsupportedValue)))
		g.Expect(accepted.Message).To(ContainSubstring("is not a valid regular expression"))
	}).WithTimeout(10 * time.Second).WithPolling(100 * time.Millisecond).Should(Succeed())
}

func TestGatewayReconciler_GRPCRouteMatchFeatures(t *testing.T) {
	g := NewWithT(t)

	ns := createTestNamespace(g)
	t.Cleanup(func() { _ = testClient.Delete(testCtx, ns) })

	createTestSecret(g, ns.Name)
	gc := createTestGatewayClass(g, "test-gw-class-grpc-match-features", ns.Name)
	t.Cleanup(func() {
		var latest gatewayv1.GatewayClass
		if err := testClient.Get(testCtx, client.ObjectKeyFromObject(gc), &latest); err == nil {
			_ = testClient.Delete(testCtx, &latest)
		}
	})
	waitForGatewayClassReady(g, gc)

	gw := createTestGateway(g, "test-gw-grpc-match-features", ns.Name, gc.Name)
	t.Cleanup(func() {
		var latest gatewayv1.Gateway
		if err := testClient.Get(testCtx, client.ObjectKeyFromObject(gw), &latest); err == nil {
			_ = testClient.Delete(testCtx, &latest)
		}
	})
	waitForGatewayProgrammed(g, gw)

	exactMethod := gatewayv1.GRPCMethodMatchExact
	regexMethod := gatewayv1.GRPCMethodMatchRegularExpression
	regexHeader := gatewayv1.GRPCHeaderMatchRegularExpression
	service := "mypkg.Service"
	method := "MethodA"
	servicePattern := `^mypkg\.Regex[0-9]+$`
	methodPattern := `^Method[A-Z]$`
	route := &gatewayv1.GRPCRoute{
		ObjectMeta: metav1.ObjectMeta{Name: "test-grpc-match-features", Namespace: ns.Name},
		Spec: gatewayv1.GRPCRouteSpec{
			CommonRouteSpec: gatewayv1.CommonRouteSpec{ParentRefs: []gatewayv1.ParentReference{{
				Name: gatewayv1.ObjectName(gw.Name),
			}}},
			Hostnames: []gatewayv1.Hostname{"grpc-match.example.com"},
			Rules: []gatewayv1.GRPCRouteRule{{
				Matches: []gatewayv1.GRPCRouteMatch{
					{
						Method: &gatewayv1.GRPCMethodMatch{
							Type:    &exactMethod,
							Service: &service,
							Method:  &method,
						},
					},
					{
						Method:  &gatewayv1.GRPCMethodMatch{Type: &exactMethod, Service: &service},
						Headers: []gatewayv1.GRPCHeaderMatch{{Name: "x-custom", Value: "v"}},
					},
					{
						Method: &gatewayv1.GRPCMethodMatch{
							Type:    &regexMethod,
							Service: &servicePattern,
							Method:  &methodPattern,
						},
						Headers: []gatewayv1.GRPCHeaderMatch{{Type: &regexHeader, Name: "x-ver", Value: `^v[0-9]+$`}},
					},
				},
				BackendRefs: []gatewayv1.GRPCBackendRef{{
					BackendRef: gatewayv1.BackendRef{BackendObjectReference: gatewayv1.BackendObjectReference{
						Name: "grpc-svc", Port: new(gatewayv1.PortNumber(9090)),
					}},
				}},
			}},
		},
	}
	g.Expect(testClient.Create(testCtx, route)).To(Succeed())
	t.Cleanup(func() {
		var latest gatewayv1.GRPCRoute
		if err := testClient.Get(testCtx, client.ObjectKeyFromObject(route), &latest); err == nil {
			_ = testClient.Delete(testCtx, &latest)
		}
	})

	routeKey := client.ObjectKeyFromObject(route)
	g.Eventually(func(g Gomega) {
		var result gatewayv1.GRPCRoute
		g.Expect(testClient.Get(testCtx, routeKey, &result)).To(Succeed())
		g.Expect(result.Status.Parents).To(HaveLen(1))
		accepted := conditions.Find(result.Status.Parents[0].Conditions, string(gatewayv1.RouteConditionAccepted))
		g.Expect(accepted).NotTo(BeNil())
		g.Expect(accepted.Status).To(Equal(metav1.ConditionTrue))
	}).WithTimeout(10 * time.Second).WithPolling(100 * time.Millisecond).Should(Succeed())

	expectedService := "http://grpc-svc." + ns.Name + ".svc.cluster.local:9090"
	g.Eventually(func(g Gomega) {
		cfg := getRouteConfig(g, gw)
		g.Expect(cfg.Parse()).To(Succeed())
		g.Expect(cfg.Routes).To(HaveLen(3))
		var withMethod, withHeader, withRegex *proxy.Route
		for i := range cfg.Routes {
			r := &cfg.Routes[i]
			g.Expect(r.Protocol).To(Equal(proxy.ProtocolGRPC))
			g.Expect(r.Backends).To(HaveLen(1))
			g.Expect(r.Backends[0].Service).To(Equal(expectedService))
			switch {
			case r.GRPCMethod != nil && r.GRPCMethod.Type == proxy.MatchTypeRegularExpression:
				withRegex = r
			case r.GRPCMethod != nil && r.GRPCMethod.Method != "":
				withMethod = r
			default:
				withHeader = r
			}
		}
		g.Expect(withMethod).NotTo(BeNil())
		g.Expect(withMethod.GRPCMethod).NotTo(BeNil())
		g.Expect(withMethod.GRPCMethod.Type).To(Equal(proxy.MatchTypeExact))
		g.Expect(withMethod.GRPCMethod.Service).To(Equal(service))
		g.Expect(withMethod.GRPCMethod.Method).To(Equal(method))
		g.Expect(withHeader).NotTo(BeNil())
		g.Expect(withHeader.GRPCMethod).NotTo(BeNil())
		g.Expect(withHeader.GRPCMethod.Type).To(Equal(proxy.MatchTypeExact))
		g.Expect(withHeader.GRPCMethod.Service).To(Equal(service))
		g.Expect(withHeader.Headers).To(HaveLen(1))
		g.Expect(withHeader.Headers[0].Name).To(Equal("x-custom"))
		g.Expect(withHeader.Headers[0].Value).To(Equal("v"))
		g.Expect(withRegex).NotTo(BeNil())
		g.Expect(withRegex.GRPCMethod).NotTo(BeNil())
		g.Expect(withRegex.GRPCMethod.Type).To(Equal(proxy.MatchTypeRegularExpression))
		g.Expect(withRegex.GRPCMethod.Service).To(Equal(servicePattern))
		g.Expect(withRegex.GRPCMethod.Method).To(Equal(methodPattern))
		g.Expect(withRegex.Headers).To(HaveLen(1))
		g.Expect(withRegex.Headers[0].Type).To(Equal(proxy.MatchTypeRegularExpression))
		g.Expect(withRegex.Headers[0].Name).To(Equal("x-ver"))
		g.Expect(withRegex.Headers[0].Value).To(Equal(`^v[0-9]+$`))
	}).WithTimeout(10 * time.Second).WithPolling(100 * time.Millisecond).Should(Succeed())
}

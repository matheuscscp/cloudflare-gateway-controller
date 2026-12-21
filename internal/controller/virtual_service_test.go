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

	apiv1 "github.com/matheuscscp/cloudflare-gateway-controller/api/v1"
	"github.com/matheuscscp/cloudflare-gateway-controller/internal/conditions"
	"github.com/matheuscscp/cloudflare-gateway-controller/internal/proxy"
)

func TestGatewayReconciler_HTTPRouteKubernetesOIDCDiscovery(t *testing.T) {
	g := NewWithT(t)

	ns := createTestNamespace(g)
	t.Cleanup(func() { _ = testClient.Delete(testCtx, ns) })

	createTestSecret(g, ns.Name)
	gc := createTestGatewayClass(g, "test-gw-class-oidc-discovery", ns.Name)
	t.Cleanup(func() {
		var latest gatewayv1.GatewayClass
		if err := testClient.Get(testCtx, client.ObjectKeyFromObject(gc), &latest); err == nil {
			_ = testClient.Delete(testCtx, &latest)
		}
	})
	waitForGatewayClassReady(g, gc)

	gw := createTestGateway(g, "test-gw-oidc-discovery", ns.Name, gc.Name)
	t.Cleanup(func() {
		var latest gatewayv1.Gateway
		if err := testClient.Get(testCtx, client.ObjectKeyFromObject(gw), &latest); err == nil {
			_ = testClient.Delete(testCtx, &latest)
		}
	})
	waitForGatewayProgrammed(g, gw)

	route := &gatewayv1.HTTPRoute{
		Name:      "test-route-oidc-discovery",
		Namespace: ns.Name,
		Annotations: map[string]string{
			apiv1.AnnotationVirtualService: apiv1.VirtualServiceKubernetesOIDCDiscovery,
		},
		Spec: gatewayv1.HTTPRouteSpec{
			CommonRouteSpec: gatewayv1.CommonRouteSpec{ParentRefs: []gatewayv1.ParentReference{{
				Name: gatewayv1.ObjectName(gw.Name),
			}}},
			Hostnames: []gatewayv1.Hostname{"oidc.example.com"},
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

	g.Eventually(func(g Gomega) {
		cfg := getRouteConfig(g, gw)
		g.Expect(cfg.Parse()).To(Succeed())
		g.Expect(cfg.Routes).To(HaveLen(2))
		byPath := make(map[string]proxy.Route, len(cfg.Routes))
		for _, r := range cfg.Routes {
			byPath[r.PathPrefix] = r
		}
		for _, path := range []string{proxy.PathKubernetesOIDCConfiguration, proxy.PathKubernetesOIDCJWKS} {
			r := byPath[path]
			g.Expect(r.Hostname).To(Equal("oidc.example.com"))
			g.Expect(r.PathType).To(Equal(proxy.PathMatchTypeExact))
			g.Expect(r.VirtualService).To(Equal(apiv1.VirtualServiceKubernetesOIDCDiscovery))
			g.Expect(r.Backends).To(BeEmpty())
		}
	}).WithTimeout(10 * time.Second).WithPolling(100 * time.Millisecond).Should(Succeed())

	// BackendRefs are rejected for virtual services.
	invalidRoute := &gatewayv1.HTTPRoute{
		Name:      "test-route-oidc-invalid",
		Namespace: ns.Name,
		Annotations: map[string]string{
			apiv1.AnnotationVirtualService: apiv1.VirtualServiceKubernetesOIDCDiscovery,
		},
		Spec: gatewayv1.HTTPRouteSpec{
			CommonRouteSpec: gatewayv1.CommonRouteSpec{ParentRefs: []gatewayv1.ParentReference{{
				Name: gatewayv1.ObjectName(gw.Name),
			}}},
			Hostnames: []gatewayv1.Hostname{"oidc-invalid.example.com"},
			Rules: []gatewayv1.HTTPRouteRule{{
				BackendRefs: []gatewayv1.HTTPBackendRef{{
					Name: "my-service",
					Port: new(gatewayv1.PortNumber(8080)),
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
		g.Expect(accepted.Message).To(ContainSubstring("backendRefs must be empty for virtual services"))
	}).WithTimeout(10 * time.Second).WithPolling(100 * time.Millisecond).Should(Succeed())
}

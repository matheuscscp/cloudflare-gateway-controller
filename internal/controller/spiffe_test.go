// Copyright 2026 Matheus Pimenta.
// SPDX-License-Identifier: AGPL-3.0

package controller_test

import (
	"testing"
	"time"

	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	apiv1 "github.com/matheuscscp/cloudflare-gateway-controller/api/v1"
	"github.com/matheuscscp/cloudflare-gateway-controller/internal/cloudflare"
)

func TestCGP_XValidation_SPIFFEWorkloadAPI(t *testing.T) {
	g := NewWithT(t)

	ns := createTestNamespace(g)
	t.Cleanup(func() { _ = testClient.Delete(testCtx, ns) })

	newCGP := func(name string, workloadAPI apiv1.SPIFFEWorkloadAPIConfig) *apiv1.CloudflareGatewayParameters {
		return &apiv1.CloudflareGatewayParameters{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns.Name},
			Spec: apiv1.CloudflareGatewayParametersSpec{
				Tunnel: &apiv1.TunnelConfig{
					SPIFFE: &apiv1.SPIFFEConfig{WorkloadAPI: workloadAPI},
				},
			},
		}
	}

	t.Run("valid with csiDriver", func(t *testing.T) {
		g := NewWithT(t)
		cgp := newCGP("spiffe-valid-csi", apiv1.SPIFFEWorkloadAPIConfig{
			Endpoint:  "unix:///spiffe-workload-api/spire-agent.sock",
			CSIDriver: "csi.spiffe.io",
		})
		g.Expect(testClient.Create(testCtx, cgp)).To(Succeed())
	})

	t.Run("valid without csiDriver", func(t *testing.T) {
		g := NewWithT(t)
		cgp := newCGP("spiffe-valid-nocsi", apiv1.SPIFFEWorkloadAPIConfig{
			Endpoint: "unix:///run/spire/sockets/agent.sock",
		})
		g.Expect(testClient.Create(testCtx, cgp)).To(Succeed())
	})

	t.Run("csiDriver requires sock under mount path", func(t *testing.T) {
		g := NewWithT(t)
		cgp := newCGP("spiffe-invalid-path", apiv1.SPIFFEWorkloadAPIConfig{
			Endpoint:  "unix:///run/spire/sockets/agent.sock",
			CSIDriver: "csi.spiffe.io",
		})
		err := testClient.Create(testCtx, cgp)
		g.Expect(err).To(HaveOccurred())
		g.Expect(apierrors.IsInvalid(err)).To(BeTrue(), "expected Invalid error, got: %v", err)
		g.Expect(err.Error()).To(ContainSubstring("/spiffe-workload-api/"))
	})

	t.Run("csiDriver rejects dot dot segments", func(t *testing.T) {
		g := NewWithT(t)
		cgp := newCGP("spiffe-invalid-dotdot", apiv1.SPIFFEWorkloadAPIConfig{
			Endpoint:  "unix:///spiffe-workload-api/../etc/sock",
			CSIDriver: "csi.spiffe.io",
		})
		err := testClient.Create(testCtx, cgp)
		g.Expect(err).To(HaveOccurred())
		g.Expect(apierrors.IsInvalid(err)).To(BeTrue(), "expected Invalid error, got: %v", err)
	})

	t.Run("invalid csiDriver name", func(t *testing.T) {
		g := NewWithT(t)
		cgp := newCGP("spiffe-invalid-csi", apiv1.SPIFFEWorkloadAPIConfig{
			Endpoint:  "unix:///spiffe-workload-api/spire-agent.sock",
			CSIDriver: "Bad_Driver",
		})
		err := testClient.Create(testCtx, cgp)
		g.Expect(err).To(HaveOccurred())
		g.Expect(apierrors.IsInvalid(err)).To(BeTrue(), "expected Invalid error, got: %v", err)
	})

	t.Run("missing endpoint", func(t *testing.T) {
		g := NewWithT(t)
		cgp := newCGP("spiffe-missing-endpoint", apiv1.SPIFFEWorkloadAPIConfig{})
		err := testClient.Create(testCtx, cgp)
		g.Expect(err).To(HaveOccurred())
		g.Expect(apierrors.IsInvalid(err)).To(BeTrue(), "expected Invalid error, got: %v", err)
	})
}

func TestGatewayReconciler_SPIFFEWorkloadAPIInjection(t *testing.T) {
	g := NewWithT(t)

	ns := createTestNamespace(g)
	t.Cleanup(func() { _ = testClient.Delete(testCtx, ns) })

	createTestSecret(g, ns.Name)
	gc := createTestGatewayClass(g, "test-gw-class-spiffe-inject", ns.Name)
	t.Cleanup(func() {
		var latest gatewayv1.GatewayClass
		if err := testClient.Get(testCtx, client.ObjectKeyFromObject(gc), &latest); err == nil {
			_ = testClient.Delete(testCtx, &latest)
		}
	})
	waitForGatewayClassReady(g, gc)

	params := createTestParameters(g, "spiffe-inject-params", ns.Name, apiv1.CloudflareGatewayParametersSpec{
		Tunnel: &apiv1.TunnelConfig{
			SPIFFE: &apiv1.SPIFFEConfig{
				WorkloadAPI: apiv1.SPIFFEWorkloadAPIConfig{
					Endpoint:  "unix:///spiffe-workload-api/spire-agent.sock",
					CSIDriver: "csi.spiffe.io",
				},
			},
		},
	})
	gw := &gatewayv1.Gateway{
		ObjectMeta: metav1.ObjectMeta{Name: "spiffe-inject-gw", Namespace: ns.Name},
		Spec: gatewayv1.GatewaySpec{
			GatewayClassName: gatewayv1.ObjectName(gc.Name),
			Infrastructure: &gatewayv1.GatewayInfrastructure{
				ParametersRef: parametersRef(params.Name),
			},
			Listeners: []gatewayv1.Listener{{
				Name: "https", Protocol: gatewayv1.HTTPSProtocolType, Port: 443,
			}},
		},
	}
	g.Expect(testClient.Create(testCtx, gw)).To(Succeed())
	t.Cleanup(func() {
		var latest gatewayv1.Gateway
		if err := testClient.Get(testCtx, client.ObjectKeyFromObject(gw), &latest); err == nil {
			_ = testClient.Delete(testCtx, &latest)
		}
	})
	waitForGatewayProgrammed(g, gw)

	var deploy appsv1.Deployment
	g.Expect(testClient.Get(testCtx, client.ObjectKey{
		Name:      "gateway-" + gw.Name + "-primary",
		Namespace: gw.Namespace,
	}, &deploy)).To(Succeed())
	g.Expect(deploy.Spec.Template.Spec.Containers).To(HaveLen(1))
	container := deploy.Spec.Template.Spec.Containers[0]

	var envValue string
	for _, env := range container.Env {
		if env.Name == cloudflare.SPIFFEEndpointSocketEnv {
			envValue = env.Value
		}
	}
	g.Expect(envValue).To(Equal("unix:///spiffe-workload-api/spire-agent.sock"))

	g.Expect(container.VolumeMounts).To(HaveLen(1))
	g.Expect(container.VolumeMounts[0].Name).To(Equal(cloudflare.SPIFFEWorkloadAPIVolumeName))
	g.Expect(container.VolumeMounts[0].MountPath).To(Equal(cloudflare.SPIFFEWorkloadAPIMountPath))
	g.Expect(container.VolumeMounts[0].ReadOnly).To(BeTrue())

	g.Expect(deploy.Spec.Template.Spec.Volumes).To(HaveLen(1))
	g.Expect(deploy.Spec.Template.Spec.Volumes[0].Name).To(Equal(cloudflare.SPIFFEWorkloadAPIVolumeName))
	g.Expect(deploy.Spec.Template.Spec.Volumes[0].CSI).NotTo(BeNil())
	g.Expect(deploy.Spec.Template.Spec.Volumes[0].CSI.Driver).To(Equal("csi.spiffe.io"))
	g.Expect(deploy.Spec.Template.Spec.Volumes[0].CSI.ReadOnly).NotTo(BeNil())
	g.Expect(*deploy.Spec.Template.Spec.Volumes[0].CSI.ReadOnly).To(BeTrue())
}

func newTestBackendTLSPolicy(namespace, name, service, spiffeID string) *gatewayv1.BackendTLSPolicy {
	wellKnownCA := apiv1.WellKnownCACertificatesSPIFFE
	return &gatewayv1.BackendTLSPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec: gatewayv1.BackendTLSPolicySpec{
			TargetRefs: []gatewayv1.LocalPolicyTargetReferenceWithSectionName{{
				LocalPolicyTargetReference: gatewayv1.LocalPolicyTargetReference{
					Group: "",
					Kind:  gatewayv1.Kind(apiv1.KindService),
					Name:  gatewayv1.ObjectName(service),
				},
			}},
			Validation: gatewayv1.BackendTLSPolicyValidation{
				WellKnownCACertificates: &wellKnownCA,
				Hostname:                gatewayv1.PreciseHostname("backend.internal"),
				SubjectAltNames: []gatewayv1.SubjectAltName{{
					Type: gatewayv1.URISubjectAltNameType,
					URI:  gatewayv1.AbsoluteURI(spiffeID),
				}},
			},
		},
	}
}

func TestGatewayReconciler_BackendTLSPolicySPIFFE(t *testing.T) {
	g := NewWithT(t)

	ns := createTestNamespace(g)
	t.Cleanup(func() { _ = testClient.Delete(testCtx, ns) })

	createTestSecret(g, ns.Name)
	gc := createTestGatewayClass(g, "test-gw-class-spiffe-policy", ns.Name)
	t.Cleanup(func() {
		var latest gatewayv1.GatewayClass
		if err := testClient.Get(testCtx, client.ObjectKeyFromObject(gc), &latest); err == nil {
			_ = testClient.Delete(testCtx, &latest)
		}
	})
	waitForGatewayClassReady(g, gc)

	params := createTestParameters(g, "spiffe-policy-params", ns.Name, apiv1.CloudflareGatewayParametersSpec{
		DNS: &apiv1.DNSConfig{Zones: []apiv1.DNSZoneConfig{}},
		Tunnel: &apiv1.TunnelConfig{
			SPIFFE: &apiv1.SPIFFEConfig{
				WorkloadAPI: apiv1.SPIFFEWorkloadAPIConfig{
					Endpoint: "unix:///spiffe-workload-api/spire-agent.sock",
				},
			},
		},
	})
	gw := &gatewayv1.Gateway{
		ObjectMeta: metav1.ObjectMeta{Name: "spiffe-policy-gw", Namespace: ns.Name},
		Spec: gatewayv1.GatewaySpec{
			GatewayClassName: gatewayv1.ObjectName(gc.Name),
			Infrastructure: &gatewayv1.GatewayInfrastructure{
				ParametersRef: parametersRef(params.Name),
			},
			Listeners: []gatewayv1.Listener{{
				Name: "https", Protocol: gatewayv1.HTTPSProtocolType, Port: 443,
			}},
		},
	}
	g.Expect(testClient.Create(testCtx, gw)).To(Succeed())
	t.Cleanup(func() {
		var latest gatewayv1.Gateway
		if err := testClient.Get(testCtx, client.ObjectKeyFromObject(gw), &latest); err == nil {
			_ = testClient.Delete(testCtx, &latest)
		}
	})
	waitForGatewayProgrammed(g, gw)

	backendPort := gatewayv1.PortNumber(8443)
	httpRoute := &gatewayv1.HTTPRoute{
		ObjectMeta: metav1.ObjectMeta{Name: "spiffe-http-route", Namespace: ns.Name},
		Spec: gatewayv1.HTTPRouteSpec{
			CommonRouteSpec: gatewayv1.CommonRouteSpec{ParentRefs: []gatewayv1.ParentReference{{
				Name: gatewayv1.ObjectName(gw.Name),
			}}},
			Hostnames: []gatewayv1.Hostname{"app.example.com"},
			Rules: []gatewayv1.HTTPRouteRule{{
				BackendRefs: []gatewayv1.HTTPBackendRef{{
					BackendRef: gatewayv1.BackendRef{
						BackendObjectReference: gatewayv1.BackendObjectReference{
							Name: "secure-backend",
							Port: &backendPort,
						},
					},
				}},
			}},
		},
	}
	g.Expect(testClient.Create(testCtx, httpRoute)).To(Succeed())
	t.Cleanup(func() {
		var latest gatewayv1.HTTPRoute
		if err := testClient.Get(testCtx, client.ObjectKeyFromObject(httpRoute), &latest); err == nil {
			_ = testClient.Delete(testCtx, &latest)
		}
	})

	grpcRoute := &gatewayv1.GRPCRoute{
		ObjectMeta: metav1.ObjectMeta{Name: "spiffe-grpc-route", Namespace: ns.Name},
		Spec: gatewayv1.GRPCRouteSpec{
			CommonRouteSpec: gatewayv1.CommonRouteSpec{ParentRefs: []gatewayv1.ParentReference{{
				Name: gatewayv1.ObjectName(gw.Name),
			}}},
			Hostnames: []gatewayv1.Hostname{"grpc.example.com"},
			Rules: []gatewayv1.GRPCRouteRule{{
				BackendRefs: []gatewayv1.GRPCBackendRef{{
					BackendRef: gatewayv1.BackendRef{
						BackendObjectReference: gatewayv1.BackendObjectReference{
							Name: "secure-backend",
							Port: &backendPort,
						},
					},
				}},
			}},
		},
	}
	g.Expect(testClient.Create(testCtx, grpcRoute)).To(Succeed())
	t.Cleanup(func() {
		var latest gatewayv1.GRPCRoute
		if err := testClient.Get(testCtx, client.ObjectKeyFromObject(grpcRoute), &latest); err == nil {
			_ = testClient.Delete(testCtx, &latest)
		}
	})

	expectedHTTP := "http://secure-backend." + ns.Name + ".svc.cluster.local:8443"
	httpBackend := func(g Gomega) proxyBackend {
		cfg := getRouteConfig(g, gw)
		for _, route := range cfg.Routes {
			if route.Hostname == "app.example.com" {
				g.Expect(route.Backends).To(HaveLen(1))
				return proxyBackend{
					service:   route.Backends[0].Service,
					spiffeIDs: route.Backends[0].SPIFFEIDs,
				}
			}
		}
		g.Expect(false).To(BeTrue(), "HTTPRoute not found in route config")
		return proxyBackend{}
	}
	g.Eventually(func(g Gomega) {
		b := httpBackend(g)
		g.Expect(b.service).To(Equal(expectedHTTP))
		g.Expect(b.spiffeIDs).To(BeEmpty())
	}).WithTimeout(10 * time.Second).WithPolling(100 * time.Millisecond).Should(Succeed())

	policy := newTestBackendTLSPolicy(ns.Name, "secure-backend-policy", "secure-backend", "spiffe://example.org/backend")
	g.Expect(testClient.Create(testCtx, policy)).To(Succeed())
	t.Cleanup(func() {
		var latest gatewayv1.BackendTLSPolicy
		if err := testClient.Get(testCtx, client.ObjectKeyFromObject(policy), &latest); err == nil {
			_ = testClient.Delete(testCtx, &latest)
		}
	})

	expectedHTTPS := "https://secure-backend." + ns.Name + ".svc.cluster.local:8443"
	g.Eventually(func(g Gomega) {
		cfg := getRouteConfig(g, gw)
		g.Expect(cfg.Routes).To(HaveLen(2))
		seen := 0
		for _, route := range cfg.Routes {
			switch route.Hostname {
			case "app.example.com":
				seen++
				g.Expect(route.Protocol).To(BeEmpty())
				g.Expect(route.Backends).To(HaveLen(1))
				g.Expect(route.Backends[0].Service).To(Equal(expectedHTTPS))
				g.Expect(route.Backends[0].SPIFFEIDs).To(ConsistOf("spiffe://example.org/backend"))
			case "grpc.example.com":
				seen++
				g.Expect(route.Protocol).To(Equal("grpc"))
				g.Expect(route.Backends).To(HaveLen(1))
				g.Expect(route.Backends[0].Service).To(Equal(expectedHTTPS))
				g.Expect(route.Backends[0].SPIFFEIDs).To(ConsistOf("spiffe://example.org/backend"))
			}
		}
		g.Expect(seen).To(Equal(2))
	}).WithTimeout(10 * time.Second).WithPolling(100 * time.Millisecond).Should(Succeed())

	g.Expect(testClient.Delete(testCtx, policy)).To(Succeed())
	g.Eventually(func(g Gomega) {
		b := httpBackend(g)
		g.Expect(b.service).To(Equal(expectedHTTP))
		g.Expect(b.spiffeIDs).To(BeEmpty())
	}).WithTimeout(10 * time.Second).WithPolling(100 * time.Millisecond).Should(Succeed())
}

type proxyBackend struct {
	service   string
	spiffeIDs []string
}

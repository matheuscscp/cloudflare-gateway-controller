// Copyright 2026 Matheus Pimenta.
// SPDX-License-Identifier: AGPL-3.0

package controller_test

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"testing"
	"time"

	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	apiv1 "github.com/matheuscscp/cloudflare-gateway-controller/api/v1"
	"github.com/matheuscscp/cloudflare-gateway-controller/internal/proxy"
)

func newTestCAPEM(t *testing.T, commonName string) string {
	t.Helper()
	g := NewWithT(t)

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	g.Expect(err).NotTo(HaveOccurred())
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: commonName},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		BasicConstraintsValid: true,
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	g.Expect(err).NotTo(HaveOccurred())
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

func newTestStandardTLSGateway(
	t *testing.T,
	ns *corev1.Namespace,
	gcName, paramsName, gwName, routeName, hostname, serviceName string,
	port gatewayv1.PortNumber,
) *gatewayv1.Gateway {
	t.Helper()
	g := NewWithT(t)

	params := createTestParameters(g, paramsName, ns.Name, apiv1.CloudflareGatewayParametersSpec{
		DNS: &apiv1.DNSConfig{Zones: []apiv1.DNSZoneConfig{}},
	})
	gw := &gatewayv1.Gateway{
		ObjectMeta: metav1.ObjectMeta{Name: gwName, Namespace: ns.Name},
		Spec: gatewayv1.GatewaySpec{
			GatewayClassName: gatewayv1.ObjectName(gcName),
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

	route := &gatewayv1.HTTPRoute{
		ObjectMeta: metav1.ObjectMeta{Name: routeName, Namespace: ns.Name},
		Spec: gatewayv1.HTTPRouteSpec{
			CommonRouteSpec: gatewayv1.CommonRouteSpec{ParentRefs: []gatewayv1.ParentReference{{
				Name: gatewayv1.ObjectName(gw.Name),
			}}},
			Hostnames: []gatewayv1.Hostname{gatewayv1.Hostname(hostname)},
			Rules: []gatewayv1.HTTPRouteRule{{
				BackendRefs: []gatewayv1.HTTPBackendRef{{
					BackendRef: gatewayv1.BackendRef{
						BackendObjectReference: gatewayv1.BackendObjectReference{
							Name: gatewayv1.ObjectName(serviceName),
							Port: &port,
						},
					},
				}},
			}},
		},
	}
	g.Expect(testClient.Create(testCtx, route)).To(Succeed())
	t.Cleanup(func() {
		var latest gatewayv1.HTTPRoute
		if err := testClient.Get(testCtx, client.ObjectKeyFromObject(route), &latest); err == nil {
			_ = testClient.Delete(testCtx, &latest)
		}
	})
	return gw
}

func backendForRouteHostname(g Gomega, gw *gatewayv1.Gateway, hostname string) proxy.Backend {
	cfg := getRouteConfig(g, gw)
	for _, route := range cfg.Routes {
		if route.Hostname == hostname {
			g.Expect(route.Backends).To(HaveLen(1))
			return route.Backends[0]
		}
	}
	g.Expect(false).To(BeTrue(), "route for hostname %s not found", hostname)
	return proxy.Backend{}
}

func TestGatewayReconciler_BackendTLSPolicyStandardSystemTLS(t *testing.T) {
	g := NewWithT(t)

	ns := createTestNamespace(g)
	t.Cleanup(func() { _ = testClient.Delete(testCtx, ns) })

	createTestSecret(g, ns.Name)
	gc := createTestGatewayClass(g, "test-gw-class-standard-tls", ns.Name)
	t.Cleanup(func() {
		var latest gatewayv1.GatewayClass
		if err := testClient.Get(testCtx, client.ObjectKeyFromObject(gc), &latest); err == nil {
			_ = testClient.Delete(testCtx, &latest)
		}
	})
	waitForGatewayClassReady(g, gc)

	gw := newTestStandardTLSGateway(t, ns, gc.Name, "standard-tls-params", "standard-tls-gw",
		"standard-tls-route", "std.example.com", "secure-backend", 8443)
	expectedHTTP := "http://secure-backend." + ns.Name + ".svc.cluster.local:8443"
	expectedHTTPS := "https://secure-backend." + ns.Name + ".svc.cluster.local:8443"

	g.Eventually(func(g Gomega) {
		b := backendForRouteHostname(g, gw, "std.example.com")
		g.Expect(b.Service).To(Equal(expectedHTTP))
		g.Expect(b.TLS).To(BeNil())
		g.Expect(b.SPIFFEIDs).To(BeEmpty())
	}).WithTimeout(10 * time.Second).WithPolling(100 * time.Millisecond).Should(Succeed())

	wellKnownCA := gatewayv1.WellKnownCACertificatesSystem
	policy := &gatewayv1.BackendTLSPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "standard-tls-policy", Namespace: ns.Name},
		Spec: gatewayv1.BackendTLSPolicySpec{
			TargetRefs: []gatewayv1.LocalPolicyTargetReferenceWithSectionName{{
				LocalPolicyTargetReference: gatewayv1.LocalPolicyTargetReference{
					Group: "",
					Kind:  gatewayv1.Kind(apiv1.KindService),
					Name:  "secure-backend",
				},
			}},
			Validation: gatewayv1.BackendTLSPolicyValidation{
				WellKnownCACertificates: &wellKnownCA,
				Hostname:                "secure-backend.internal",
				SubjectAltNames: []gatewayv1.SubjectAltName{
					{Type: gatewayv1.HostnameSubjectAltNameType, Hostname: "alt.internal"},
					{Type: gatewayv1.URISubjectAltNameType, URI: "https://secure-backend.example.com/id"},
				},
			},
		},
	}
	g.Expect(testClient.Create(testCtx, policy)).To(Succeed())

	g.Eventually(func(g Gomega) {
		b := backendForRouteHostname(g, gw, "std.example.com")
		g.Expect(b.Service).To(Equal(expectedHTTPS))
		g.Expect(b.SPIFFEIDs).To(BeEmpty())
		g.Expect(b.TLS).NotTo(BeNil())
		g.Expect(b.TLS.Hostname).To(Equal("secure-backend.internal"))
		g.Expect(b.TLS.CACertificate).To(BeEmpty())
		g.Expect(b.TLS.SubjectAltNames).To(ConsistOf(
			proxy.BackendTLSSAN{Type: proxy.BackendTLSSANTypeHostname, Hostname: "alt.internal"},
			proxy.BackendTLSSAN{Type: proxy.BackendTLSSANTypeURI, URI: "https://secure-backend.example.com/id"},
		))
	}).WithTimeout(10 * time.Second).WithPolling(100 * time.Millisecond).Should(Succeed())
}

func TestGatewayReconciler_BackendTLSPolicyCustomCA(t *testing.T) {
	g := NewWithT(t)

	ns := createTestNamespace(g)
	t.Cleanup(func() { _ = testClient.Delete(testCtx, ns) })

	createTestSecret(g, ns.Name)
	gc := createTestGatewayClass(g, "test-gw-class-custom-ca", ns.Name)
	t.Cleanup(func() {
		var latest gatewayv1.GatewayClass
		if err := testClient.Get(testCtx, client.ObjectKeyFromObject(gc), &latest); err == nil {
			_ = testClient.Delete(testCtx, &latest)
		}
	})
	waitForGatewayClassReady(g, gc)

	gw := newTestStandardTLSGateway(t, ns, gc.Name, "custom-ca-params", "custom-ca-gw",
		"custom-ca-route", "ca.example.com", "ca-backend", 8443)

	caPEM1 := newTestCAPEM(t, "test-ca-1")
	caPEM2 := newTestCAPEM(t, "test-ca-2")
	externalService := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "ca-backend", Namespace: ns.Name},
		Spec: corev1.ServiceSpec{
			Type:         corev1.ServiceTypeExternalName,
			ExternalName: "ca.example.com",
			Ports: []corev1.ServicePort{{
				Name: "https", Port: 8443, Protocol: corev1.ProtocolTCP,
			}},
		},
	}
	g.Expect(testClient.Create(testCtx, externalService)).To(Succeed())
	caConfigMap := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "backend-ca", Namespace: ns.Name},
		Data:       map[string]string{"ca.crt": caPEM1},
	}
	g.Expect(testClient.Create(testCtx, caConfigMap)).To(Succeed())

	policy := &gatewayv1.BackendTLSPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "custom-ca-policy", Namespace: ns.Name},
		Spec: gatewayv1.BackendTLSPolicySpec{
			TargetRefs: []gatewayv1.LocalPolicyTargetReferenceWithSectionName{{
				LocalPolicyTargetReference: gatewayv1.LocalPolicyTargetReference{
					Group: "",
					Kind:  gatewayv1.Kind(apiv1.KindService),
					Name:  "ca-backend",
				},
			}},
			Validation: gatewayv1.BackendTLSPolicyValidation{
				Hostname: "ca-backend.internal",
				CACertificateRefs: []gatewayv1.LocalObjectReference{{
					Group: "",
					Kind:  gatewayv1.Kind(apiv1.KindConfigMap),
					Name:  "backend-ca",
				}},
			},
		},
	}
	g.Expect(testClient.Create(testCtx, policy)).To(Succeed())

	expectedHTTPS := "https://ca-backend." + ns.Name + ".svc.cluster.local:8443"
	g.Eventually(func(g Gomega) {
		b := backendForRouteHostname(g, gw, "ca.example.com")
		g.Expect(b.Service).To(Equal(expectedHTTPS))
		g.Expect(b.SPIFFEIDs).To(BeEmpty())
		g.Expect(b.HostHeader).To(Equal("ca-backend.internal"))
		g.Expect(b.TLS).NotTo(BeNil())
		g.Expect(b.TLS.Hostname).To(Equal("ca-backend.internal"))
		g.Expect(b.TLS.CACertificate).To(Equal(caPEM1))
	}).WithTimeout(10 * time.Second).WithPolling(100 * time.Millisecond).Should(Succeed())

	// Updating the referenced CA ConfigMap triggers reconciliation and updates
	// the route config CA bundle.
	g.Eventually(func(g Gomega) {
		var latest corev1.ConfigMap
		g.Expect(testClient.Get(testCtx, client.ObjectKeyFromObject(caConfigMap), &latest)).To(Succeed())
		latest.Data["ca.crt"] = caPEM2
		g.Expect(testClient.Update(testCtx, &latest)).To(Succeed())
	}).WithTimeout(10 * time.Second).WithPolling(100 * time.Millisecond).Should(Succeed())

	g.Eventually(func(g Gomega) {
		b := backendForRouteHostname(g, gw, "ca.example.com")
		g.Expect(b.TLS).NotTo(BeNil())
		g.Expect(b.TLS.CACertificate).To(Equal(caPEM2))
	}).WithTimeout(10 * time.Second).WithPolling(100 * time.Millisecond).Should(Succeed())
}

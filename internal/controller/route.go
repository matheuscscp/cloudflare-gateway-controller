// Copyright 2026 Matheus Pimenta.
// SPDX-License-Identifier: AGPL-3.0

package controller

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	apiv1 "github.com/matheuscscp/cloudflare-gateway-controller/api/v1"
	"github.com/matheuscscp/cloudflare-gateway-controller/internal/proxy"
)

// routeObject abstracts HTTPRoute and GRPCRoute for shared reconciliation logic.
// The obj() method returns the underlying scheme-registered object for API calls.
type routeObject interface {
	// obj returns the underlying client.Object (HTTPRoute or GRPCRoute) for API calls.
	obj() client.Object
	// routeKind returns the kind string (e.g. "HTTPRoute", "GRPCRoute").
	routeKind() string
	// key returns the namespaced name of the route.
	key() types.NamespacedName
	// generation returns the route's metadata generation.
	generation() int64
	// parentRefs returns spec.parentRefs.
	parentRefs() []gatewayv1.ParentReference
	// hostnames returns spec.hostnames.
	hostnames() []gatewayv1.Hostname
	// routeParents returns a pointer to the route's status.parents slice
	// for reading and in-place mutation.
	routeParents() *[]gatewayv1.RouteParentStatus
	// deepCopy returns a deep copy of the underlying object for merge-patch.
	deepCopy() client.Object
	// validate checks for unsupported features, returning issue descriptions.
	validate() []string
	// hostnamePathKeys returns (hostname, pathPrefix) keys for conflict detection.
	hostnamePathKeys() []hostnamePathKey
	// buildProxyRoutes converts the route's rules into proxy.Route entries,
	// checking ReferenceGrants for cross-namespace backends.
	buildProxyRoutes(ctx context.Context, r client.Reader) (routes []proxy.Route, deniedRefs []string, err error)
}

// proxyRouteMatch holds the proxy-level match criteria derived from one
// Gateway API route match.
type proxyRouteMatch struct {
	pathPrefix  string
	pathType    string
	headers     []proxy.HeaderMatch
	queryParams []proxy.QueryParamMatch
	method      string
	grpcMethod  *proxy.GRPCMethodMatch
}

func isKubernetesOIDCDiscoveryRoute(route *gatewayv1.HTTPRoute) bool {
	return route.Annotations[apiv1.AnnotationVirtualService] == apiv1.VirtualServiceKubernetesOIDCDiscovery
}

func virtualServiceProxyMatches() []proxyRouteMatch {
	return []proxyRouteMatch{
		{pathPrefix: proxy.PathKubernetesOIDCConfiguration, pathType: proxy.PathMatchTypeExact},
		{pathPrefix: proxy.PathKubernetesOIDCJWKS, pathType: proxy.PathMatchTypeExact},
	}
}

func httpRouteProxyMatches(rule gatewayv1.HTTPRouteRule) []proxyRouteMatch {
	if len(rule.Matches) == 0 {
		return []proxyRouteMatch{{}}
	}
	matches := make([]proxyRouteMatch, 0, len(rule.Matches))
	for _, m := range rule.Matches {
		pm := proxyRouteMatch{}
		if m.Path != nil {
			if m.Path.Value != nil {
				pm.pathPrefix = *m.Path.Value
			}
			if m.Path.Type != nil {
				pm.pathType = string(*m.Path.Type)
			}
		}
		for _, h := range m.Headers {
			headerType := ""
			if h.Type != nil {
				headerType = string(*h.Type)
			}
			pm.headers = append(pm.headers, proxy.HeaderMatch{Type: headerType, Name: string(h.Name), Value: h.Value})
		}
		for _, q := range m.QueryParams {
			queryType := ""
			if q.Type != nil {
				queryType = string(*q.Type)
			}
			pm.queryParams = append(pm.queryParams, proxy.QueryParamMatch{Type: queryType, Name: string(q.Name), Value: q.Value})
		}
		if m.Method != nil {
			pm.method = string(*m.Method)
		}
		matches = append(matches, pm)
	}
	return matches
}

func grpcRouteProxyMatches(rule gatewayv1.GRPCRouteRule) []proxyRouteMatch {
	if len(rule.Matches) == 0 {
		return []proxyRouteMatch{{}}
	}
	matches := make([]proxyRouteMatch, 0, len(rule.Matches))
	for _, m := range rule.Matches {
		pm := proxyRouteMatch{}
		if m.Method != nil {
			gm := &proxy.GRPCMethodMatch{}
			if m.Method.Type != nil {
				gm.Type = string(*m.Method.Type)
			}
			if m.Method.Service != nil {
				gm.Service = *m.Method.Service
			}
			if m.Method.Method != nil {
				gm.Method = *m.Method.Method
			}
			pm.grpcMethod = gm
		}
		for _, h := range m.Headers {
			headerType := ""
			if h.Type != nil {
				headerType = string(*h.Type)
			}
			pm.headers = append(pm.headers, proxy.HeaderMatch{Type: headerType, Name: string(h.Name), Value: h.Value})
		}
		matches = append(matches, pm)
	}
	return matches
}

// httpRouteObject wraps an HTTPRoute to implement routeObject.
type httpRouteObject struct {
	route *gatewayv1.HTTPRoute
}

func (h *httpRouteObject) obj() client.Object                      { return h.route }
func (h *httpRouteObject) routeKind() string                       { return apiv1.KindHTTPRoute }
func (h *httpRouteObject) key() types.NamespacedName               { return client.ObjectKeyFromObject(h.route) }
func (h *httpRouteObject) generation() int64                       { return h.route.Generation }
func (h *httpRouteObject) parentRefs() []gatewayv1.ParentReference { return h.route.Spec.ParentRefs }
func (h *httpRouteObject) hostnames() []gatewayv1.Hostname         { return h.route.Spec.Hostnames }
func (h *httpRouteObject) routeParents() *[]gatewayv1.RouteParentStatus {
	return &h.route.Status.Parents
}
func (h *httpRouteObject) deepCopy() client.Object { return h.route.DeepCopy() }
func (h *httpRouteObject) validate() []string      { return validateHTTPRoute(h.route) }

func (h *httpRouteObject) hostnamePathKeys() []hostnamePathKey {
	var keys []hostnamePathKey
	addKeys := func(matches []proxyRouteMatch) {
		for _, match := range matches {
			for _, hostname := range h.route.Spec.Hostnames {
				keys = append(keys, hostnamePathKeyFromRoute(proxy.Route{
					Hostname:    string(hostname),
					PathPrefix:  match.pathPrefix,
					PathType:    match.pathType,
					Headers:     match.headers,
					QueryParams: match.queryParams,
					Method:      match.method,
				}))
			}
		}
	}
	if isKubernetesOIDCDiscoveryRoute(h.route) {
		addKeys(virtualServiceProxyMatches())
		return keys
	}
	for _, rule := range h.route.Spec.Rules {
		addKeys(httpRouteProxyMatches(rule))
	}
	return keys
}

func (h *httpRouteObject) buildProxyRoutes(ctx context.Context, r client.Reader) ([]proxy.Route, []string, error) {
	owner := h.route.Namespace + "/" + h.route.Name
	ownerKind := h.routeKind()
	var routes []proxy.Route
	var allDeniedRefs []string
	if isKubernetesOIDCDiscoveryRoute(h.route) {
		for _, match := range virtualServiceProxyMatches() {
			for _, hostname := range h.route.Spec.Hostnames {
				routes = append(routes, proxy.Route{
					Hostname:       string(hostname),
					PathPrefix:     match.pathPrefix,
					PathType:       match.pathType,
					VirtualService: apiv1.VirtualServiceKubernetesOIDCDiscovery,
					Owner:          owner,
					OwnerKind:      ownerKind,
				})
			}
		}
		return routes, nil, nil
	}
	for _, rule := range h.route.Spec.Rules {
		if len(rule.BackendRefs) == 0 {
			continue
		}
		var backends []proxy.Backend
		denied := false
		for _, ref := range rule.BackendRefs {
			backend, deniedRef, err := resolveBackend(ctx, r, h.routeKind(), h.route.Namespace, h.route.Name, ref.BackendRef)
			if err != nil {
				return nil, nil, err
			}
			if deniedRef != "" {
				allDeniedRefs = append(allDeniedRefs, deniedRef)
				denied = true
				continue
			}
			backends = append(backends, *backend)
		}
		if denied || len(backends) == 0 {
			continue
		}
		sp := buildSessionPersistence(rule.SessionPersistence) //nolint:staticcheck // Inline sessionPersistence is deprecated in Gateway API v1.7 but still supported.
		for _, match := range httpRouteProxyMatches(rule) {
			for _, hostname := range h.route.Spec.Hostnames {
				routes = append(routes, proxy.Route{
					Hostname:           string(hostname),
					PathPrefix:         match.pathPrefix,
					PathType:           match.pathType,
					Headers:            match.headers,
					QueryParams:        match.queryParams,
					Method:             match.method,
					Owner:              owner,
					OwnerKind:          ownerKind,
					Backends:           backends,
					SessionPersistence: sp,
				})
			}
		}
	}
	return routes, allDeniedRefs, nil
}

// grpcRouteObject wraps a GRPCRoute to implement routeObject.
type grpcRouteObject struct {
	route *gatewayv1.GRPCRoute
}

func (g *grpcRouteObject) obj() client.Object                      { return g.route }
func (g *grpcRouteObject) routeKind() string                       { return apiv1.KindGRPCRoute }
func (g *grpcRouteObject) key() types.NamespacedName               { return client.ObjectKeyFromObject(g.route) }
func (g *grpcRouteObject) generation() int64                       { return g.route.Generation }
func (g *grpcRouteObject) parentRefs() []gatewayv1.ParentReference { return g.route.Spec.ParentRefs }
func (g *grpcRouteObject) hostnames() []gatewayv1.Hostname         { return g.route.Spec.Hostnames }
func (g *grpcRouteObject) routeParents() *[]gatewayv1.RouteParentStatus {
	return &g.route.Status.Parents
}
func (g *grpcRouteObject) deepCopy() client.Object { return g.route.DeepCopy() }
func (g *grpcRouteObject) validate() []string      { return validateGRPCRoute(g.route) }

func (g *grpcRouteObject) hostnamePathKeys() []hostnamePathKey {
	var keys []hostnamePathKey
	for _, rule := range g.route.Spec.Rules {
		matches := grpcRouteProxyMatches(rule)
		for _, match := range matches {
			for _, hostname := range g.route.Spec.Hostnames {
				keys = append(keys, hostnamePathKeyFromRoute(proxy.Route{
					Hostname:   string(hostname),
					Protocol:   proxy.ProtocolGRPC,
					Headers:    match.headers,
					GRPCMethod: match.grpcMethod,
				}))
			}
		}
	}
	return keys
}

func (g *grpcRouteObject) buildProxyRoutes(ctx context.Context, r client.Reader) ([]proxy.Route, []string, error) {
	owner := g.route.Namespace + "/" + g.route.Name
	ownerKind := g.routeKind()
	var routes []proxy.Route
	var allDeniedRefs []string
	for _, rule := range g.route.Spec.Rules {
		if len(rule.BackendRefs) == 0 {
			continue
		}
		var backends []proxy.Backend
		denied := false
		for _, ref := range rule.BackendRefs {
			backend, deniedRef, err := resolveBackend(ctx, r, g.routeKind(), g.route.Namespace, g.route.Name, ref.BackendRef)
			if err != nil {
				return nil, nil, err
			}
			if deniedRef != "" {
				allDeniedRefs = append(allDeniedRefs, deniedRef)
				denied = true
				continue
			}
			backends = append(backends, *backend)
		}
		if denied || len(backends) == 0 {
			continue
		}
		sp := buildSessionPersistence(rule.SessionPersistence) //nolint:staticcheck // Inline sessionPersistence is deprecated in Gateway API v1.7 but still supported.
		for _, match := range grpcRouteProxyMatches(rule) {
			for _, hostname := range g.route.Spec.Hostnames {
				routes = append(routes, proxy.Route{
					Hostname:           string(hostname),
					Protocol:           proxy.ProtocolGRPC,
					Headers:            match.headers,
					GRPCMethod:         match.grpcMethod,
					Owner:              owner,
					OwnerKind:          ownerKind,
					Backends:           backends,
					SessionPersistence: sp,
				})
			}
		}
	}
	return routes, allDeniedRefs, nil
}

// validateGRPCRoute checks that the GRPCRoute only uses features supported by
// Cloudflare tunnels. Returns a list of unsupported feature descriptions,
// or nil if valid.
func validateGRPCRoute(route *gatewayv1.GRPCRoute) []string {
	var issues []string
	if _, ok := route.Annotations[apiv1.AnnotationVirtualService]; ok {
		issues = append(issues, fmt.Sprintf("metadata.annotations[%s] is not supported on GRPCRoute", apiv1.AnnotationVirtualService))
	}
	for i, ref := range route.Spec.ParentRefs {
		if ref.Port != nil {
			issues = append(issues, fmt.Sprintf("spec.parentRefs[%d].port is not supported", i))
		}
	}
	for i, rule := range route.Spec.Rules {
		if len(rule.Filters) > 0 {
			issues = append(issues, fmt.Sprintf("spec.rules[%d].filters is not supported", i))
		}
		if len(rule.BackendRefs) == 0 {
			issues = append(issues, fmt.Sprintf("spec.rules[%d].backendRefs: at least one backend is required", i))
		}
		for j, ref := range rule.BackendRefs {
			if len(ref.Filters) > 0 {
				issues = append(issues, fmt.Sprintf("spec.rules[%d].backendRefs[%d].filters is not supported", i, j))
			}
			group := ""
			if ref.Group != nil {
				group = string(*ref.Group)
			}
			kind := apiv1.KindService
			if ref.Kind != nil {
				kind = string(*ref.Kind)
			}
			if group != "" || kind != apiv1.KindService {
				issues = append(issues, fmt.Sprintf("spec.rules[%d].backendRefs[%d]: only core Service backends are supported, got group=%q kind=%q", i, j, group, kind))
			}
		}
		for j, m := range rule.Matches {
			if m.Method != nil {
				methodType := gatewayv1.GRPCMethodMatchExact
				if m.Method.Type != nil {
					methodType = *m.Method.Type
				}
				switch methodType {
				case gatewayv1.GRPCMethodMatchExact:
				case gatewayv1.GRPCMethodMatchRegularExpression:
					if m.Method.Service != nil && *m.Method.Service != "" {
						if err := validateMatchRegex(*m.Method.Service); err != nil {
							issues = append(issues, fmt.Sprintf("spec.rules[%d].matches[%d].method.service %q is not a valid regular expression: %v", i, j, *m.Method.Service, err))
						}
					}
					if m.Method.Method != nil && *m.Method.Method != "" {
						if err := validateMatchRegex(*m.Method.Method); err != nil {
							issues = append(issues, fmt.Sprintf("spec.rules[%d].matches[%d].method.method %q is not a valid regular expression: %v", i, j, *m.Method.Method, err))
						}
					}
				default:
					issues = append(issues, fmt.Sprintf("spec.rules[%d].matches[%d].method.type %q is not supported", i, j, methodType))
				}
				if (m.Method.Service == nil || *m.Method.Service == "") &&
					(m.Method.Method == nil || *m.Method.Method == "") {
					issues = append(issues, fmt.Sprintf("spec.rules[%d].matches[%d].method: service or method is required", i, j))
				}
			}
			for k, h := range m.Headers {
				headerType := gatewayv1.GRPCHeaderMatchExact
				if h.Type != nil {
					headerType = *h.Type
				}
				switch headerType {
				case gatewayv1.GRPCHeaderMatchExact:
				case gatewayv1.GRPCHeaderMatchRegularExpression:
					if err := validateMatchRegex(h.Value); err != nil {
						issues = append(issues, fmt.Sprintf("spec.rules[%d].matches[%d].headers[%d].value %q is not a valid regular expression: %v", i, j, k, h.Value, err))
					}
				default:
					issues = append(issues, fmt.Sprintf("spec.rules[%d].matches[%d].headers[%d].type %q is not supported", i, j, k, headerType))
				}
			}
		}
	}
	return issues
}

// resolveBackend resolves a single BackendRef into a proxy.Backend, checking
// ReferenceGrants for cross-namespace references. Returns the backend (nil if
// denied), the denied ref description (empty if granted), and any error.
func resolveBackend(ctx context.Context, r client.Reader, routeKind, routeNamespace, routeName string, ref gatewayv1.BackendRef) (*proxy.Backend, string, error) {
	ns := routeNamespace
	if ref.Namespace != nil {
		ns = string(*ref.Namespace)
	}
	granted, err := backendReferenceGranted(ctx, r, routeKind, routeNamespace, ns, string(ref.Name))
	if err != nil {
		return nil, "", fmt.Errorf("checking ReferenceGrant for backendRef %s/%s in %s %s/%s: %w", ns, ref.Name, routeKind, routeNamespace, routeName, err)
	}
	if !granted {
		return nil, ns + "/" + string(ref.Name), nil
	}
	port := int32(80)
	if ref.Port != nil {
		port = *ref.Port
	}
	weight := int32(1)
	if ref.Weight != nil {
		weight = *ref.Weight
	}
	backendTLS, err := resolveBackendTLS(ctx, r, ns, string(ref.Name), port)
	if err != nil {
		return nil, "", err
	}
	backend := &proxy.Backend{
		Weight: weight,
	}
	scheme := "http"
	if backendTLS != nil {
		scheme = "https"
		backend.SPIFFEIDs = backendTLS.spiffeIDs
		backend.TLS = backendTLS.standard
	}
	if backend.TLS != nil {
		var svc corev1.Service
		if err := r.Get(ctx, types.NamespacedName{Namespace: ns, Name: string(ref.Name)}, &svc); err != nil {
			if !apierrors.IsNotFound(err) {
				return nil, "", fmt.Errorf("getting Service %s/%s for ExternalName backend: %w", ns, ref.Name, err)
			}
		} else if svc.Spec.Type == corev1.ServiceTypeExternalName {
			// ExternalName Services point at an external hostname. Use the
			// BackendTLSPolicy hostname as the outbound Host header so the
			// external endpoint receives its virtual host (matching SNI)
			// rather than the downstream route hostname.
			backend.HostHeader = backend.TLS.Hostname
		}
	}
	backend.Service = fmt.Sprintf("%s://%s.%s.svc.cluster.local:%d", scheme, string(ref.Name), ns, port)
	return backend, "", nil
}

// buildSessionPersistence converts a Gateway API SessionPersistence spec into
// the proxy config equivalent.
func buildSessionPersistence(sp *gatewayv1.SessionPersistence) *proxy.SessionPersistence {
	if sp == nil {
		return nil
	}
	spType := "Cookie"
	if sp.Type != nil {
		spType = string(*sp.Type)
	}
	sessionName := "cgw-session"
	switch spType {
	case "Header":
		sessionName = "X-Cgw-Session"
		if sp.Header != nil && sp.Header.Name != "" {
			sessionName = string(sp.Header.Name)
		}
	default:
		if sp.Cookie != nil && sp.Cookie.Name != nil {
			sessionName = string(*sp.Cookie.Name)
		}
	}
	result := &proxy.SessionPersistence{
		Type:        spType,
		SessionName: sessionName,
	}
	if sp.AbsoluteTimeout != nil {
		result.AbsoluteTimeout = string(*sp.AbsoluteTimeout)
	}
	if sp.Cookie != nil && sp.Cookie.LifetimeType != nil {
		result.CookieLifetimeType = string(*sp.Cookie.LifetimeType)
	} else {
		result.CookieLifetimeType = "Session"
	}
	return result
}

// listenerAllowsKind reports whether the given listener allows routes of
// the specified kind. When allowedRoutes.kinds is empty, both HTTPRoute
// and GRPCRoute are allowed (matching the controller's supported kinds).
func listenerAllowsKind(l gatewayv1.Listener, kind string) bool {
	if l.AllowedRoutes == nil || len(l.AllowedRoutes.Kinds) == 0 {
		return kind == apiv1.KindHTTPRoute || kind == apiv1.KindGRPCRoute
	}
	for _, k := range l.AllowedRoutes.Kinds {
		group := gatewayv1.Group(gatewayv1.GroupName)
		if k.Group != nil {
			group = *k.Group
		}
		if group == gatewayv1.Group(gatewayv1.GroupName) && string(k.Kind) == kind {
			return true
		}
	}
	return false
}

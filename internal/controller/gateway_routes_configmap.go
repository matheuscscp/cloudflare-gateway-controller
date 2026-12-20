// Copyright 2026 Matheus Pimenta.
// SPDX-License-Identifier: AGPL-3.0

package controller

import (
	"context"
	"fmt"
	"maps"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
	"sigs.k8s.io/yaml"

	apiv1 "github.com/matheuscscp/cloudflare-gateway-controller/api/v1"
	"github.com/matheuscscp/cloudflare-gateway-controller/internal/proxy"
)

// routeConfigMapLabels returns the standard labels for the route ConfigMap.
func routeConfigMapLabels(gw *gatewayv1.Gateway) map[string]string {
	lbls := apiv1.GatewayResourceLabels(gw.Name, apiv1.LabelAppComponentRoutes)
	maps.Copy(lbls, infrastructureLabels(gw.Spec.Infrastructure))
	return lbls
}

// reconcileRouteConfigMap builds the route Config from valid routes and
// creates/updates the ConfigMap. Returns denied refs, change messages, and error.
func (r *GatewayReconciler) reconcileRouteConfigMap(ctx context.Context, gw *gatewayv1.Gateway, params *apiv1.CloudflareGatewayParameters, routes []routeObject) (map[types.NamespacedName][]string, []string, error) {
	l := log.FromContext(ctx)

	cfg, routesWithDeniedRefs, err := buildRouteConfig(ctx, r.Client, routes)
	if err != nil {
		return nil, nil, err
	}
	if !spiffeWorkloadAPIConfigured(params) {
		for _, route := range cfg.Routes {
			for _, backend := range route.Backends {
				if len(backend.SPIFFEIDs) > 0 {
					return nil, nil, reconcile.TerminalError(fmt.Errorf(
						"route %s uses a BackendTLSPolicy requiring SPIFFE mTLS for backend %s, but CloudflareGatewayParameters does not configure spec.tunnel.spiffe.workloadAPI",
						route.Owner, backend.Service))
				}
			}
		}
	}

	data, err := yaml.Marshal(cfg)
	if err != nil {
		return nil, nil, fmt.Errorf("marshaling route config: %w", err)
	}

	cmName := apiv1.GatewayResourceName(gw)
	cm := &corev1.ConfigMap{
		Name:      cmName,
		Namespace: gw.Namespace,
	}
	if err := controllerutil.SetControllerReference(gw, cm, r.Scheme()); err != nil {
		return nil, nil, fmt.Errorf("setting owner reference on route configmap: %w", err)
	}

	result, err := controllerutil.CreateOrUpdate(ctx, r.Client, cm, func() error {
		cm.Labels = routeConfigMapLabels(gw)
		cm.Data = map[string]string{
			proxy.RouteConfigMapKey: string(data),
		}
		return controllerutil.SetControllerReference(gw, cm, r.Scheme())
	})
	if err != nil {
		return nil, nil, fmt.Errorf("creating/updating route ConfigMap %s: %w", cmName, err)
	}

	var changes []string
	if result != controllerutil.OperationResultNone {
		changes = append(changes, fmt.Sprintf("route ConfigMap %s %s", cmName, result))
	}
	l.V(1).Info("Reconciled route ConfigMap", "configmap", cmName, "result", result)
	return routesWithDeniedRefs, changes, nil
}

// spiffeWorkloadAPIConfigured reports whether the parameters configure a
// SPIFFE Workload API endpoint for tunnel pods.
func spiffeWorkloadAPIConfigured(params *apiv1.CloudflareGatewayParameters) bool {
	return params != nil && params.Spec.Tunnel != nil && params.Spec.Tunnel.SPIFFE != nil &&
		params.Spec.Tunnel.SPIFFE.WorkloadAPI.Endpoint != ""
}

// buildRouteConfig converts valid routes into route config entries.
// Each route's rules are processed via buildProxyRoutes which handles
// backend resolution and ReferenceGrant checks.
// Returns the route config, a map of routes with denied backend refs, and
// any transient error from ReferenceGrant checks.
func buildRouteConfig(ctx context.Context, r client.Reader, routes []routeObject) (proxy.Config, map[types.NamespacedName][]string, error) {
	var cfgRoutes []proxy.Route
	routesWithDeniedRefs := make(map[types.NamespacedName][]string)
	for _, route := range routes {
		proxyRoutes, deniedRefs, err := route.buildProxyRoutes(ctx, r)
		if err != nil {
			return proxy.Config{}, nil, err
		}
		cfgRoutes = append(cfgRoutes, proxyRoutes...)
		if len(deniedRefs) > 0 {
			routesWithDeniedRefs[route.key()] = deniedRefs
		}
	}
	return proxy.Config{Routes: cfgRoutes}, routesWithDeniedRefs, nil
}

// getExistingRouteConfig reads the current route ConfigMap for a Gateway and
// returns the parsed config. Returns nil if the ConfigMap does not exist.
func (r *GatewayReconciler) getExistingRouteConfig(ctx context.Context, gw *gatewayv1.Gateway) (*proxy.Config, error) {
	cmName := apiv1.GatewayResourceName(gw)
	var cm corev1.ConfigMap
	if err := r.Get(ctx, types.NamespacedName{Name: cmName, Namespace: gw.Namespace}, &cm); err != nil {
		if client.IgnoreNotFound(err) == nil {
			return nil, nil
		}
		return nil, fmt.Errorf("getting route ConfigMap %s: %w", cmName, err)
	}
	data, ok := cm.Data[proxy.RouteConfigMapKey]
	if !ok {
		return nil, nil
	}
	var cfg proxy.Config
	if err := yaml.Unmarshal([]byte(data), &cfg); err != nil {
		return nil, fmt.Errorf("unmarshaling route config from ConfigMap %s: %w", cmName, err)
	}
	return &cfg, nil
}

// removeOwnerReferencesFromRouteConfigMap removes the Gateway's owner references
// from route ConfigMaps so they survive garbage collection when the Gateway is
// deleted with reconciliation disabled.
func (r *GatewayReconciler) removeOwnerReferencesFromRouteConfigMap(ctx context.Context, gw *gatewayv1.Gateway) ([]client.Object, error) {
	l := log.FromContext(ctx)
	var removed []client.Object
	matchLabels := client.MatchingLabels(apiv1.GatewayResourceLabels(gw.Name, apiv1.LabelAppComponentRoutes))

	var cmList corev1.ConfigMapList
	if err := r.List(ctx, &cmList, client.InNamespace(gw.Namespace), matchLabels); err != nil {
		return removed, fmt.Errorf("listing route ConfigMaps: %w", err)
	}
	for i := range cmList.Items {
		cm := &cmList.Items[i]
		cmKey := client.ObjectKeyFromObject(cm)
		if err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
			if err := r.Get(ctx, cmKey, cm); err != nil {
				return client.IgnoreNotFound(err)
			}
			cmPatch := client.MergeFromWithOptions(cm.DeepCopy(), client.MergeFromWithOptimisticLock{})
			if !removeOwnerRef(cm, gw.UID) {
				return nil
			}
			if err := r.Patch(ctx, cm, cmPatch); err != nil {
				return fmt.Errorf("patching ConfigMap %s: %w", cm.Name, err)
			}
			cm.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind(apiv1.KindConfigMap))
			removed = append(removed, cm)
			return nil
		}); err != nil {
			return removed, err
		}
		l.V(1).Info("Removed owner reference from route ConfigMap", "configmap", cmKey)
	}

	return removed, nil
}

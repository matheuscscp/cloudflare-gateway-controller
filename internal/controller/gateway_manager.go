// Copyright 2026 Matheus Pimenta.
// SPDX-License-Identifier: AGPL-3.0

package controller

import (
	"context"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
	gatewayv1beta1 "sigs.k8s.io/gateway-api/apis/v1beta1"

	apiv1 "github.com/matheuscscp/cloudflare-gateway-controller/api/v1"
	"github.com/matheuscscp/cloudflare-gateway-controller/internal/predicates"
)

func (r *GatewayReconciler) SetupWithManager(mgr ctrl.Manager) error {
	gatewayClassReadinessChangedPredicate := predicates.ConditionStatusChanged(
		apiv1.ConditionReady, func(obj client.Object) []metav1.Condition {
			if gc, ok := obj.(*gatewayv1.GatewayClass); ok {
				return gc.Status.Conditions
			}
			return nil
		})

	return ctrl.NewControllerManagedBy(mgr).
		For(&gatewayv1.Gateway{},
			builder.WithPredicates(predicates.Debug(apiv1.KindGateway, predicate.Or(
				predicate.GenerationChangedPredicate{},
				predicate.AnnotationChangedPredicate{})))).

		// Owned resources.
		Owns(&appsv1.Deployment{},
			builder.WithPredicates(predicates.Debug(apiv1.KindDeployment,
				predicate.ResourceVersionChangedPredicate{}))).
		Owns(&corev1.ServiceAccount{},
			builder.WithPredicates(predicates.Debug(apiv1.KindServiceAccount,
				predicate.ResourceVersionChangedPredicate{}))).
		Owns(&rbacv1.Role{},
			builder.WithPredicates(predicates.Debug(apiv1.KindRole,
				predicate.ResourceVersionChangedPredicate{}))).
		Owns(&rbacv1.RoleBinding{},
			builder.WithPredicates(predicates.Debug(apiv1.KindRoleBinding,
				predicate.ResourceVersionChangedPredicate{}))).
		WatchesMetadata(&corev1.Secret{},
			handler.EnqueueRequestForOwner(mgr.GetScheme(), mgr.GetRESTMapper(), &gatewayv1.Gateway{}, handler.OnlyControllerOwner()),
			builder.WithPredicates(predicates.Debug(apiv1.KindSecret,
				predicate.ResourceVersionChangedPredicate{}))).
		WatchesMetadata(&corev1.ConfigMap{},
			handler.EnqueueRequestForOwner(mgr.GetScheme(), mgr.GetRESTMapper(), &gatewayv1.Gateway{}, handler.OnlyControllerOwner()),
			builder.WithPredicates(predicates.Debug(apiv1.KindConfigMap,
				predicate.ResourceVersionChangedPredicate{}))).
		Watches(&corev1.ConfigMap{},
			handler.EnqueueRequestsFromMapFunc(r.mapConfigMapToGateway),
			builder.WithPredicates(predicates.Debug(apiv1.KindConfigMap,
				predicate.ResourceVersionChangedPredicate{}))).

		// Related resources.
		Watches(&gatewayv1.GatewayClass{},
			handler.EnqueueRequestsFromMapFunc(r.mapGatewayClassToGateway),
			builder.WithPredicates(predicates.Debug(apiv1.KindGatewayClass,
				gatewayClassReadinessChangedPredicate))).
		Watches(&gatewayv1.HTTPRoute{},
			handler.EnqueueRequestsFromMapFunc(mapHTTPRouteToGateway),
			builder.WithPredicates(predicates.Debug(apiv1.KindHTTPRoute,
				predicate.GenerationChangedPredicate{}))).
		Watches(&gatewayv1.GRPCRoute{},
			handler.EnqueueRequestsFromMapFunc(mapGRPCRouteToGateway),
			builder.WithPredicates(predicates.Debug(apiv1.KindGRPCRoute,
				predicate.GenerationChangedPredicate{}))).
		Watches(&gatewayv1beta1.ReferenceGrant{},
			handler.EnqueueRequestsFromMapFunc(r.mapReferenceGrantToGateway),
			builder.WithPredicates(predicates.Debug(apiv1.KindReferenceGrant,
				predicate.GenerationChangedPredicate{}))).
		Watches(&gatewayv1.BackendTLSPolicy{},
			handler.EnqueueRequestsFromMapFunc(r.mapBackendTLSPolicyToGateway),
			builder.WithPredicates(predicates.Debug(apiv1.KindBackendTLSPolicy,
				predicate.GenerationChangedPredicate{}))).
		Watches(&corev1.Service{},
			handler.EnqueueRequestsFromMapFunc(r.mapServiceToGateway),
			builder.WithPredicates(predicates.Debug(apiv1.KindService,
				predicate.ResourceVersionChangedPredicate{}))).
		Watches(&corev1.Namespace{},
			handler.EnqueueRequestsFromMapFunc(r.mapNamespaceToGateway),
			builder.WithPredicates(predicates.Debug(apiv1.KindNamespace,
				predicate.LabelChangedPredicate{}))).
		Watches(&apiv1.CloudflareGatewayParameters{},
			handler.EnqueueRequestsFromMapFunc(r.mapParametersToGateway),
			builder.WithPredicates(predicates.Debug(apiv1.KindCloudflareGatewayParameters,
				predicate.GenerationChangedPredicate{}))).
		Complete(r)
}

// mapHTTPRouteToGateway maps an HTTPRoute event to reconcile requests for its
// parent Gateways (from spec.parentRefs) and any Gateways that have existing
// status.parents entries managed by our controller. Including status.parents
// ensures that when a parentRef is removed, the old Gateway still reconciles
// and cleans up stale status entries.
func mapHTTPRouteToGateway(_ context.Context, obj client.Object) []reconcile.Request {
	route, ok := obj.(*gatewayv1.HTTPRoute)
	if !ok {
		return nil
	}
	seen := make(map[types.NamespacedName]struct{})
	var requests []reconcile.Request
	for _, ref := range route.Spec.ParentRefs {
		if ref.Group != nil && *ref.Group != gatewayv1.Group(gatewayv1.GroupName) {
			continue
		}
		if ref.Kind != nil && *ref.Kind != gatewayv1.Kind(apiv1.KindGateway) {
			continue
		}
		ns := route.Namespace
		if ref.Namespace != nil {
			ns = string(*ref.Namespace)
		}
		key := types.NamespacedName{Namespace: ns, Name: string(ref.Name)}
		if _, ok := seen[key]; !ok {
			seen[key] = struct{}{}
			requests = append(requests, reconcile.Request{NamespacedName: key})
		}
	}
	for _, s := range route.Status.Parents {
		if s.ControllerName != apiv1.ControllerName {
			continue
		}
		if s.ParentRef.Namespace == nil {
			continue
		}
		key := types.NamespacedName{
			Namespace: string(*s.ParentRef.Namespace),
			Name:      string(s.ParentRef.Name),
		}
		if _, ok := seen[key]; !ok {
			seen[key] = struct{}{}
			requests = append(requests, reconcile.Request{NamespacedName: key})
		}
	}
	return requests
}

// mapGRPCRouteToGateway maps a GRPCRoute event to reconcile requests for its
// parent Gateways (from spec.parentRefs) and any Gateways that have existing
// status.parents entries managed by our controller.
func mapGRPCRouteToGateway(_ context.Context, obj client.Object) []reconcile.Request {
	route, ok := obj.(*gatewayv1.GRPCRoute)
	if !ok {
		return nil
	}
	seen := make(map[types.NamespacedName]struct{})
	var requests []reconcile.Request
	for _, ref := range route.Spec.ParentRefs {
		if ref.Group != nil && *ref.Group != gatewayv1.Group(gatewayv1.GroupName) {
			continue
		}
		if ref.Kind != nil && *ref.Kind != gatewayv1.Kind(apiv1.KindGateway) {
			continue
		}
		ns := route.Namespace
		if ref.Namespace != nil {
			ns = string(*ref.Namespace)
		}
		key := types.NamespacedName{Namespace: ns, Name: string(ref.Name)}
		if _, ok := seen[key]; !ok {
			seen[key] = struct{}{}
			requests = append(requests, reconcile.Request{NamespacedName: key})
		}
	}
	for _, s := range route.Status.Parents {
		if s.ControllerName != apiv1.ControllerName {
			continue
		}
		if s.ParentRef.Namespace == nil {
			continue
		}
		key := types.NamespacedName{
			Namespace: string(*s.ParentRef.Namespace),
			Name:      string(s.ParentRef.Name),
		}
		if _, ok := seen[key]; !ok {
			seen[key] = struct{}{}
			requests = append(requests, reconcile.Request{NamespacedName: key})
		}
	}
	return requests
}

// mapGatewayClassToGateway maps a GatewayClass event to reconcile requests for
// all Gateways that reference it via spec.gatewayClassName.
func (r *GatewayReconciler) mapGatewayClassToGateway(ctx context.Context, obj client.Object) []reconcile.Request {
	var gateways gatewayv1.GatewayList
	if err := r.List(ctx, &gateways, client.MatchingFields{
		indexGatewayGatewayClassName: obj.GetName(),
	}); err != nil {
		log.FromContext(ctx).Error(err, "failed to list Gateways for GatewayClass")
		return nil
	}
	var requests []reconcile.Request
	for _, gw := range gateways.Items {
		requests = append(requests, reconcile.Request{
			NamespacedName: client.ObjectKeyFromObject(&gw),
		})
	}
	return requests
}

// appendRouteParentGateways appends reconcile requests for the parent Gateways
// of a route from its spec.parentRefs and existing status.parents entries.
func appendRouteParentGateways(
	seen map[types.NamespacedName]struct{},
	requests *[]reconcile.Request,
	refs []gatewayv1.ParentReference,
	statuses []gatewayv1.RouteParentStatus,
	defaultNS string,
) {
	for _, ref := range refs {
		if ref.Group != nil && *ref.Group != gatewayv1.Group(gatewayv1.GroupName) {
			continue
		}
		if ref.Kind != nil && *ref.Kind != gatewayv1.Kind(apiv1.KindGateway) {
			continue
		}
		ns := defaultNS
		if ref.Namespace != nil {
			ns = string(*ref.Namespace)
		}
		key := types.NamespacedName{Namespace: ns, Name: string(ref.Name)}
		if _, ok := seen[key]; !ok {
			seen[key] = struct{}{}
			*requests = append(*requests, reconcile.Request{NamespacedName: key})
		}
	}
	for _, s := range statuses {
		if s.ControllerName != apiv1.ControllerName || s.ParentRef.Namespace == nil {
			continue
		}
		key := types.NamespacedName{
			Namespace: string(*s.ParentRef.Namespace),
			Name:      string(s.ParentRef.Name),
		}
		if _, ok := seen[key]; !ok {
			seen[key] = struct{}{}
			*requests = append(*requests, reconcile.Request{NamespacedName: key})
		}
	}
}

// appendGatewaysForBackendService appends reconcile requests for Gateways whose
// attached routes reference the given backend Service (namespace/name).
func (r *GatewayReconciler) appendGatewaysForBackendService(
	ctx context.Context,
	backendServiceKey string,
	seen map[types.NamespacedName]struct{},
	requests *[]reconcile.Request,
) {
	var httpRoutes gatewayv1.HTTPRouteList
	if err := r.List(ctx, &httpRoutes, client.MatchingFields{
		indexHTTPRouteBackendService: backendServiceKey,
	}); err != nil {
		log.FromContext(ctx).Error(err, "failed to list HTTPRoutes for backend Service",
			"service", backendServiceKey)
	} else {
		for i := range httpRoutes.Items {
			route := &httpRoutes.Items[i]
			appendRouteParentGateways(seen, requests, route.Spec.ParentRefs, route.Status.Parents, route.Namespace)
		}
	}

	var grpcRoutes gatewayv1.GRPCRouteList
	if err := r.List(ctx, &grpcRoutes, client.MatchingFields{
		indexGRPCRouteBackendService: backendServiceKey,
	}); err != nil {
		log.FromContext(ctx).Error(err, "failed to list GRPCRoutes for backend Service",
			"service", backendServiceKey)
	} else {
		for i := range grpcRoutes.Items {
			route := &grpcRoutes.Items[i]
			appendRouteParentGateways(seen, requests, route.Spec.ParentRefs, route.Status.Parents, route.Namespace)
		}
	}
}

// appendGatewaysForPolicyTargets appends reconcile requests for Gateways whose
// routes reference Services targeted by the BackendTLSPolicy.
func (r *GatewayReconciler) appendGatewaysForPolicyTargets(
	ctx context.Context,
	policy *gatewayv1.BackendTLSPolicy,
	seen map[types.NamespacedName]struct{},
	requests *[]reconcile.Request,
) {
	for _, ref := range policy.Spec.TargetRefs {
		if !backendTLSPolicyTargetIsService(ref) {
			continue
		}
		indexKey := policy.Namespace + "/" + string(ref.Name)
		r.appendGatewaysForBackendService(ctx, indexKey, seen, requests)
	}
}

// mapBackendTLSPolicyToGateway maps a BackendTLSPolicy event to reconcile
// requests for Gateways whose routes reference a Service targeted by the
// policy.
func (r *GatewayReconciler) mapBackendTLSPolicyToGateway(ctx context.Context, obj client.Object) []reconcile.Request {
	policy, ok := obj.(*gatewayv1.BackendTLSPolicy)
	if !ok {
		return nil
	}

	seen := make(map[types.NamespacedName]struct{})
	var requests []reconcile.Request
	r.appendGatewaysForPolicyTargets(ctx, policy, seen, &requests)
	return requests
}

// mapConfigMapToGateway maps a ConfigMap event to reconcile requests for
// Gateways whose BackendTLSPolicies reference the ConfigMap as a CA source.
func (r *GatewayReconciler) mapConfigMapToGateway(ctx context.Context, obj client.Object) []reconcile.Request {
	cm, ok := obj.(*corev1.ConfigMap)
	if !ok {
		return nil
	}

	var policies gatewayv1.BackendTLSPolicyList
	if err := r.List(ctx, &policies, client.InNamespace(cm.Namespace)); err != nil {
		log.FromContext(ctx).Error(err, "failed to list BackendTLSPolicies for ConfigMap",
			"configmap", cm.Namespace+"/"+cm.Name)
		return nil
	}

	seen := make(map[types.NamespacedName]struct{})
	var requests []reconcile.Request
	for i := range policies.Items {
		policy := &policies.Items[i]
		if !backendTLSPolicyReferencesConfigMap(policy, cm.Name) {
			continue
		}
		r.appendGatewaysForPolicyTargets(ctx, policy, seen, &requests)
	}
	return requests
}

// backendTLSPolicyReferencesConfigMap reports whether the policy references
// the given ConfigMap in validation.caCertificateRefs.
func backendTLSPolicyReferencesConfigMap(policy *gatewayv1.BackendTLSPolicy, configMapName string) bool {
	for _, ref := range policy.Spec.Validation.CACertificateRefs {
		group := string(ref.Group)
		if (group == "" || group == apiv1.GroupCore) &&
			string(ref.Kind) == apiv1.KindConfigMap &&
			string(ref.Name) == configMapName {
			return true
		}
	}
	return false
}

// mapServiceToGateway maps a Service event to reconcile requests for Gateways
// whose routes reference the Service. This is needed because BackendTLSPolicy
// sectionName targets are Service port names, so Service port changes can
// change which policy applies to a backend port.
func (r *GatewayReconciler) mapServiceToGateway(ctx context.Context, obj client.Object) []reconcile.Request {
	service, ok := obj.(*corev1.Service)
	if !ok {
		return nil
	}
	seen := make(map[types.NamespacedName]struct{})
	var requests []reconcile.Request
	r.appendGatewaysForBackendService(ctx, service.Namespace+"/"+service.Name, seen, &requests)
	return requests
}

// mapReferenceGrantToGateway maps a ReferenceGrant event to reconcile requests
// for Gateways whose attached routes (HTTPRoute or GRPCRoute) have cross-namespace
// backend Service references affected by the grant. The grant's from entries
// combined with the grant's own namespace (where the Service lives) form exact
// index queries to find the affected routes, whose parentRefs yield the Gateways.
func (r *GatewayReconciler) mapReferenceGrantToGateway(ctx context.Context, obj client.Object) []reconcile.Request {
	grant, ok := obj.(*gatewayv1beta1.ReferenceGrant)
	if !ok {
		return nil
	}

	// Check if the grant's "to" entries include Services.
	serviceGranted := false
	for _, to := range grant.Spec.To {
		if (to.Group == "" || to.Group == apiv1.GroupCore) && to.Kind == gatewayv1beta1.Kind(apiv1.KindService) {
			serviceGranted = true
			break
		}
	}
	if !serviceGranted {
		return nil
	}

	// For each "from" entry with Kind=HTTPRoute or Kind=GRPCRoute, query the
	// index to find routes in that namespace with cross-namespace backends in
	// the grant's namespace, then collect their parent Gateways.
	seen := make(map[types.NamespacedName]struct{})
	var requests []reconcile.Request

	collectParentGateways := func(parentRefs []gatewayv1.ParentReference, routeNamespace string) {
		for _, ref := range parentRefs {
			if ref.Group != nil && *ref.Group != gatewayv1.Group(gatewayv1.GroupName) {
				continue
			}
			if ref.Kind != nil && *ref.Kind != gatewayv1.Kind(apiv1.KindGateway) {
				continue
			}
			ns := routeNamespace
			if ref.Namespace != nil {
				ns = string(*ref.Namespace)
			}
			key := types.NamespacedName{Namespace: ns, Name: string(ref.Name)}
			if _, ok := seen[key]; !ok {
				seen[key] = struct{}{}
				requests = append(requests, reconcile.Request{NamespacedName: key})
			}
		}
	}

	for _, from := range grant.Spec.From {
		if from.Group != gatewayv1beta1.Group(gatewayv1.GroupName) {
			continue
		}
		indexKey := string(from.Namespace) + "/" + grant.Namespace

		switch string(from.Kind) {
		case apiv1.KindHTTPRoute:
			var routes gatewayv1.HTTPRouteList
			if err := r.List(ctx, &routes, client.MatchingFields{
				indexHTTPRouteBackendServiceNS: indexKey,
			}); err != nil {
				log.FromContext(ctx).Error(err, "failed to list HTTPRoutes for ReferenceGrant",
					"fromNamespace", from.Namespace, "grantNamespace", grant.Namespace)
				continue
			}
			for i := range routes.Items {
				collectParentGateways(routes.Items[i].Spec.ParentRefs, routes.Items[i].Namespace)
			}
		case apiv1.KindGRPCRoute:
			var routes gatewayv1.GRPCRouteList
			if err := r.List(ctx, &routes, client.MatchingFields{
				indexGRPCRouteBackendServiceNS: indexKey,
			}); err != nil {
				log.FromContext(ctx).Error(err, "failed to list GRPCRoutes for ReferenceGrant",
					"fromNamespace", from.Namespace, "grantNamespace", grant.Namespace)
				continue
			}
			for i := range routes.Items {
				collectParentGateways(routes.Items[i].Spec.ParentRefs, routes.Items[i].Namespace)
			}
		}
	}
	return requests
}

// mapNamespaceToGateway maps a Namespace event to reconcile requests for
// Gateways that use allowedRoutes with from=Selector on any listener whose
// selector matches the Namespace's labels.
func (r *GatewayReconciler) mapNamespaceToGateway(ctx context.Context, obj client.Object) []reconcile.Request {
	var gateways gatewayv1.GatewayList
	if err := r.List(ctx, &gateways, client.MatchingFields{
		indexGatewayNamespaceSelector: "true",
	}); err != nil {
		log.FromContext(ctx).Error(err, "failed to list Gateways for Namespace")
		return nil
	}
	nsLabels := labels.Set(obj.GetLabels())
	var requests []reconcile.Request
	for _, gw := range gateways.Items {
		for _, l := range gw.Spec.Listeners {
			if l.AllowedRoutes == nil || l.AllowedRoutes.Namespaces == nil ||
				l.AllowedRoutes.Namespaces.From == nil || *l.AllowedRoutes.Namespaces.From != gatewayv1.NamespacesFromSelector {
				continue
			}
			sel, err := metav1.LabelSelectorAsSelector(l.AllowedRoutes.Namespaces.Selector)
			if err != nil {
				continue
			}
			if sel.Matches(nsLabels) {
				requests = append(requests, reconcile.Request{
					NamespacedName: client.ObjectKeyFromObject(&gw),
				})
				break
			}
		}
	}
	return requests
}

// mapParametersToGateway maps a CloudflareGatewayParameters event to reconcile
// requests for Gateways whose infrastructure.parametersRef references it.
func (r *GatewayReconciler) mapParametersToGateway(ctx context.Context, obj client.Object) []reconcile.Request {
	var gateways gatewayv1.GatewayList
	if err := r.List(ctx, &gateways, client.InNamespace(obj.GetNamespace()), client.MatchingFields{
		indexGatewayInfrastructureParametersRef: obj.GetName(),
	}); err != nil {
		log.FromContext(ctx).Error(err, "failed to list Gateways for CloudflareGatewayParameters")
		return nil
	}
	var requests []reconcile.Request
	for _, gw := range gateways.Items {
		requests = append(requests, reconcile.Request{
			NamespacedName: client.ObjectKeyFromObject(&gw),
		})
	}
	return requests
}

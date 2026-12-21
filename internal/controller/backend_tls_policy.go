// Copyright 2026 Matheus Pimenta.
// SPDX-License-Identifier: AGPL-3.0

package controller

import (
	"context"
	"fmt"

	cryptov1 "github.com/fluxcd/pkg/apis/crypto/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	apiv1 "github.com/matheuscscp/cloudflare-gateway-controller/api/v1"
)

// resolveBackendSPIFFEIDs returns the expected SPIFFE IDs for a Service port
// from its BackendTLSPolicy, if any. The returned slice is nil when no
// BackendTLSPolicy targets the Service port.
//
// A policy targetRef without a sectionName targets the whole Service and
// applies to every port. A targetRef with a sectionName targets the named
// Service port, matching the backend reference's numeric port against the
// Service port with that name. A policy targeting a specific port takes
// precedence over one targeting the whole Service; policies targeting the same
// target and section follow Gateway API precedence (oldest first, then
// namespace/name).
func resolveBackendSPIFFEIDs(ctx context.Context, r client.Reader, namespace, serviceName string, port int32) ([]string, error) {
	var policies gatewayv1.BackendTLSPolicyList
	if err := r.List(ctx, &policies, client.InNamespace(namespace)); err != nil {
		return nil, fmt.Errorf("listing BackendTLSPolicies in namespace %q: %w", namespace, err)
	}

	var selectedSection, selectedWhole *gatewayv1.BackendTLSPolicy
	var service *corev1.Service
	var serviceLoaded bool
	loadService := func() error {
		if serviceLoaded {
			return nil
		}
		serviceLoaded = true
		var svc corev1.Service
		if err := r.Get(ctx, types.NamespacedName{Namespace: namespace, Name: serviceName}, &svc); err != nil {
			if apierrors.IsNotFound(err) {
				return nil
			}
			return fmt.Errorf("getting Service %s/%s for BackendTLSPolicy: %w", namespace, serviceName, err)
		}
		service = &svc
		return nil
	}

	for i := range policies.Items {
		policy := &policies.Items[i]
		matchesSection := false
		matchesWhole := false
		for _, ref := range policy.Spec.TargetRefs {
			if !backendTLSPolicyTargetsService(ref, serviceName) {
				continue
			}
			sectionName := ""
			if ref.SectionName != nil {
				sectionName = string(*ref.SectionName)
			}
			if sectionName == "" {
				matchesWhole = true
				continue
			}
			if err := loadService(); err != nil {
				return nil, err
			}
			if service == nil {
				continue
			}
			for _, servicePort := range service.Spec.Ports {
				if servicePort.Name == sectionName && servicePort.Port == port {
					matchesSection = true
					break
				}
			}
		}
		if matchesSection {
			if selectedSection == nil || backendTLSPolicyPrecedes(policy, selectedSection) {
				selectedSection = policy
			}
		}
		if matchesWhole {
			if selectedWhole == nil || backendTLSPolicyPrecedes(policy, selectedWhole) {
				selectedWhole = policy
			}
		}
	}

	selected := selectedSection
	if selected == nil {
		selected = selectedWhole
	}
	if selected == nil {
		return nil, nil
	}

	spiffeIDs, err := backendTLSPolicySPIFFEIDs(selected)
	if err != nil {
		return nil, fmt.Errorf("BackendTLSPolicy %s/%s: %w", selected.Namespace, selected.Name, err)
	}
	return spiffeIDs, nil
}

// backendTLSPolicyTargetsService reports whether the policy targetRef selects
// the given Service.
func backendTLSPolicyTargetsService(ref gatewayv1.LocalPolicyTargetReferenceWithSectionName, serviceName string) bool {
	return backendTLSPolicyTargetIsService(ref) && string(ref.Name) == serviceName
}

// backendTLSPolicyTargetIsService reports whether the policy targetRef targets
// a core Service.
func backendTLSPolicyTargetIsService(ref gatewayv1.LocalPolicyTargetReferenceWithSectionName) bool {
	group := string(ref.Group)
	if group != "" && group != apiv1.GroupCore {
		return false
	}
	return string(ref.Kind) == apiv1.KindService
}

// backendTLSPolicyPrecedes reports whether a takes precedence over b for the
// same target. The oldest policy wins; ties are broken deterministically by
// namespace/name.
func backendTLSPolicyPrecedes(a, b *gatewayv1.BackendTLSPolicy) bool {
	if !a.CreationTimestamp.Time.Equal(b.CreationTimestamp.Time) {
		return a.CreationTimestamp.Time.Before(b.CreationTimestamp.Time)
	}
	return a.Namespace+"/"+a.Name < b.Namespace+"/"+b.Name
}

// backendTLSPolicySPIFFEIDs validates a BackendTLSPolicy for SPIFFE mTLS and
// returns the expected backend SPIFFE IDs from its URI subjectAltNames.
//
// The policy must select the SPIFFE Workload API trust bundle through
// wellKnownCACertificates. The required validation.hostname is intentionally
// ignored: SPIFFE ID verification replaces hostname verification and no SNI is
// sent to the backend.
func backendTLSPolicySPIFFEIDs(policy *gatewayv1.BackendTLSPolicy) ([]string, error) {
	v := policy.Spec.Validation
	if len(v.CACertificateRefs) > 0 {
		return nil, reconcile.TerminalError(fmt.Errorf(
			"validation.caCertificateRefs is not supported; use wellKnownCACertificates: %s",
			apiv1.WellKnownCACertificatesSPIFFE))
	}
	if v.WellKnownCACertificates == nil || *v.WellKnownCACertificates != apiv1.WellKnownCACertificatesSPIFFE {
		return nil, reconcile.TerminalError(fmt.Errorf(
			"validation.wellKnownCACertificates must be %q for SPIFFE mTLS",
			apiv1.WellKnownCACertificatesSPIFFE))
	}
	if len(v.SubjectAltNames) == 0 {
		return nil, reconcile.TerminalError(fmt.Errorf(
			"validation.subjectAltNames must include at least one URI SPIFFE ID"))
	}

	ids := make([]string, 0, len(v.SubjectAltNames))
	for i, san := range v.SubjectAltNames {
		if san.Type != gatewayv1.URISubjectAltNameType {
			return nil, reconcile.TerminalError(fmt.Errorf(
				"validation.subjectAltNames[%d].type must be URI for SPIFFE mTLS", i))
		}
		value := string(san.URI)
		if _, err := cryptov1.ParseSPIFFEID(value); err != nil {
			return nil, reconcile.TerminalError(fmt.Errorf(
				"validation.subjectAltNames[%d].uri %q is not a valid SPIFFE peer: %w",
				i, san.URI, err))
		}
		ids = append(ids, value)
	}
	return ids, nil
}

// Copyright 2026 Matheus Pimenta.
// SPDX-License-Identifier: AGPL-3.0

package controller

import (
	"context"
	"fmt"

	cryptov1 "github.com/fluxcd/pkg/apis/crypto/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	apiv1 "github.com/matheuscscp/cloudflare-gateway-controller/api/v1"
)

// resolveBackendSPIFFEIDs returns the expected SPIFFE IDs for a Service from
// its BackendTLSPolicy, if any. The returned slice is nil when no
// BackendTLSPolicy targets the Service.
func resolveBackendSPIFFEIDs(ctx context.Context, r client.Reader, namespace, serviceName string) ([]string, error) {
	var policies gatewayv1.BackendTLSPolicyList
	if err := r.List(ctx, &policies, client.InNamespace(namespace)); err != nil {
		return nil, fmt.Errorf("listing BackendTLSPolicies in namespace %q: %w", namespace, err)
	}

	var selected *gatewayv1.BackendTLSPolicy
	for i := range policies.Items {
		policy := &policies.Items[i]
		if !backendTLSPolicyTargetsService(policy, serviceName) {
			continue
		}
		if selected == nil || backendTLSPolicyPrecedes(policy, selected) {
			selected = policy
		}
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

// backendTLSPolicyTargetsService reports whether the policy has a targetRef
// selecting the given Service as a whole. Policies targeting a specific
// Service section (port name) are ignored because the reverse proxy forwards
// to the Service by port number.
func backendTLSPolicyTargetsService(policy *gatewayv1.BackendTLSPolicy, serviceName string) bool {
	for _, ref := range policy.Spec.TargetRefs {
		if ref.SectionName != nil && *ref.SectionName != "" {
			continue
		}
		group := string(ref.Group)
		if group != "" && group != apiv1.GroupCore {
			continue
		}
		if string(ref.Kind) != apiv1.KindService {
			continue
		}
		if string(ref.Name) == serviceName {
			return true
		}
	}
	return false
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

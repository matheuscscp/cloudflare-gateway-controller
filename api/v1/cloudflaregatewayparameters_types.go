// Copyright 2026 Matheus Pimenta.
// SPDX-License-Identifier: AGPL-3.0

package v1

import (
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// +kubebuilder:object:root=true
// +kubebuilder:resource:shortName=cgp

// CloudflareGatewayParameters provides typed configuration for Gateways
// managed by this controller. It can be referenced via
// infrastructure.parametersRef from a Gateway.
type CloudflareGatewayParameters struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              CloudflareGatewayParametersSpec `json:"spec,omitempty"`
}

// CloudflareGatewayParametersSpec defines the desired configuration.
type CloudflareGatewayParametersSpec struct {
	// SecretRef references a Secret in the same namespace containing
	// CLOUDFLARE_API_TOKEN and CLOUDFLARE_ACCOUNT_ID.
	// +optional
	SecretRef *SecretRef `json:"secretRef,omitempty"`

	// DNS configures DNS CNAME record management. When absent, DNS
	// management is enabled for all hostnames in attached HTTPRoutes
	// (each hostname's zone is resolved dynamically via the Cloudflare
	// API). Set dns.zones to restrict management to specific zones, or
	// set dns.zones to an empty list to disable DNS management entirely.
	// +optional
	DNS *DNSConfig `json:"dns,omitempty"`

	// Tunnel configures Cloudflare tunnel settings.
	// +optional
	Tunnel *TunnelConfig `json:"tunnel,omitempty"`
}

// SecretRef is a reference to a Secret in the same namespace.
type SecretRef struct {
	// Name of the Secret.
	Name string `json:"name"`
}

// DNSConfig configures DNS CNAME record management.
//
// By default (when this field is absent from the spec), DNS management is
// enabled for ALL hostnames in attached HTTPRoutes — each hostname's zone
// is resolved dynamically via the Cloudflare API.
//
// Set this field with a non-empty zones list to restrict DNS management to
// hostnames that are single-level subdomains of the listed zones.
//
// Set this field with an empty zones list (dns.zones: []) to explicitly
// disable DNS management.
type DNSConfig struct {
	// Zones restricts DNS CNAME management to hostnames matching these
	// zones. When empty, DNS management is disabled. When this field is
	// absent (i.e. the entire dns object is omitted), DNS management is
	// enabled for all hostnames.
	// +kubebuilder:validation:MaxItems=128
	Zones []DNSZoneConfig `json:"zones"`
}

// DNSZoneConfig identifies a Cloudflare DNS zone.
type DNSZoneConfig struct {
	// Name is the DNS zone name (e.g. "example.com").
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name"`
}

// TokenConfig configures tunnel token management.
//
// Token rotation is enabled by default even when this field is absent
// from the spec or when the rotation sub-field is absent. The default
// schedule is every Thursday at 6 PM America/Los_Angeles time.
// To disable automatic rotation, set rotation.enabled to false explicitly.
//
// On-demand rotation can always be triggered via
// "cfgwctl rotate gateway token", regardless of this configuration.
type TokenConfig struct {
	// Rotation configures automatic token rotation. When absent, rotation
	// is enabled with the default schedule (every Thursday at 6 PM
	// America/Los_Angeles time). Set rotation.enabled to false to disable
	// automatic rotation.
	// +optional
	Rotation *TokenRotationConfig `json:"rotation,omitempty"`
}

// TokenRotationSchedule defines a cron-based schedule for token rotation.
type TokenRotationSchedule struct {
	// Cron is a cron expression defining when token rotation should occur.
	// Uses standard 5-field cron syntax (minute, hour, day-of-month, month,
	// day-of-week). For example, "0 18 * * 4" means every Thursday at 6 PM.
	// +required
	Cron string `json:"cron"`

	// TimeZone is the IANA time zone name for the cron schedule.
	// Defaults to UTC when absent.
	// +optional
	TimeZone string `json:"timeZone,omitempty"`
}

// TokenRotationConfig configures automatic tunnel token rotation.
//
// When this struct is present (even if all fields are omitted), automatic
// rotation is enabled unless explicitly disabled via enabled: false.
type TokenRotationConfig struct {
	// Enabled controls whether automatic token rotation is active.
	// When absent, defaults to true (rotation is on). Set to false to
	// disable automatic rotation. Even when disabled, on-demand rotation
	// via "cfgwctl rotate gateway token" still works.
	// +optional
	Enabled *bool `json:"enabled,omitempty"`

	// Schedule defines the cron-based schedule for automatic token rotation.
	// When absent, the default schedule is every Thursday at 6 PM
	// America/Los_Angeles time ("0 18 * * 4").
	// +optional
	Schedule *TokenRotationSchedule `json:"schedule,omitempty"`
}

// TunnelConfig configures Cloudflare tunnel settings.
//
// +kubebuilder:validation:XValidation:rule="!has(self.replicas) || self.replicas.all(r, self.replicas.exists_one(s, s.name == r.name))",message="replica names must be unique"
type TunnelConfig struct {
	// MinReadySeconds is the minimum number of seconds a newly created tunnel
	// pod must be Ready before the Deployment controller considers it Available
	// and terminates the old pod during a rolling update.
	//
	// Defaults to 600 (10 minutes) when absent. This matches the Cloudflare
	// recommendation for rotating tunnel tokens without service disruption:
	// https://developers.cloudflare.com/cloudflare-one/networks/connectors/cloudflare-tunnel/configure-tunnels/remote-tunnel-permissions/#rotate-a-token-without-service-disruption
	//
	// The controller sets progressDeadlineSeconds to minReadySeconds + 60,
	// so Kubernetes will report ProgressDeadlineExceeded if the new pod
	// does not become Ready within that window.
	//
	// In practice, lower values work well. The project's own e2e test
	// performs a rolling update across 3 Deployments with minReadySeconds=30
	// and zero traffic disruption.
	// +optional
	// +kubebuilder:validation:Minimum=0
	MinReadySeconds *int32 `json:"minReadySeconds,omitempty"`

	// Token configures tunnel token management.
	// +optional
	Token *TokenConfig `json:"token,omitempty"`

	// Resources configures compute resource requirements for the tunnel container.
	// When absent, the controller uses defaults (requests: 50m CPU, 64Mi
	// memory; limits: 500m CPU, 256Mi memory). When set, replaces defaults.
	// +optional
	Resources *corev1.ResourceRequirements `json:"resources,omitempty"`

	// Autoscaling configures vertical autoscaling for the tunnel container.
	// +optional
	Autoscaling *AutoscalingConfig `json:"autoscaling,omitempty"`

	// SPIFFE configures SPIFFE Workload API integration for tunnel pods.
	// When set, tunnel pods get access to the Workload API and can use
	// SPIFFE mTLS when connecting to backends with an explicit SPIFFE ID.
	// +optional
	SPIFFE *SPIFFEConfig `json:"spiffe,omitempty"`

	// Patches are RFC 6902 JSON Patch operations applied to the
	// tunnel Deployment. Patches run after the controller builds the
	// base Deployment but before replica placement fields (affinity,
	// zone, nodeSelector) are applied on top. Replica placement always
	// takes priority over user patches.
	//
	// Patch errors are terminal — the controller stops retrying until the
	// CloudflareGatewayParameters resource is updated.
	// +optional
	Patches []JSONPatchOperation `json:"patches,omitempty"`

	// Replicas configures multiple replicas of the tunnel pods for high
	// availability. There are no guarantees about how requests coming
	// from Cloudflare will be distributed among replicas, but the
	// reverse proxy can improve load balancing when proxying to backend
	// Services by leveraging either kube-proxy or a service mesh.
	//
	// When absent (nil), the controller creates a single replica named "primary".
	// When explicitly empty ([]), no Deployments are created (scale to zero).
	// When non-empty, each entry creates a separate Deployment.
	// +optional
	// +kubebuilder:validation:MaxItems=128
	Replicas []ReplicaConfig `json:"replicas"`
}

// JSONPatchOperation represents a single RFC 6902 JSON Patch operation.
type JSONPatchOperation struct {
	// Op is the patch operation.
	// +kubebuilder:validation:Enum=add;remove;replace;move;copy;test
	Op string `json:"op"`

	// Path is the JSON Pointer path for the operation.
	Path string `json:"path"`

	// From is the source path for move and copy operations.
	// +optional
	From string `json:"from,omitempty"`

	// Value is the value to use for add, replace, and test operations.
	// +optional
	Value *apiextensionsv1.JSON `json:"value,omitempty"`
}

// AutoscalingConfig configures vertical autoscaling for a container.
type AutoscalingConfig struct {
	// Enabled controls whether VPA recommendations are produced and
	// applied for this container. Defaults to false.
	Enabled bool `json:"enabled"`

	// MinAllowed specifies the minimum amount of resources that will be
	// recommended for the container. The default is no minimum.
	// +optional
	MinAllowed corev1.ResourceList `json:"minAllowed,omitempty"`

	// MaxAllowed specifies the maximum amount of resources that will be
	// recommended for the container. The default is no maximum.
	// +optional
	MaxAllowed corev1.ResourceList `json:"maxAllowed,omitempty"`

	// ControlledResources specifies which resource types are subject to
	// autoscaling. Allowed values are "cpu" and "memory". The default
	// is both cpu and memory.
	// +optional
	ControlledResources []corev1.ResourceName `json:"controlledResources,omitempty"`

	// ControlledValues specifies which resource values are subject to
	// autoscaling. Allowed values are "RequestsAndLimits" and
	// "RequestsOnly". The default is "RequestsAndLimits".
	// +optional
	// +kubebuilder:validation:Enum=RequestsAndLimits;RequestsOnly
	ControlledValues *string `json:"controlledValues,omitempty"`
}

// ReplicaConfig configures a single replica of the tunnel pods.
//
// +kubebuilder:validation:XValidation:rule="!(has(self.zone) && has(self.affinity))",message="zone and affinity are mutually exclusive"
type ReplicaConfig struct {
	// Name identifies this replica.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([a-z0-9-]*[a-z0-9])?$`
	Name string `json:"name"`

	// Zone is shorthand for topology.kubernetes.io/zone node affinity.
	// +optional
	// +kubebuilder:validation:MinLength=1
	Zone string `json:"zone,omitempty"`

	// NodeSelector is a map of label key-value pairs for node selection.
	// +optional
	NodeSelector map[string]string `json:"nodeSelector,omitempty"`

	// Affinity is a full Kubernetes affinity spec for pod placement.
	// +optional
	Affinity *corev1.Affinity `json:"affinity,omitempty"`
}

// SPIFFEConfig configures SPIFFE Workload API integration for tunnel pods.
type SPIFFEConfig struct {
	// WorkloadAPI configures access to the SPIFFE Workload API.
	WorkloadAPI SPIFFEWorkloadAPIConfig `json:"workloadAPI"`
}

// SPIFFEWorkloadAPIConfig configures access to the SPIFFE Workload API.
//
// The endpoint is exported to tunnel pods as the SPIFFE_ENDPOINT_SOCKET
// environment variable. When csiDriver is set, the controller attaches a
// read-only CSI volume using that driver and mounts it at
// /spiffe-workload-api. In this case the endpoint must be a Unix socket
// under /spiffe-workload-api/ and must not contain ".." path segments.
//
// +kubebuilder:validation:XValidation:rule="!has(self.csiDriver) || (self.endpoint.startsWith('unix:///spiffe-workload-api/') && !self.endpoint.matches('(^|/)[.][.](/|$)'))",message="endpoint must be a unix socket under /spiffe-workload-api/ without '..' path segments when csiDriver is set"
type SPIFFEWorkloadAPIConfig struct {
	// Endpoint is the SPIFFE Workload API endpoint.
	// It may be a Unix socket URI (e.g. unix:///spiffe-workload-api/spire-agent.sock)
	// or a TCP endpoint URI (e.g. tcp://127.0.0.1:8081).
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=1024
	Endpoint string `json:"endpoint"`

	// CSIDriver is the name of the CSI driver that provides the SPIFFE
	// Workload API socket. When set, the controller mounts a read-only
	// CSI volume using this driver at /spiffe-workload-api.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
	CSIDriver string `json:"csiDriver,omitempty"`
}

// DefaultMinReadySeconds is the default MinReadySeconds for tunnel Deployments.
const DefaultMinReadySeconds int32 = 600

// +kubebuilder:object:root=true

// CloudflareGatewayParametersList contains a list of CloudflareGatewayParameters.
type CloudflareGatewayParametersList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []CloudflareGatewayParameters `json:"items"`
}

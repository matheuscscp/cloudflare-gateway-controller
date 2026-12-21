# GRPCRoute

The controller processes **GRPCRoute** resources attached to managed Gateways
and sets conditions on `.status.parents` entries with
`.controllerName: cloudflare-gateway-controller.io/controller`.

This document covers only the conditions set by this controller. For the full
GRPCRoute spec, see the
[Gateway API documentation](https://gateway-api.sigs.k8s.io/api-types/grpcroute/).

## Example

The following example shows a GRPCRoute that routes gRPC traffic for
`app.example.com` to a backend Service:

```yaml
apiVersion: gateway.networking.k8s.io/v1
kind: GRPCRoute
metadata:
  name: my-grpc-route
  namespace: default
spec:
  parentRefs:
    - name: my-gateway
  hostnames:
    - "app.example.com"
  rules:
    - backendRefs:
        - name: my-grpc-service
          port: 9090
```

When DNS is configured in the [CloudflareGatewayParameters](CloudflareGatewayParameters.md),
the controller creates CNAME records for each hostname in the GRPCRoute.

An HTTPRoute and a GRPCRoute can share the same hostname on the same Gateway.
The embedded reverse proxy distinguishes between them using the `Content-Type`
header (`application/grpc` for gRPC). gRPC traffic is forwarded to backends
using HTTP/2 cleartext (h2c).

## Validations

The controller validates each GRPCRoute on every reconciliation. If any
validation fails, the GRPCRoute is rejected with `Accepted=False/UnsupportedValue`.

### Unsupported fields

The following fields are not supported and must not be set:

- `spec.parentRefs[*].port`
- `spec.rules[*].filters`
- `spec.rules[*].backendRefs[*].filters`

### Match rules

- Method matches support `Exact` and `RegularExpression`, with service and/or
  method specified.
- Regular expressions use Go's RE2 syntax and are matched against the entire
  service and/or method value (case-sensitive), not as a substring search.
  Invalid patterns cause the route to be rejected with
  `Accepted=False/UnsupportedValue`.
- Header matches (`spec.rules[*].matches[*].headers`) support `Exact` and
  `RegularExpression`; header names are matched case-insensitively and values
  case-sensitively.
- All matches in `spec.rules[*].matches` are ORed; method and header conditions
  within one match are ANDed.
- If no matches are specified, every gRPC request matches the rule.
- Match precedence for gRPC routes prioritizes service specificity, then
  method specificity, then number of header matches. Ties keep the existing
  first-route order.

### Backend references

- At least one `backendRef` per rule is required.
- Only `core` `Service` backends are supported. Other `group`/`kind`
  combinations (e.g. custom backend resources) are rejected.
- Multiple `backendRefs` in a single rule are supported. The embedded reverse
  proxy distributes requests across backends according to their `weight` fields
  (traffic splitting).
- Cross-namespace `backendRefs` must be allowed by a [ReferenceGrant](ReferenceGrant.md).
  Without one, the GRPCRoute is accepted but the condition
  `ResolvedRefs=False/RefNotPermitted` is set.
- A [BackendTLSPolicy](BackendTLSPolicy.md) targeting a backend Service
  switches connections to that backend to TLS with standard TLS or SPIFFE
  mTLS according to the policy validation configuration (gRPC uses HTTP/2 over
  TLS).

### Session persistence

Session persistence pins a client to the same backend across requests. The
configuration is the same as for [HTTPRoute](HTTPRoute.md#session-persistence).

Gateway API v1.6 removed `sessionPersistence.idleTimeout`; the controller no
longer exposes idle timeout through GRPCRoute.

### Namespace restrictions

The GRPCRoute must be in a namespace allowed by the Gateway's listener
`allowedRoutes` configuration. Routes from disallowed namespaces are
rejected with `Accepted=False/NotAllowedByListeners`.

## GRPCRoute Status

### Conditions

A GRPCRoute enters various states during its lifecycle, reflected as Kubernetes
Conditions on each `.status.parents` entry. It can be
[accepted](#accepted-grpcroute), have its
[references resolved](#resolved-refs),
have [DNS records applied](#dns-records-applied), or be
[ready](#ready-grpcroute).

#### Accepted GRPCRoute

Standard Gateway API condition. The controller marks a GRPCRoute as _accepted_
when it passes validation.

When the GRPCRoute is accepted:

- `type: Accepted`
- `status: "True"`
- `reason: Accepted`

When the GRPCRoute is not accepted:

- `type: Accepted`
- `status: "False"`
- `reason: NotAllowedByListeners | UnsupportedValue`

Reasons for rejection:

- `NotAllowedByListeners`: The GRPCRoute is in a namespace not allowed by the
  Gateway's listener `allowedRoutes`.
- `UnsupportedValue`: The GRPCRoute uses unsupported features (e.g. unsupported
  match types, filters, or backendRef kinds), has hostname/path conflicts with
  another route on the same Gateway, or has a managed DNS hostname whose CNAME
  already points to another Gateway's tunnel.

#### Resolved refs

Standard Gateway API condition. The controller reports whether all `backendRef`
references could be resolved.

When all references are resolved:

- `type: ResolvedRefs`
- `status: "True"`
- `reason: ResolvedRefs`

When a reference cannot be resolved:

- `type: ResolvedRefs`
- `status: "False"`
- `reason: RefNotPermitted`

The `RefNotPermitted` reason indicates a cross-namespace backendRef is not
permitted by a [ReferenceGrant](ReferenceGrant.md).

#### DNS records applied

Custom condition, not part of the Gateway API spec. Reports whether DNS CNAME
records have been applied for the route's hostnames. This condition is only
present when DNS management is enabled (see
[CloudflareGatewayParameters](CloudflareGatewayParameters.md) for configuration
details).

When DNS records are applied successfully:

- `type: DNSRecordsApplied`
- `status: "True"`
- `reason: ReconciliationSucceeded`

In all-hostnames mode (default), the `message` lists all applied hostnames. In
specific-zones mode, the `message` lists applied and skipped hostnames.

When DNS record creation or update fails:

- `type: DNSRecordsApplied`
- `status: "Unknown"`
- `reason: ProgressingWithRetry`

This condition is removed from the status when DNS is disabled.

#### Ready GRPCRoute

Custom condition, not part of the Gateway API spec.
[kstatus](https://github.com/kubernetes-sigs/cli-utils/blob/master/pkg/kstatus/README.md)-compatible
condition. This condition starts from the parent Gateway's `Ready` value but may
be downgraded to `Unknown`/`ProgressingWithRetry` when the Gateway is ready but
a DNS error occurred for this route's hostnames.

When the Gateway is ready and DNS records (if configured) applied successfully:

- `type: Ready`
- `status: "True"`
- `reason: ReconciliationSucceeded`

When the Gateway has a terminal failure:

- `type: Ready`
- `status: "False"`
- `reason: ReconciliationFailed`

When the Gateway is waiting for the Deployment:

- `type: Ready`
- `status: "Unknown"`
- `reason: Progressing`

When the Gateway is retrying after transient errors, or the Gateway is ready
but a DNS error occurred for this route:

- `type: Ready`
- `status: "Unknown"`
- `reason: ProgressingWithRetry`

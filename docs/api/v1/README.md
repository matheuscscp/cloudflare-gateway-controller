# API Reference (v1)

This directory documents the Kubernetes resources managed by
cloudflare-gateway-controller.

## Gateway API resources

These are standard [Gateway API](https://gateway-api.sigs.k8s.io/) resources.
The documentation here covers the behavior specific to this controller,
annotations, conditions, and the references it checks.

- [GatewayClass](GatewayClass.md) — Cluster-scoped resource that identifies
  this controller and optionally references a default credentials Secret.
- [Gateway](Gateway.md) — Manages a Cloudflare tunnel and its associated
  Kubernetes resources. Supports reconciliation control, on-demand
  reconciliation, and on-demand token rotation via annotations.
- [HTTPRoute](HTTPRoute.md) — Routes HTTP traffic to backend Services by hostname
  and path. Supports traffic splitting, session persistence, DNS CNAME
  management, backend TLS (standard TLS or SPIFFE mTLS) via BackendTLSPolicy,
  and a Kubernetes OIDC discovery virtual service.
- [GRPCRoute](GRPCRoute.md) — Routes gRPC traffic to backend Services by
  hostname. Supports traffic splitting, session persistence, DNS CNAME
  management, and backend TLS (standard TLS or SPIFFE mTLS) via BackendTLSPolicy.
- [BackendTLSPolicy](BackendTLSPolicy.md) — Configures standard TLS or SPIFFE
  mTLS with an explicit expected backend identity for a backend Service.
- [ReferenceGrant](ReferenceGrant.md) — Authorizes cross-namespace backend
  Service references from routes and Gateway default credentials references.

## Custom resources

These are CRDs defined by this controller.

- [CloudflareGatewayParameters](CloudflareGatewayParameters.md) — Optional
  typed configuration for a Gateway: credentials, DNS zones, tunnel replicas,
  patches, container resources, autoscaling, token rotation, and health checking.
- [CloudflareGatewayStatus](CloudflareGatewayStatus.md) — Read-only
  observability resource that mirrors Gateway conditions and tracks tunnel
  info, managed resource inventory, and token rotation timestamps.

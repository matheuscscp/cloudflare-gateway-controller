# HTTPRoute

The controller processes **HTTPRoute** resources attached to managed Gateways
and sets conditions on `.status.parents` entries with
`.controllerName: cloudflare-gateway-controller.io/controller`.

This document covers only the conditions set by this controller. For the full
HTTPRoute spec, see the
[Gateway API documentation](https://gateway-api.sigs.k8s.io/api-types/httproute/).

## Example

The following example shows an HTTPRoute that routes traffic for
`app.example.com` to a backend Service:

```yaml
apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata:
  name: my-route
  namespace: default
spec:
  parentRefs:
    - name: my-gateway
  hostnames:
    - "app.example.com"
  rules:
    - backendRefs:
        - name: my-backend
          port: 80
```

When DNS is configured in the [CloudflareGatewayParameters](CloudflareGatewayParameters.md),
the controller creates CNAME records for each hostname in the HTTPRoute.

## Validations

The controller validates each HTTPRoute on every reconciliation. If any
validation fails, the HTTPRoute is rejected with `Accepted=False/UnsupportedValue`.

### Unsupported fields

The following fields are not supported and must not be set:

- `spec.parentRefs[*].port`
- `spec.rules[*].filters`
- `spec.rules[*].timeouts`
- `spec.rules[*].retry`
- `spec.rules[*].backendRefs[*].filters`

### Kubernetes OIDC discovery virtual service

Set the annotation
`cloudflare-gateway-controller.io/virtualService: kubernetes-oidc-discovery`
on an HTTPRoute to serve the local cluster's Kubernetes API server OIDC
discovery documents without `backendRefs`, `BackendTLSPolicy`, or extra RBAC:

```yaml
apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata:
  name: kubernetes-oidc
  annotations:
    cloudflare-gateway-controller.io/virtualService: kubernetes-oidc-discovery
spec:
  parentRefs:
    - name: my-gateway
  hostnames:
    - oidc.example.com
```

The controller synthesizes exact matches for
`/.well-known/openid-configuration` and `/openid/v1/jwks`. The tunnel pod
fetches these paths from the API server using its in-cluster client, cluster
CA, and ServiceAccount token. Responses are sent with `Cache-Control: no-store`
so stale OIDC discovery or JWKS documents cannot be served from edge caches
after key rotation. The route may have no rules, or at most one rule
with empty `backendRefs` and empty/default (`PathPrefix /`) `matches`.

The Kubernetes API server must be configured to publish the route's public
hostname as the issuer and JWKS URL:

```text
--service-account-issuer=https://<hostname>
--service-account-jwks-uri=https://<hostname>/openid/v1/jwks
```

Normal HTTPRoute hostname, DNS, attachment, conflict, and status behavior
still applies.

### Backend references

- Only `core` `Service` backends are supported. Other `group`/`kind`
  combinations (e.g. custom backend resources) are rejected.
- Multiple `backendRefs` in a single rule are supported. The embedded reverse
  proxy distributes requests across backends according to their `weight` fields
  (traffic splitting).
- Cross-namespace `backendRefs` must be allowed by a [ReferenceGrant](ReferenceGrant.md).
  Without one, the HTTPRoute is accepted but the condition
  `ResolvedRefs=False/RefNotPermitted` is set.
- A [BackendTLSPolicy](BackendTLSPolicy.md) targeting a backend Service
  switches connections to that backend to HTTPS with standard TLS or SPIFFE
  mTLS according to the policy validation configuration.

### Match rules

- `PathPrefix`, `Exact`, and `RegularExpression` path match types are
  supported.
- Regular expressions use Go's RE2 syntax and are matched against the entire
  value (case-sensitive), not as a substring search. Invalid patterns cause the
  route to be rejected with `Accepted=False/UnsupportedValue`.
- All matches in `spec.rules[*].matches` are ORed; path, header, query
  parameter, and method conditions within one match are ANDed.
- Header matches (`spec.rules[*].matches[*].headers`) support `Exact` and
  `RegularExpression`. Header names are matched case-insensitively and values
  case-sensitively.
- Query parameter matches (`spec.rules[*].matches[*].queryParams`) support
  `Exact` and `RegularExpression`. When a query parameter is repeated, its first
  value is matched.
- Method matches (`spec.rules[*].matches[*].method`) are exact HTTP method
  matches.
- `PathPrefix` matches on path elements: `/api` matches `/api` and `/api/...`,
  but not `/apix`. Exact path matches require the full path to match.
- Match precedence is: exact path, longest matching prefix path,
  `RegularExpression` path, method match, gRPC service/method specificity
  (GRPCRoute), number of header matches, then number of query parameter matches.
  Ties keep the existing first-route order. The relative precedence of
  `RegularExpression` path matches is implementation-specific in Gateway API;
  this controller ranks all `RegularExpression` paths below `PathPrefix` with
  equal path precedence.

### Session persistence

Session persistence pins a client to the same backend across requests.

**Cookie-based** (default): The proxy sets a cookie on the first response.
Subsequent requests with that cookie are routed to the same backend.

```yaml
rules:
  - sessionPersistence:
      type: Cookie
      sessionName: my-session          # optional, default "cgw-session"
      absoluteTimeout: 1h              # optional
      cookieConfig:
        lifetimeType: Permanent        # "Session" (default) or "Permanent"
    backendRefs:
      - name: svc-a
        port: 80
        weight: 50
      - name: svc-b
        port: 80
        weight: 50
```

**Header-based**: The client supplies a header with the backend ID. No cookie
is set by the proxy.

```yaml
rules:
  - sessionPersistence:
      type: Header
      sessionName: X-My-Session        # optional, default "X-Cgw-Session"
    backendRefs:
      - name: svc-a
        port: 80
```

**Cookie lifetime types:**

- `Session` (default): Browser session cookie (no `Max-Age`). If
  `absoluteTimeout` is set, the proxy enforces it server-side by checking
  the timestamp encoded in the cookie value.
- `Permanent`: Sets `Max-Age` on the cookie from `absoluteTimeout`.
  Gateway API v1.6 requires `absoluteTimeout` when `lifetimeType: Permanent`.

**Idle timeout**: Gateway API v1.6 removed `sessionPersistence.idleTimeout`.
The controller no longer exposes idle timeout through HTTPRoute or GRPCRoute;
the internal proxy configuration still supports it for non-Gateway API sources.

### Namespace restrictions

The HTTPRoute must be in a namespace allowed by the Gateway's listener
`allowedRoutes` configuration. Routes from disallowed namespaces are
rejected with `Accepted=False/NotAllowedByListeners`.

## HTTPRoute Status

### Conditions

An HTTPRoute enters various states during its lifecycle, reflected as Kubernetes
Conditions on each `.status.parents` entry. It can be
[accepted](#accepted-httproute), have its
[references resolved](#resolved-refs),
have [DNS records applied](#dns-records-applied), or be
[ready](#ready-httproute).

#### Accepted HTTPRoute

Standard Gateway API condition. The controller marks an HTTPRoute as _accepted_
when it passes validation.

When the HTTPRoute is accepted:

- `type: Accepted`
- `status: "True"`
- `reason: Accepted`

When the HTTPRoute is not accepted:

- `type: Accepted`
- `status: "False"`
- `reason: NotAllowedByListeners | UnsupportedValue`

Reasons for rejection:

- `NotAllowedByListeners`: The HTTPRoute is in a namespace not allowed by the
  Gateway's listener `allowedRoutes`.
- `UnsupportedValue`: The HTTPRoute uses unsupported features (e.g. unsupported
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

#### Ready HTTPRoute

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

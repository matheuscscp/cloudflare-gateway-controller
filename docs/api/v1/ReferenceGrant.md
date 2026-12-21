# ReferenceGrant

**ReferenceGrant** is a standard Gateway API resource used to authorize
cross-namespace references. The controller uses it for cross-namespace backend
`Service` references from HTTPRoutes and GRPCRoutes, and for cross-namespace
GatewayClass default credentials `Secret` references.

This document covers the checks performed by this controller. For the full
specification, see the
[Gateway API documentation](https://gateway-api.sigs.k8s.io/api-types/referencegrant/).

## Example

The following ReferenceGrant lives in the namespace containing the referenced
Service and allows HTTPRoutes from `app-ns` to route to `my-service`:

```yaml
apiVersion: gateway.networking.k8s.io/v1beta1
kind: ReferenceGrant
metadata:
  name: allow-app-routes
  namespace: backend-ns
spec:
  from:
    - group: gateway.networking.k8s.io
      kind: HTTPRoute
      namespace: app-ns
  to:
    - group: ""
      kind: Service
      name: my-service
```

Omitting `to[*].name` allows the grant to apply to all Services in the
ReferenceGrant's namespace. A reference to a Service in the same namespace as
the route does not require a ReferenceGrant.

## Checked references

ReferenceGrants are evaluated in the namespace of the resource being
referenced:

- **HTTPRoute and GRPCRoute cross-namespace `backendRefs`**: a grant in the
  backend Service's namespace must have:
  - `from.group: gateway.networking.k8s.io`
  - `from.kind: HTTPRoute` or `GRPCRoute`
  - `from.namespace` equal to the route's namespace
  - `to.group: ""`
  - `to.kind: Service`; `to.name` may be omitted to allow all Services or set
    to a specific Service name.

  If no matching grant exists, the route is accepted but the unresolved
  backend reference is reported with `ResolvedRefs=False/RefNotPermitted`. A
  matching ReferenceGrant causes the route to be reconciled with the backend.

- **GatewayClass default credentials Secret**: when a Gateway falls back to
  its GatewayClass `parametersRef` Secret, a cross-namespace reference requires
  a grant in the Secret's namespace with:
  - `from.group: gateway.networking.k8s.io`
  - `from.kind: Gateway`
  - `from.namespace` equal to the Gateway's namespace
  - `to.group: ""`
  - `to.kind: Secret`; `to.name` may be omitted to allow all Secrets or set to
    a specific Secret name.

  If no matching grant exists, the Gateway is rejected with
  `Accepted=False/InvalidParameters`.

BackendTLSPolicy `caCertificateRefs` must reference ConfigMaps in the policy's
own namespace and are not covered by ReferenceGrant.

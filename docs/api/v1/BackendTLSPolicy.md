# BackendTLSPolicy

The controller uses standard Gateway API **BackendTLSPolicy** resources to
configure SPIFFE mTLS from tunnel pods to backend Services.

The [CloudflareGatewayParameters](CloudflareGatewayParameters.md#spiffe-workload-api)
must configure `.spec.tunnel.spiffe.workloadAPI` on the Gateway. The tunnel pod
(the data plane) obtains its client X.509-SVID and trust bundles from the
SPIFFE Workload API; the management controller does not present an SVID.

## Example

```yaml
apiVersion: gateway.networking.k8s.io/v1
kind: BackendTLSPolicy
metadata:
  name: secure-backend
  namespace: default
spec:
  targetRefs:
    - group: ""
      kind: Service
      name: secure-backend
  validation:
    # Required by the Gateway API schema, but ignored by this controller.
    # SPIFFE ID verification replaces hostname verification and no SNI is sent.
    hostname: secure-backend.internal
    wellKnownCACertificates: cloudflare-gateway-controller.io/spiffe
    subjectAltNames:
      - type: URI
        uri: spiffe://example.org/backend
```

With this policy, routes whose `backendRefs` reference the `secure-backend`
Service are configured to connect to
`https://secure-backend.<namespace>.svc.cluster.local:<port>` using SPIFFE
mTLS. Both HTTPRoute and GRPCRoute backends are supported (gRPC uses HTTP/2
with TLS).

## Behavior

- The policy must target a `core` `Service`. A `targetRefs` entry without
  `sectionName` applies to the whole Service and all of its ports. With
  `sectionName`, it targets the Service port with that name
  (`Service.spec.ports[].name`); the policy applies to a backend reference only
  when its numeric `backendRef.port` matches that named Service port's `port`.

  ```yaml
  targetRefs:
    - group: ""
      kind: Service
      name: secure-backend
      sectionName: https
  ```

  If `sectionName` does not exist on the Service (or the Service does not
  exist), the policy fails to attach for that targetRef and is not applied.
- `validation.wellKnownCACertificates` must be
  `cloudflare-gateway-controller.io/spiffe`. This selects the SPIFFE trust
  bundle from the Workload API. `validation.caCertificateRefs` must not be set.
- `validation.subjectAltNames` must contain at least one `type: URI` entry and
  every entry must be a SPIFFE peer parsed by Flux's
  [`cryptov1.ParseSPIFFEID`](https://github.com/fluxcd/pkg/blob/main/apis/crypto/v1/spiffe.go)
  (also used by `spiffe.BuildTLSConfig`). The proxy verifies the backend
  certificate chain against the SPIFFE trust bundle and authorizes the peer
  with any of the configured matchers.
- `validation.hostname` is ignored. The backend hostname is not used for
  certificate verification and is not sent as the TLS SNI extension.
- When multiple BackendTLSPolicies select the same Service port, a policy
  targeting the specific Service port (`sectionName`) takes precedence over a
  whole-Service policy. Among policies selecting the same target and
  `sectionName`, the oldest policy takes precedence (ties are broken
  lexicographically by namespace/name).
- A BackendTLSPolicy requires `.spec.tunnel.spiffe.workloadAPI` to be
  configured on the Gateway's CloudflareGatewayParameters. Otherwise Gateway
  reconciliation reports an error.

### Supported SPIFFE peer formats

The `subjectAltNames[].uri` values accept the same formats as Flux's
`SPIFFEID` parser:

| Format | Example | Matches |
|---|---|---|
| Exact SPIFFE ID | `spiffe://example.org/ns/default/sa/backend` | Only that SPIFFE ID |
| SPIFFE ID prefix | `spiffe://example.org/ns/default/` | IDs with that path prefix |
| Trust domain | `spiffe://example.org` | Any ID in that trust domain |
| Local trust domain | `spiffe://self` | Any ID in the local workload's trust domain |
| Local trust domain prefix/ID | `spiffe://self/ns/default/` or `spiffe://self/ns/default/sa/backend` | Path prefix/ID in the local workload's trust domain |

The prefix, trust-domain, and `spiffe://self` forms broaden authorization beyond
a single exact SPIFFE ID; use exact IDs when only one backend identity should be
accepted.

# BackendTLSPolicy

The controller uses standard Gateway API **BackendTLSPolicy** resources to
configure TLS from tunnel pods to backend Services. A backend Service without a
`BackendTLSPolicy` is reached over plaintext HTTP; a matching policy switches it
to HTTPS.

The controller supports two validation modes:

- **Standard TLS** using `wellKnownCACertificates: System` or
  `caCertificateRefs` pointing to `ca.crt` in same-namespace ConfigMaps, with
  `validation.hostname` used for SNI and certificate verification.
- **SPIFFE mTLS** using `wellKnownCACertificates: cloudflare-gateway-controller.io/spiffe`
  and X.509-SVIDs/trust bundles from the SPIFFE Workload API.

Both HTTPRoute and GRPCRoute backends are supported (gRPC uses HTTP/2 with
TLS).

## Examples

### Standard TLS with the system trust store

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
    hostname: secure-backend.internal
    wellKnownCACertificates: System
```

The backend is reached at
`https://secure-backend.<namespace>.svc.cluster.local:<port>`. The tunnel pod
sends `secure-backend.internal` as SNI and verifies the backend certificate
against the system trust store using that hostname.

### Standard TLS with custom CA certificates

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
    hostname: secure-backend.internal
    caCertificateRefs:
      - group: ""
        kind: ConfigMap
        name: backend-ca
    subjectAltNames:
      - type: Hostname
        hostname: alt.internal
```

The referenced ConfigMap must be in the same namespace as the policy and
contain the PEM CA bundle in a `ca.crt` key. When `subjectAltNames` is set, the
certificate must match at least one listed SAN instead of the `hostname` (the
`hostname` is still used as SNI).

### SPIFFE mTLS

The [CloudflareGatewayParameters](CloudflareGatewayParameters.md#spiffe-workload-api)
must configure `.spec.tunnel.spiffe.workloadAPI` on the Gateway. The tunnel pod
(the data plane) obtains its client X.509-SVID and trust bundles from the
SPIFFE Workload API; the management controller does not present an SVID.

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
        uri: spiffe://example.org/backends/backend
```

SPIFFE IDs are logical workload identities. Their paths do not need to mirror
Kubernetes namespaces or ServiceAccounts.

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
- `validation.hostname` is required by the Gateway API schema.
  - In standard TLS mode it is used as TLS SNI and for certificate hostname
    verification unless `subjectAltNames` is specified.
  - When a standard TLS policy targets an `ExternalName` Service, the outbound
    HTTP `Host` header is also set to `validation.hostname` so the external
    endpoint receives its virtual hostname (matching SNI) instead of the
    downstream route hostname.
  - In SPIFFE mTLS mode it is ignored: SPIFFE identity verification replaces
    hostname verification and no SNI is sent.
- `validation.wellKnownCACertificates` and `validation.caCertificateRefs` are
  mutually exclusive:
  - `System` uses the system trust store with standard TLS.
  - `caCertificateRefs` uses one or more core `ConfigMap` references in the
    policy namespace, each containing a PEM CA bundle in the `ca.crt` key.
    Other groups/kinds and missing or invalid keys fail reconciliation. The
    resolved CA bundle is embedded in the route ConfigMap so tunnel pods do not
    need access to backend namespaces.
  - `cloudflare-gateway-controller.io/spiffe` selects SPIFFE mTLS using the
    Gateway's Workload API. It requires
    `.spec.tunnel.spiffe.workloadAPI` on the CloudflareGatewayParameters and
    rejects `caCertificateRefs`.
  - Other `wellKnownCACertificates` values are rejected as unsupported.
- `validation.subjectAltNames` in standard TLS mode is optional. Supported
  types are `Hostname` and `URI`. When present, the backend certificate chain
  must verify against the configured CA roots and the leaf certificate must
  match at least one listed SAN; the `hostname` is still sent as SNI but is not
  used for authentication.
- `validation.subjectAltNames` in SPIFFE mTLS mode must contain at least one
  `type: URI` entry and every entry must be a SPIFFE peer as defined by Flux's
  [`cryptov1.ParseSPIFFEID`](https://github.com/fluxcd/pkg/blob/main/apis/crypto/v1/spiffe.go).
  The proxy verifies the backend certificate chain against the SPIFFE trust
  bundle and authorizes the peer with any of the configured matchers.
- When multiple BackendTLSPolicies select the same Service port, a policy
  targeting the specific Service port (`sectionName`) takes precedence over a
  whole-Service policy. Among policies selecting the same target and
  `sectionName`, the oldest policy takes precedence (ties are broken
  lexicographically by namespace/name).

### Supported SPIFFE peer formats

The `subjectAltNames[].uri` values in SPIFFE mTLS mode accept the same formats
as Flux's `SPIFFEID` parser:

| Format | Example | Matches |
|---|---|---|
| Exact SPIFFE ID | `spiffe://example.org/backends/backend` | Only that SPIFFE ID |
| SPIFFE ID prefix | `spiffe://example.org/backends/` | IDs with that path prefix |
| Trust domain | `spiffe://example.org` | Any ID in that trust domain |
| Local trust domain | `spiffe://self` | Any ID in the local workload's trust domain |
| Local trust domain prefix/ID | `spiffe://self/backends/` or `spiffe://self/backends/backend` | Path prefix/ID in the local workload's trust domain |

The prefix, trust-domain, and `spiffe://self` forms broaden authorization beyond
a single exact SPIFFE ID; use exact IDs when only one backend identity should be
accepted. In standard TLS mode, URI `subjectAltNames` are matched literally
against the certificate URI SANs and are not parsed as SPIFFE peers.

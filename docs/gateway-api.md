# Deploy behind an existing Gateway

This installs krm-foyer and one application behind a Gateway that a platform team already
runs, with every hop verified. You end with `https://workspaces.example.com`, where a person
signs in and works with the Kubernetes API as themselves.

The examples use Envoy Gateway. The Gateway API resources are portable; the two places that are
not say so. [Running behind an ingress](ingress.md) has the rules behind each choice, and other
ingresses.

| Name in the examples | What it is |
| --- | --- |
| `workspaces.example.com` | The application's own host name. Everything on it [acts as the signed-in user](ingress.md#what-a-shared-origin-costs) |
| `platform` | The platform team's namespace, with the Gateway `public` |
| `workspaces` | The application team's namespace: krm-foyer, the application, and their routes |
| `workspaces-frontend` | The application's file server, a Service that serves HTTPS on 8443 |

## Before you start

**1. The API server must trust your issuer, and krm-foyer's client.** Check this first: it is
the one thing here that often needs somebody else, and a login that succeeds does not show it.
krm-foyer sends the user's own ID token to the API server, which has to accept that issuer
and that audience. On a cluster whose API server you configure, that is an
[authentication configuration](https://kubernetes.io/docs/reference/access-authn-authz/authentication/#using-authentication-configuration):

```yaml
apiVersion: apiserver.config.k8s.io/v1
kind: AuthenticationConfiguration
jwt:
  - issuer:
      url: https://issuer.example.com
      audiences: [krm-foyer] # krm-foyer's client ID at the issuer
    claimMappings:
      username: { expression: '"oidc:" + claims.email' }
      groups: { expression: 'has(claims.groups) ? dyn(claims.groups).map(g, "oidc:" + g) : []' }
    claimValidationRules:
      - expression: "has(claims.email_verified) && type(claims.email_verified) == bool && claims.email_verified"
        message: "email_verified must be the boolean true"
```

A managed cluster has a setting of its own for an OIDC issuer, or none. Without one, krm-foyer
does not fit that cluster: it has [no other way in](design.md#access), on purpose.
[Choosing an issuer](investigations/choosing-an-issuer.md) has what the issuer must offer.

**2. The issuer has a client for krm-foyer,** confidential, with the redirect URI
`https://workspaces.example.com/auth/callback`.

**3. The cluster has Gateway API 1.4 or later.** `BackendTLSPolicy` is in the Standard channel
since then:

```bash
kubectl get crd backendtlspolicies.gateway.networking.k8s.io \
  -o jsonpath='{.metadata.annotations.gateway\.networking\.k8s\.io/bundle-version}{"\n"}'
```

**4. The gateway's controller implements `BackendTLSPolicy`, and keeps a long response open.**
The [support table](ingress.md#the-short-answer) has the versions krm-foyer is tested with.

**5. Something issues certificates inside the cluster.** The examples use
[cert-manager](https://cert-manager.io/).

**6. Decide whether a logout must end a session everywhere,** for a copy of its cookie too. Then
krm-foyer needs a [Valkey](session-store.md) that it can reach. You can add one later; that signs
everyone out once. This guide goes without.

## Who owns what

| Platform team | Application team |
| --- | --- |
| GatewayClass, Gateway, the public certificate, DNS | Everything in `workspaces`: the release, the routes, the backends' certificates and policies |
| Which namespace may put routes on the host | Which path goes to which backend |
| The API server's trust in the issuer | The RBAC its users need |

## The platform team: a listener for the host

Give the host a listener of its own, which only the application's namespace may attach to:

```yaml
apiVersion: gateway.networking.k8s.io/v1
kind: Gateway
metadata:
  name: public
  namespace: platform
spec:
  gatewayClassName: envoy
  listeners:
    - name: workspaces
      protocol: HTTPS
      port: 443
      hostname: workspaces.example.com
      tls: { certificateRefs: [{ name: workspaces-example-com }] }
      allowedRoutes:
        namespaces:
          from: Selector
          selector: { matchLabels: { kubernetes.io/metadata.name: workspaces } }
```

**A listener that admits every namespace is not enough,** such as a wildcard with `from: All`.
Any team could then attach a route for a path on this host, and a script it serves there acts as
the application's users.

## The application team

Everything from here on is in the application's own namespace:

```bash
kubectl create namespace workspaces
```

### Certificates

A CA of the namespace's own, and a certificate for each Service, under the name the gateway will
ask for:

```yaml
apiVersion: cert-manager.io/v1
kind: Issuer
metadata:
  name: self-signed
  namespace: workspaces
spec:
  selfSigned: {}
---
apiVersion: cert-manager.io/v1
kind: Certificate
metadata:
  name: workspaces-ca
  namespace: workspaces
spec:
  isCA: true
  commonName: workspaces-ca
  secretName: workspaces-ca
  duration: 87600h
  privateKey: { algorithm: ECDSA, size: 256 }
  issuerRef: { name: self-signed }
---
apiVersion: cert-manager.io/v1
kind: Issuer
metadata:
  name: workspaces-ca
  namespace: workspaces
spec:
  ca: { secretName: workspaces-ca }
---
apiVersion: cert-manager.io/v1
kind: Certificate
metadata:
  name: krm-foyer
  namespace: workspaces
spec:
  secretName: krm-foyer-tls
  dnsNames: [krm-foyer.workspaces.svc]
  issuerRef: { name: workspaces-ca }
---
apiVersion: cert-manager.io/v1
kind: Certificate
metadata:
  name: workspaces-frontend
  namespace: workspaces
spec:
  secretName: workspaces-frontend-tls
  dnsNames: [workspaces-frontend.workspaces.svc]
  issuerRef: { name: workspaces-ca }
```

The gateway reads the CA from a ConfigMap, which holds the certificate and never the key:

```bash
kubectl -n workspaces wait --for=condition=Ready certificate --all --timeout=2m
kubectl -n workspaces create configmap workspaces-ca --from-literal=ca.crt="$(
  kubectl -n workspaces get secret workspaces-ca -o jsonpath='{.data.tls\.crt}' | base64 -d)"
```

krm-foyer [serves a renewed certificate](ingress.md#a-renewed-certificate) without a restart.
When you replace the CA, put the new one in the ConfigMap beside the old one first.

### krm-foyer

```bash
kubectl -n workspaces create secret generic krm-foyer-oidc --from-literal=client-secret="$CLIENT_SECRET"
kubectl -n workspaces create secret generic krm-foyer-session-keys \
  --from-literal=session-keys="$(head -c 32 /dev/urandom | base64)"
helm upgrade --install krm-foyer oci://ghcr.io/configbutler/charts/krm-foyer --version "$RELEASE" \
  --namespace workspaces --values values.yaml --wait
```

with this `values.yaml`:

```yaml
publicURL: https://workspaces.example.com
oidc:
  issuer: https://issuer.example.com
  clientID: krm-foyer
  # What the API server's claim mappings read has to be asked for.
  scopes: [openid, email, profile, groups]
  clientSecret: { secretName: krm-foyer-oidc }
sessionKeys: { secretName: krm-foyer-session-keys }
tls: { secretName: krm-foyer-tls }
# Not portable: how Envoy Gateway labels the pods of this Gateway, and where it runs them.
networkPolicy:
  from:
    - namespaceSelector: { matchLabels: { kubernetes.io/metadata.name: envoy-gateway-system } }
      podSelector:
        matchLabels:
          gateway.envoyproxy.io/owning-gateway-namespace: platform
          gateway.envoyproxy.io/owning-gateway-name: public
```

### Routes

The policies come first: while a backend has none, the gateway sends it plain HTTP, and the
session cookie with it.

```yaml
apiVersion: gateway.networking.k8s.io/v1
kind: BackendTLSPolicy
metadata:
  name: krm-foyer
  namespace: workspaces
spec:
  targetRefs: [{ group: "", kind: Service, name: krm-foyer }]
  validation:
    hostname: krm-foyer.workspaces.svc
    caCertificateRefs: [{ group: "", kind: ConfigMap, name: workspaces-ca }]
---
apiVersion: gateway.networking.k8s.io/v1
kind: BackendTLSPolicy
metadata:
  name: workspaces-frontend
  namespace: workspaces
spec:
  targetRefs: [{ group: "", kind: Service, name: workspaces-frontend }]
  validation:
    hostname: workspaces-frontend.workspaces.svc
    caCertificateRefs: [{ group: "", kind: ConfigMap, name: workspaces-ca }]
---
apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata:
  name: workspaces
  namespace: workspaces
spec:
  parentRefs: [{ name: public, namespace: platform, sectionName: workspaces }]
  hostnames: [workspaces.example.com]
  rules:
    - matches:
        - path: { type: PathPrefix, value: /auth }
        - path: { type: PathPrefix, value: /k8s }
        - path: { type: PathPrefix, value: /stream }
        - path: { type: PathPrefix, value: /_foyer }
      # Streams and watches stay open, and krm-foyer bounds them itself.
      timeouts: { request: 0s }
      backendRefs: [{ name: krm-foyer, port: 443 }]
    # The application needs no session cookie, so it gets none, and it cannot answer as krm-foyer.
    - filters:
        - type: RequestHeaderModifier
          requestHeaderModifier: { remove: [Cookie, Krm-Foyer-Identity] }
        - type: ResponseHeaderModifier
          responseHeaderModifier: { remove: [Krm-Foyer-Interruption] }
      backendRefs: [{ name: workspaces-frontend, port: 8443 }]
```

Everything here is in one namespace, so no `ReferenceGrant` is needed: the route attaches to a
Gateway elsewhere because that Gateway's listener allows it. If the Gateway is in your own
namespace, leave `namespace` out of `parentRefs`, and change the network policy to match.

For a backend of your own on the same host, see [sharing one domain](ingress.md).

## Check it

Signed out, from anywhere:

```bash
origin=https://workspaces.example.com
failed=0
expect() {
  got="$(curl -sS -m 10 -o /dev/null -w '%{http_code}' "$origin$2")" || true
  if [ "$got" = "$1" ]; then echo "ok: $2 is a $1"; else echo "WRONG: $2 is a $got, want $1"; failed=1; fi
}
expect 200 /             # the application
expect 401 /auth/session # krm-foyer, through the gateway
expect 401 /k8s/api
expect 302 /auth/login   # to the issuer
[ "$failed" = 0 ]
```

Then sign in at `/auth/login`, and open `/auth/whoami`. It is the API server's own answer to who
you are, so it proves the first requirement above. `/_foyer/access` shows what RBAC lets you do.
A new user may do nothing until you grant it: `403` there is Kubernetes, not krm-foyer.

| What you see | Where to look |
| --- | --- |
| The login works, and `/auth/whoami` is a `401` | The API server does not accept the token: the issuer's URL, the audience, or a claim its rules want. Its log says which |
| The issuer refuses the login | The redirect URI, or a scope the client may not ask for |
| `503` from the gateway on krm-foyer's paths | The gateway cannot verify or reach krm-foyer: the policy's `hostname` against the certificate, the CA, or `networkPolicy.from` |
| `400`, *client sent an HTTP request to an HTTPS server* | No `BackendTLSPolicy` is in effect for that Service |
| `404` from the gateway | The route is not attached. `kubectl -n workspaces describe httproute workspaces` shows what the listener said |
| Streams end after the same number of seconds each time | A timeout of the gateway's, on the request or on an idle stream |

The e2e suite follows this page on Envoy Gateway
([gateway-guide.sh](../test/e2e/cluster/gateway-guide.sh)), with its own host name, issuer and
image, signs in, and keeps a stream open.

# Running behind an ingress

How krm-foyer meets the network: what holds behind any ingress or gateway, which TLS each hop
needs, and what sharing one domain with your application means. To deploy it behind a Gateway
you already have, start with [the step-by-step guide](gateway-api.md). Two more documents have
the rest: [`/auth/check`](auth-check.md), for an ingress that gates pages or tells a backend who
the user is, with recipes for Traefik, nginx and Envoy Gateway; and
[the reasons](ingress-decisions.md) for the designs krm-foyer does not use.

## The short answer

If you have no reason to do otherwise, do this:

1. **Give the application a host name of its own,** and put only the application, krm-foyer
   and its own backends on it. Everything on that name [acts as the signed-in
   user](#what-a-shared-origin-costs).
2. **Route with Gateway API,** using [the recipe below](#sharing-one-domain):
   krm-foyer's four prefixes to krm-foyer, the rest to the application. It needs no
   external authorization. [The guide](gateway-api.md) puts it behind an existing Gateway, step
   by step.
3. **Turn off what the gateway does to long responses on krm-foyer's route:** its timeouts and
   its buffering ([which has what](#what-was-tested)). krm-foyer [bounds](bounds.md) what stays
   open itself.
4. **Let krm-foyer serve TLS, and the gateway verify it.** That hop carries sessions. A
   [renewed certificate](#a-renewed-certificate) needs no restart.
5. **Put no authentication in front of krm-foyer's prefixes.** It is the login.
6. **Send signed-out visitors to the login from the page,** with the helper's
   [`requireSession()`](frontend.md#getting-started-quickly), not from the ingress. It works
   everywhere, and a gate in the ingress [protects nothing more](auth-check.md#how-to-deploy-the-gate).
7. **Ask [`/auth/check`](auth-check.md) from the ingress only when a backend of your own must
   know who the user is.**

## What was tested

The e2e suite runs krm-foyer behind these three, at these versions, on Kubernetes 1.37.4 (k3s)
with the Gateway API 1.7.0 CRDs of the Standard channel. "Tested" means that a spec fails when
it stops being true. **No spec holds a silent response for longer than 5 minutes,** so none of the
three is tested for its idle timeout.

| | Envoy Gateway 1.10.1 | Traefik 3.7.23 | nginx 1.31.11, configured by you |
| --- | --- | --- | --- |
| Routing and login | Tested, with Gateway API | Tested, with Gateway API and with its own `IngressRoute` | Tested |
| Verified TLS to krm-foyer | `BackendTLSPolicy`. Tested, also that another name or CA gets nothing through | `BackendTLSPolicy`, or its own `ServersTransport`. Tested with the right certificate | `proxy_ssl_verify`. Tested with the right certificate |
| Request timeout: how long a response may take in all | 15 seconds, unless the route has `timeouts: { request: 0s }`. Tested with it and without | Traefik does not report the feature behind `timeouts.request`, so do not count on that setting to change anything. Streams and watches stay open in the specs, which hold them for seconds and look for no limit | The recipe sets none. No spec looks for a limit |
| Idle timeout: how long it may be silent | 5 minutes, unless the route has that same `request: 0s`, which turns this off too. Not tested: seen in the configuration Envoy was given | Not tested | `proxy_read_timeout`, an hour in the recipe. Not tested |
| Buffering | Tested without any setting: each event arrives when it happens | The same | Tested with `proxy_buffering off`, which the recipe needs |
| `/auth/check` | Tested. Needs `SecurityPolicy`, Envoy Gateway's own resource | Tested. Needs a ForwardAuth `Middleware`, Traefik's own resource, on an `IngressRoute` | Tested, with `auth_request`, and njs for the login gate |

On a cluster of your own, two things in Gateway API have to be there:

- **`BackendTLSPolicy`,** in the Standard channel since Gateway API 1.4.0. With older CRDs, or
  a gateway that does not implement it, the hop to krm-foyer cannot be verified this way.
- **The route's `timeouts.request`,** an Extended feature, `HTTPRouteRequestTimeout`: a gateway
  may conform to Gateway API without it. `0s` turns the request timeout off. A `GatewayClass` may
  list the features it supports in `status.supportedFeatures`. Traefik 3.7.23 lists
  `BackendTLSPolicy` there and not this one; Envoy Gateway 1.10.1 lists nothing and has both, so
  an empty list does not mean unsupported. Gateway API says nothing about a silent
  response: that Envoy Gateway turns its idle timeout off with the same setting is its own
  choice. A watch is silent for as long as nothing changes.

**Any other gateway is not tested,** Istio, Cilium and Contour included. That they are built on
Envoy too tells little: the timeouts, the policies and the external authorization above are each
controller's own configuration of it. Before you rely on one, hold a watch open for longer than
its request timeout, and a silent one for longer than its idle timeout, and see that a single
change arrives at once. For `/auth/check` it needs external authorization over HTTP that either
sends the method and page in headers or [puts a prefix before the page's
path](auth-check.md#the-page-appended).

**Do not start with ingress-nginx:** Kubernetes has retired it.

## Both TLS models

krm-foyer supports two ways of being deployed. They are **not** equally safe:

| Model | How | When | What it assumes |
| --- | --- | --- | --- |
| **krm-foyer terminates TLS** | Certificate and key are mounted files, for example from cert-manager. A [renewed pair](#a-renewed-certificate) is served without a restart | Used by the e2e fixture | Nothing beyond the usual: no hop carries a session cookie in plain text |
| **Behind an ingress** | The ingress or gateway terminates the browser's TLS and forwards to krm-foyer | An organization that routes everything through one ingress, or a team that already manages certificates there | The ingress is trusted, and the hop behind it is protected (see below) |

Behind an ingress, every request on the hop to krm-foyer carries the session cookie, and
the [session ID is a bearer credential](design.md#login-and-sessions). `Secure` only
protects the browser's own connection; it says nothing about the hops after it. So that
hop is one of two things:

- **Re-encrypted and verified.** The ingress connects to krm-foyer over TLS and checks
  its certificate against a CA it is configured with. This is the choice wherever the
  cluster network is shared with workloads you do not fully trust.
- **Plain HTTP on a network where only the ingress can reach krm-foyer.** A
  NetworkPolicy admits the ingress's pods to krm-foyer's port and nothing else, and the
  cluster network is not observable by other tenants. Anything that can read that hop
  can take a session. Operators choosing this accept that assumption explicitly: the
  chart renders that policy by default, and refuses to install plain HTTP until
  `networkPolicy.from` names the ingress's pods. Whether the cluster's network plugin
  enforces it is still the operator's to check.

With [several replicas](several-replicas.md), an ingress may send each request to any pod. Sticky
sessions are allowed, and never needed.

What both models do share is that **krm-foyer never works out its own public address
from the request.** It is configured with its public URL. That URL is the
OIDC redirect URI, the origin that CSRF and same-origin checks compare against, and the
base for return paths. `Host` and `X-Forwarded-*` headers do not change any of those, so
a spoofed header cannot poison a redirect or the CSRF origin. That protects against
header tricks; it does nothing for a cookie read off an unencrypted hop. Forwarded client
addresses are not used for logging or rate limiting. Current rate limits are keyed by
session, and there is no trusted-proxy-address configuration.

Session cookies are always `Secure`, in both models. Behind an ingress the browser still
sees HTTPS. Login configuration requires an HTTPS public URL, including locally;
`task demo` supplies TLS for the browser. Plain `task run` serves only the start page,
assets and probes.

An ingress in front of krm-foyer has to stay transparent:

- **No response buffering** on `/k8s` watches and `/stream`, and read timeouts longer
  than a watch. krm-stream sends `X-Accel-Buffering: no` on `/stream/v1`; the `/k8s`
  proxy flushes every chunk but does not emit that header. Configure buffering off
  for both routes in the ingress rather than depending on a response header.
- **No authentication of its own** on krm-foyer's routes. The ingress may limit request
  sizes and rates, but it must not add or rewrite `Authorization` or `Impersonate-*`
  headers.
- **HTTP/2 to the browser.** Over HTTP/1.1, a browser opens at most six connections per
  origin, and long-lived watches use them up. krm-foyer offers HTTP/2 when it serves TLS itself. An
  ingress decides this for its own side: in nginx, it takes `http2 on`.

The e2e fixture runs krm-foyer with its own TLS, because that is the default, and its
browser specs reach krm-foyer through a gateway (Envoy Gateway, re-encrypting). Through each of
Traefik, nginx and Envoy Gateway, a spec sends a spoofed `Host`, `X-Forwarded-*` and
`Forwarded` and shows that they change neither the redirect URI nor the CSRF origin, and
another shows that each single event of a watch and of a stream arrives when it happens.

### A renewed certificate

krm-foyer reads `-tls-cert-file` and `-tls-key-file` again every 10 seconds, and gives a
changed pair to new connections. Streams, watches and every other open connection go on with
the certificate they started with. The chart mounts the pair from `tls.secretName`, so
renewing the Secret is enough; the kubelet takes up to a minute or so to bring it to the pod.

A pair that is missing, broken or does not fit together is never served: krm-foyer keeps the
one it has and logs an error that says what is wrong, without the key. At startup there is
none to keep, so such a pair stops krm-foyer. To hear about a renewal that did not happen,
alert on `krm_foyer_tls_certificate_expiry_timestamp_seconds`, the end of the certificate
being served ([metrics](bounds.md#what-is-measured)).

Only the certificate and its key are read again. The CA bundles, the session keys and the
client secret are read at startup. When the new certificate has another CA, the gateway in
front has to trust that one first.

## Sharing one domain

One domain normally serves several things: the application's frontend, krm-foyer, and
often a domain backend. **The ingress or gateway routes by path. krm-foyer owns four
prefixes and nothing else.** It does not host the application's files, and it never
forwards traffic that is not its own.

| Path | Routed to |
| --- | --- |
| `/auth/`, `/k8s/`, `/stream`, `/_foyer/` | krm-foyer. With [`-api-path`](clusters.md), that path in the place of `/k8s/`: the part before `{cluster}` when it has one |
| `/api/` (for example) | The application's domain backend, if it has one |
| `/` and everything else | The frontend's static file server or CDN |

**With Gateway API,** that is a `BackendTLSPolicy` for each backend, and one `HTTPRoute`, all
in krm-foyer's namespace:

```yaml
# The gateway connects to every backend over TLS, and checks its certificate. The hop to
# krm-foyer carries the session cookie, and what any of them answers runs as the user.
# Before the route: while a backend has no policy, the gateway sends it plain HTTP.
apiVersion: gateway.networking.k8s.io/v1
kind: BackendTLSPolicy
metadata:
  name: krm-foyer
spec:
  targetRefs: [{ group: "", kind: Service, name: krm-foyer }]
  validation:
    hostname: krm-foyer.krm-foyer.svc
    caCertificateRefs: [{ group: "", kind: ConfigMap, name: krm-foyer-ca }]
---
apiVersion: gateway.networking.k8s.io/v1
kind: BackendTLSPolicy
metadata:
  name: workspaces-frontend
spec:
  targetRefs: [{ group: "", kind: Service, name: workspaces-frontend }]
  validation:
    hostname: workspaces-frontend.krm-foyer.svc
    caCertificateRefs: [{ group: "", kind: ConfigMap, name: krm-foyer-ca }]
---
apiVersion: gateway.networking.k8s.io/v1
kind: BackendTLSPolicy
metadata:
  name: workspaces-api
spec:
  targetRefs: [{ group: "", kind: Service, name: workspaces-api }]
  validation:
    hostname: workspaces-api.krm-foyer.svc
    caCertificateRefs: [{ group: "", kind: ConfigMap, name: krm-foyer-ca }]
---
apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata:
  name: workspaces
spec:
  parentRefs: [{ name: public }]
  hostnames: [workspaces.example.com]
  rules:
    - matches:
        - path: { type: PathPrefix, value: /auth }
        - path: { type: PathPrefix, value: /k8s }
        - path: { type: PathPrefix, value: /stream }
        - path: { type: PathPrefix, value: /_foyer }
      # Streams, watches and followed logs stay open, and krm-foyer bounds them itself.
      # Without this, a gateway built on Envoy cuts each of them after 15 seconds.
      timeouts: { request: 0s }
      backendRefs: [{ name: krm-foyer, port: 443 }]
    # The session cookie is a credential for krm-foyer alone, so it stops here. An identity
    # does too: on a route that asks krm-foyer for none, the browser made it up. And only
    # krm-foyer may say that krm-foyer refused: the page's script believes that nothing was done.
    - matches:
        - path: { type: PathPrefix, value: /api }
      filters:
        - type: RequestHeaderModifier
          requestHeaderModifier: { remove: [Cookie, Krm-Foyer-Identity] }
        - type: ResponseHeaderModifier
          responseHeaderModifier: { remove: [Krm-Foyer-Interruption] }
      backendRefs: [{ name: workspaces-api, port: 8443 }]
    - filters:
        - type: RequestHeaderModifier
          requestHeaderModifier: { remove: [Cookie, Krm-Foyer-Identity] }
        - type: ResponseHeaderModifier
          responseHeaderModifier: { remove: [Krm-Foyer-Interruption] }
      backendRefs: [{ name: workspaces-frontend, port: 8443 }]
```

**A backend with a session of its own** needs its cookie, so leave `Cookie` out of `remove` on
its route, and keep its `BackendTLSPolicy`. Gateway API removes the whole header or none of it,
so that backend receives krm-foyer's session too, and can act as the user in Kubernetes. Do this
only for one you would trust with that, and that never logs `Cookie`. Otherwise give it a
[host name of its own](#what-a-shared-origin-costs), which the session cookie never reaches.

The e2e fixture runs this recipe as written here, but for the host name, with Envoy Gateway
([envoy-door.sh](../test/e2e/cluster/envoy-door.sh) takes it from this page). Its specs sign
in through it, hold a stream and a native watch open for longer than Envoy's 15 seconds, and
show that the same requests are cut on a route without `timeouts`. They show too that neither
backend is sent the cookie, and that nothing reaches krm-foyer under a `BackendTLSPolicy` with
another host name or another CA.

During development, the frontend's dev server plays the ingress's role (see the
[Vite recipe](integration.md#during-development-a-dev-server-proxy)). `task demo` routes the same way, also
on Envoy Gateway: [gateway.yaml](../test/e2e/cluster/gateway.yaml) is a Gateway, an `HTTPRoute` per
namespace and a `BackendTLSPolicy` per backend that makes the gateway verify its
certificate.

Sending everything through krm-foyer would be wrong for several reasons:

- **Blast radius.** A routing bug in krm-foyer can then only affect krm-foyer's routes.
- **Resource bounds.** Its limits are sized for API calls and streams, not for static
  assets.
- **Scaling.** Each service scales on its own.
- **Size.** It keeps the binary small: no static hosting, no single-page-app fallback,
  no catch-all proxy.

Paths outside its prefixes get a 404 from krm-foyer, which a unit test pins.

An ingress that reads a path differently from krm-foyer can break a page, and never an access
decision ([why](ingress-decisions.md#why-routing-by-path-is-safe-when-forward-auth-is-not)). Two
details still matter, for availability:

- **Match whole path segments.** Gateway API's `PathPrefix` does this: `/k8s` matches
  `/k8s/api` but not `/k8sfoo`. An nginx `location /k8s` also matches `/k8sfoo`; write
  `location /k8s/` instead. An application route such as `/streams` must not be caught by
  krm-foyer's `/stream`.
- **The ingress may rewrite the path before krm-foyer sees it.** For example, nginx decodes and
  normalizes it when `proxy_pass` carries a URI. That is safe, because krm-foyer checks
  whatever arrives. At worst, a request that should have worked gets a 400.

### What a shared origin costs

One domain is convenient for the browser, with no CORS and one cookie jar. It also makes
everything on it **one trust boundary**:

- **Any service on the origin can act as the signed-in user.** It can serve JavaScript
  that reads the CSRF token from `/auth/session` and calls `/k8s`, exactly as the
  application does. Put only services on the origin that you would trust with the user's
  Kubernetes access. Anything else belongs on its own host name: the session cookie is
  host-only, so it never reaches a subdomain.
- **The session cookie reaches every service on the host.** The `__Host-` prefix requires
  `Path=/`, so the browser sends the cookie with every request. Its contents are sealed,
  but it is a bearer credential: anyone who holds it can call krm-foyer as the user, from
  anywhere, until the session ends; only with [Valkey](session-store.md) does a logout end it
  for a copy. A co-hosted service that logs
  `Cookie` headers hands sessions to whoever reads those logs. Co-hosted services must not log or keep it.
- **Every hop on the origin needs the protection of the hop to krm-foyer**, re-encrypted
  and verified or isolated as [above](#both-tls-models). The cookie
  crosses each one, and so do the answers: a script tampered with on the way to the
  browser runs as the user, so a plain hop to a static file server is as open as one to
  krm-foyer. A service that needs no cookie should not get it: the gateway removes `Cookie`
  on that route, as in the recipe above.
- **The prefixes are fixed, except the API's.** `/k8s` can be [another path](clusters.md). An
  application that already uses `/auth` has to move it. Make the others configurable when an
  adopter needs it, not before.

### How a domain backend knows the user

Choose in this order:

1. **Need no backend endpoint.** Model the command as a resource that an operator
   processes, and the read view as `status` (see the [decision guide](bff-choice.md)).
   A quiz's tally, for example, is in `QuizSession.status`, and its results are a watch.
2. **The backend logs in by itself.** It is its own OIDC client, with its own session
   cookie under a different name. The identity provider remembers the user, so the second
   sign-in is a redirect without a prompt. If the backend calls Kubernetes as the user, it uses
   its own token for that user. The cluster accepts the token once the backend's client ID is
   added to the issuer's audiences.
   Nobody shares or forwards credentials. The cost is two sessions, so logout has to end
   both.
3. **krm-foyer answers an identity check** for the backend:
   [`/auth/check?identity=true`](auth-check.md#identity-for-a-domain-backend), identity only.
   This avoids the second session, but the backend gets no token.

krm-foyer never hands its tokens to another service. That would spread custody of the
credential to code that krm-foyer does not test.

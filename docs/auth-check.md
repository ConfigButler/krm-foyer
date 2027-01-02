# `/auth/check`: a login gate, and identity for a domain backend

The ingress can ask krm-foyer one question before serving a request: *is this browser
signed in, and may it make this request?* For a page, if it is not, the browser goes to
the login and comes back to the page it asked for. Every frontend needs this, and it is
wasteful to write it in each one. For a domain backend, the ingress can ask a second
question too: *who is it?* Both are narrow uses of forward-auth, and neither is the
[design that is rejected](ingress-decisions.md#a-the-ingress-asks-krm-foyer-then-sends-k8s-traffic-to-the-api-server-itself):
the ingress never sends anything to the API server.

**Most deployments need neither.** The page can send a signed-out visitor to the login itself,
with [`requireSession()`](frontend.md#getting-started-quickly), and a backend has
[other ways](ingress.md#how-a-domain-backend-knows-the-user) to know the user. What holds behind
any ingress, and which versions were tested, is in [Running behind an ingress](ingress.md).

## The check

**`GET /auth/check`** answers:

| Situation | Answer |
| --- | --- |
| Signed in, and the request may be made | `200` with no body, and `Cache-Control: no-store` |
| With `?identity=true` | `200` and a `Krm-Foyer-Identity` header: see [identity](#identity-for-a-domain-backend) |
| No session | `401`, the interruption `/k8s` gives: a `Status` for code, a page with a **Sign in** link for a person |
| No session, `?redirect=true`, and a page load | `302` to `/auth/login?return_to=<page>` |
| A write without the session's CSRF proof, or from another origin | `403`, `CSRFProofRequired` or `CrossOriginRequest`, as for `/k8s` |
| The API server cannot say who the user is (identity only) | Its own refusal, or `503`; never an identity guessed from the token |
| With [several clusters](clusters.md), `?identity=true` that does not name one cluster, as `&cluster=<name>` | `400`; `404` for a name that is not served |
| An option other than those, or a bad `X-Forwarded-Method` | `400`, so that a typo such as `identity=1` fails loudly |

### The page appended

Some ingresses, Envoy among them, cannot say in a header which page they ask about: they put a
prefix before the page's path, and ask with the browser's own method. For them the same check
is at **`/auth/check/<options>`**, with the page right behind it. The options are those of the
query, in one path segment:

| The ingress's prefix | The browser asks for | krm-foyer is asked |
| --- | --- | --- |
| `/auth/check/redirect=true` | `/admin/x?tab=1` | `/auth/check/redirect=true/admin/x?tab=1` |
| `/auth/check/identity=true` | `/public/vote` | `/auth/check/identity=true/public/vote` |
| `/auth/check/identity=true&cluster=team-a` | `/teams/team-a/` | `/auth/check/identity=true&cluster=team-a/teams/team-a/` |

- **It takes every method,** and the check is of that one.
- **Every answer is the same** as in the table above.
- **Everything from the slash after the options is the page,** its query included. A page's
  own `identity=true`, `redirect=true`, `cluster=` or `return_to=` is never an option of the check.
- **The prefix must have its options.** With `/auth/check` alone, the page's first segment is
  read in their place, and is a `400` unless it happens to be one. A check without a page is a
  `400` too, so either mistake shows on the first request.

### What the check trusts

The check is of **the request the ingress forwards**, not of the check's own request.
krm-foyer reads three things from it, all of which the browser could equally send to
krm-foyer itself, so none is trusted for more than that:

- **The method,** from `X-Forwarded-Method`, or the check's own when the page is appended. A
  method other than `GET` or `HEAD` is a write, and needs what a write to `/k8s` needs: the
  session's CSRF token in `X-CSRF-Token`, and `Origin` (or `Sec-Fetch-Site: same-origin`)
  naming krm-foyer's origin. Methods are case-sensitive, so `get` is a write.
  - At `GET /auth/check` without the header, the check is of a `GET`. **The ingress must set
    this header itself** (Traefik always does; the nginx recipe below sets it), or a browser's
    own copy decides how a write is checked.
  - With the page appended, the header is not needed, and a browser's own copy can only turn a
    read into a write: a check asked with `POST` is of a write, whatever the header says.
- **The page,** from `X-Forwarded-Uri` (Traefik) or `X-Original-URI` (nginx), or from the path
  when it is appended, and then from nowhere else. It is validated as a local path exactly
  like `return_to`, and anything else becomes `/`. It only decides where the login returns to.
- **The browser's own headers:** `Cookie`, `Origin`, `X-CSRF-Token`, and the
  `Sec-Fetch-*` headers that decide between a page and a `Status`, and between a
  redirect and a `401`. Only a page load (no `Sec-Fetch-Mode`, or `navigate`, on a `GET`)
  is redirected; a script gets the `401` it can act on.

## Identity for a domain backend

With `identity=true`, a yes carries one header, `Krm-Foyer-Identity`: the unpadded
base64url encoding of this JSON.

```json
{
  "userInfo": {
    "username": "oidc:alice@example.com",
    "uid": "...",
    "groups": ["oidc:voters", "system:authenticated"],
    "extra": { "configbutler.ai/claims/display-name": ["Alice"] }
  },
  "displayName": "Alice",
  "connector": "room-pass",
  "issuer": "https://dex.example.com",
  "expiresAt": "2026-10-05T20:00:00Z"
}
```

- `userInfo` is **the API server's answer** to a SelfSubjectReview sent with the user's own
  token, exactly as [`/auth/whoami`](design.md#whoami) shows it: the name RBAC and the audit
  log use, with the groups and extras the cluster's authentication configuration
  maps. A backend that records who did something records the same name Kubernetes does.
- `cluster`, only with [several clusters](clusters.md), is the one that answered. The backend
  compares it with the one it is about to act on: the same username can be another person on
  another cluster.
- `displayName` and `connector` are the session's, as `/auth/session` shows them
  ([session claims](design.md#session-claims)). `connector` is present only when one is
  configured. A backend can, for example, accept votes only from `room-pass` logins.
- **Never a token.** The backend learns who the user is; it cannot act as them in
  Kubernetes. A backend that needs that is a separate design question.

One header, not one per field. An ingress copies it whole, a backend parses one value,
and group names may hold commas, which a list in a header cannot carry safely.

A check with identity goes through the same [bounds](bounds.md) as a request to `/k8s`:
it counts against the session's request rate. The API server's answer is reused for 30
seconds per API server and token (never past the session's end), so a backend checked on every request
costs one SelfSubjectReview per user per 30 seconds. The answer depends only on the
token and the cluster's authentication configuration, so 30 seconds is how long a change
to that configuration can take to reach a backend. **Access decisions are not reused or
made here:** what the user may do in Kubernetes is still the API server's decision on
every `/k8s` request, and what the user may do in the backend is the backend's.

What the deployment must get right, because krm-foyer cannot check it:

- **The ingress removes the browser's copy of `Krm-Foyer-Identity`** before it adds
  krm-foyer's. Traefik's ForwardAuth does this for every header in
  `authResponseHeaders`, and Envoy Gateway for `headersToBackend`; the nginx recipe below
  overwrites it. The e2e suite sends a forged one through Traefik and Envoy Gateway and checks
  the backend never sees it.
- **The ingress passes `Krm-Foyer-Interruption` of a refusal on to the browser, and removes the backend's own.** The page's script reads in
  it that krm-foyer refused, and that the backend was not asked. The [helper](integration.md#your-own-backend) then sends a change with a new
  proof, if the same user has signed in again. A backend that sends this header could get a change twice. Every
  recipe below does both, and the e2e suite checks it in Chromium through Traefik, nginx and Envoy Gateway.
- **Only the ingress reaches the backend,** on a route that always asks the check, so
  that nothing can send it a header the check did not write. A NetworkPolicy admitting only
  the ingress to the backend's port is the way to enforce that.
- **The backend's route asks with `identity=true`.** A page-gate route (no identity)
  does not remove the header by itself, so a backend behind it would believe whatever the
  browser sent, and so would one that is also reached by a route without a check. The Envoy
  Gateway recipe, and [the `HTTPRoute`](ingress.md#sharing-one-domain) it goes beside, remove it on both.

## Recipes

**The Traefik and nginx recipes reach the application's own backends over plain HTTP.** That is
for a network where nothing else can read or change that hop, or reach those backends. On any
other, give them TLS and verify it, as the recipes do for krm-foyer: what they answer
[runs as the user](ingress.md#what-a-shared-origin-costs), and the identity they are given is
theirs to believe.

### Traefik

The e2e fixture runs the check's part of the Traefik recipe
([traefik-routes.yaml](../test/e2e/cluster/traefik-routes.yaml)), beside Gateway API
routes on the same origin: `/public/` is a domain backend behind the identity check, and
`/members/` pages behind the login gate. Its specs try a forged identity header, writes
without CSRF proof and from another origin, a signed-out page load and a signed-out script,
all through the real Traefik. krm-foyer's own prefixes on an `IngressRoute` run on another
host of the fixture ([routes.yaml](../test/e2e/cluster/room-pass/routes.yaml)). Both are written
after this recipe, not copied from it.

**Traefik, `IngressRoute` and ForwardAuth.** For a cluster that routes with Traefik's own
resources. krm-foyer's own prefixes stay on a plain route (or the
[`HTTPRoute`](ingress.md#sharing-one-domain)); only the application's routes get a middleware.

```yaml
apiVersion: traefik.io/v1alpha1
kind: Middleware
metadata: { name: foyer-identity }
spec:
  forwardAuth:
    # krm-foyer's Service, by a name its certificate holds, verified against its CA.
    address: https://krm-foyer.krm-foyer.svc/auth/check?identity=true
    tls: { caSecret: krm-foyer-ca }
    # Removes the browser's copy, then copies krm-foyer's.
    authResponseHeaders: [Krm-Foyer-Identity]
    trustForwardHeader: false
---
apiVersion: traefik.io/v1alpha1
kind: Middleware
metadata: { name: foyer-gate }
spec:
  forwardAuth:
    address: https://krm-foyer.krm-foyer.svc/auth/check?redirect=true
    tls: { caSecret: krm-foyer-ca }
    trustForwardHeader: false
---
# How Traefik reaches krm-foyer on the plain route: by the same name, verified the same way.
apiVersion: traefik.io/v1alpha1
kind: ServersTransport
metadata: { name: krm-foyer }
spec:
  serverName: krm-foyer.krm-foyer.svc
  rootCAs: [{ secret: krm-foyer-ca }]
---
# The backend and the file server have no use for the session cookie. Nor can they answer as
# krm-foyer. This comes after the check in every route below, so krm-foyer's own refusal keeps the header.
apiVersion: traefik.io/v1alpha1
kind: Middleware
metadata: { name: no-cookie }
spec:
  headers:
    customRequestHeaders: { Cookie: "" }
    customResponseHeaders: { Krm-Foyer-Interruption: "" }
---
apiVersion: traefik.io/v1alpha1
kind: IngressRoute
metadata: { name: voter }
spec:
  entryPoints: [websecure]
  routes:
    # krm-foyer's prefixes, whole segments: Traefik's PathPrefix is a plain string
    # prefix, so /stream would also catch /streams. A Service in another namespace
    # needs the CRD provider's allowCrossNamespace; or keep this route beside krm-foyer.
    - match: Host(`voter.example.com`) && (PathPrefix(`/auth/`) || PathPrefix(`/k8s/`) || PathPrefix(`/stream/`) || PathPrefix(`/_foyer/`))
      services: [{ name: krm-foyer, port: 443, scheme: https, serversTransport: krm-foyer }]
    - match: Host(`voter.example.com`) && PathPrefix(`/public/`)
      middlewares: [{ name: foyer-identity }, { name: no-cookie }]
      services: [{ name: voter-backend, port: 8080 }]
    # Pages behind the login gate. Files the pages load (scripts, images) stay public.
    - match: Host(`voter.example.com`) && PathPrefix(`/admin/`)
      middlewares: [{ name: foyer-gate }, { name: no-cookie }]
      services: [{ name: voter-web, port: 8080 }]
    - match: Host(`voter.example.com`)
      middlewares: [{ name: no-cookie }]
      services: [{ name: voter-web, port: 8080 }]
  tls: { secretName: voter-tls }
```

**On Traefik 3.8, keep all of a host's routes in one kind.** When a Gateway and an
`IngressRoute` serve the same host, Traefik 3.8 (seen on 3.8.3) no longer serves the
Gateway's routes ([traefik#14432](https://github.com/traefik/traefik/issues/14432)). The
recipe above uses `IngressRoute` alone. The e2e fixture mixes the two, so it runs
Traefik 3.7.

Traefik sends the check a `GET` with the browser's headers and its own `X-Forwarded-Method`
and `X-Forwarded-Uri`, and passes a non-2xx answer to the browser as it is: the `401`
`Status` to a script, the sign-in page or the `302` to a page load. Its `rule`s are
matched by length unless `priority` says otherwise; give the gated routes a priority when
they share an entry point with Gateway API routes, as the fixture does.

### nginx

**nginx, krm-foyer's own prefixes.** Whole segments, passed on as the browser sent them,
unbuffered, and with room for a large header: the answer to a login sets a session cookie of
up to 3,800 bytes, and with nginx's default of 4k for all of an answer's headers, a user whose
token is large gets a 502 in place of their login.

```nginx
location ~ ^/(auth|k8s|stream|_foyer)/ {
    proxy_pass https://krm-foyer.krm-foyer.svc;
    proxy_ssl_verify on;
    proxy_ssl_trusted_certificate /etc/nginx/krm-foyer-ca.crt;
    proxy_ssl_name krm-foyer.krm-foyer.svc;
    proxy_http_version 1.1;
    proxy_buffering off;
    # Longer than krm-foyer keeps a response open (30 minutes).
    proxy_read_timeout 1h;
    proxy_buffer_size 16k;
    proxy_buffers 4 16k;
}
```

**nginx, `auth_request`.** nginx accepts only 2xx, 401 and 403 from the check, and turns
the 401 into the login itself, so it does not use `redirect=true`. The page goes into
the login link as one `return_to` value, so it has to be encoded, and stock nginx has
no directive that encodes a variable for a query. The recipe uses
[njs](https://nginx.org/en/docs/njs/), which the official nginx images include: load it
at the top of `nginx.conf` with `load_module modules/ngx_http_js_module.so;`.

```nginx
# The page the browser asked for, encoded as one query value (foyer.js, below).
js_import foyer from /etc/nginx/foyer.js;
js_set $foyer_return_to foyer.returnTo;

location = /_check {
    internal;
    proxy_pass https://krm-foyer.krm-foyer.svc/auth/check?identity=true;
    proxy_ssl_verify on;
    proxy_ssl_trusted_certificate /etc/nginx/krm-foyer-ca.crt;
    proxy_ssl_name krm-foyer.krm-foyer.svc;
    proxy_pass_request_body off;
    proxy_set_header Content-Length "";
    # Set here, so the browser's own copies count for nothing.
    proxy_set_header X-Forwarded-Method $request_method;
    proxy_set_header X-Original-URI $request_uri;
    # The identity can be larger than the session cookie.
    proxy_buffer_size 16k;
    proxy_buffers 4 16k;
}

location /public/ {
    auth_request /_check;
    auth_request_set $foyer_identity $upstream_http_krm_foyer_identity;
    # Overwrites the browser's copy, with krm-foyer's or with nothing.
    proxy_set_header Krm-Foyer-Identity $foyer_identity;
    # Says to the page's script that krm-foyer refused, and why. Without this, nginx answers a 403
    # of its own, and the script cannot tell. What the backend says under that name is left out.
    auth_request_set $foyer_interruption $upstream_http_krm_foyer_interruption;
    add_header Krm-Foyer-Interruption $foyer_interruption always;
    proxy_hide_header Krm-Foyer-Interruption;
    proxy_set_header Cookie "";
    proxy_pass http://voter-backend:8080;
}

location /admin/ {
    auth_request /_check;
    error_page 401 = @login;
    # As for /public/. For a script whose session has ended, the line above comes first.
    auth_request_set $foyer_interruption $upstream_http_krm_foyer_interruption;
    add_header Krm-Foyer-Interruption $foyer_interruption always;
    proxy_hide_header Krm-Foyer-Interruption;
    proxy_set_header Cookie "";
    proxy_pass http://voter-web:8080;
}

location @login {
    # Relative, so the browser stays on the origin it used, whatever port nginx has.
    absolute_redirect off;
    return 302 /auth/login?return_to=$foyer_return_to;
}
```

```js
// foyer.js: the raw request target, path and query, as one query value. Every byte
// that would end the value or change its meaning (& = + # % and the rest) is
// percent-encoded, so krm-foyer decodes exactly the target the browser sent.
function returnTo(r) {
    return encodeURIComponent(r.variables.request_uri);
}

export default { returnTo };
```

**Put a backend that scripts change in a location like `/public/`, without the `error_page` line.** That
line answers a script with the login too. The browser follows it to the issuer, which is another origin, and the
script gets an error in place of the `401`: it cannot tell that [nothing was done](integration.md#your-own-backend).

An `add_header` in a `location` turns off every `add_header` of the `server` block around it. If you
have some there, such as `Strict-Transport-Security`, repeat them in these locations. `proxy_hide_header` and
`proxy_set_header` work the same way: what your `server` block hides or sets is not hidden or set here.

`$request_uri` is the raw request target, so the page comes back exactly as the
browser asked for it, its own encoding included. Put in the query as it is, it would not: the page's `&` starts a
parameter of the login's (`/admin/edit?name=x&tab=history` comes back as `/admin/edit?name=x`), its
`%26` and `+` are decoded once too often, and a parameter of the page's named
`return_to` or `oidc.login_hint` becomes the login's own. krm-foyer's login checks the
decoded value as a local path and refuses anything else, so it cannot send the browser
off-site. The e2e fixture runs this recipe as written here
([nginx-door.conf](../test/e2e/cluster/nginx-door.conf) takes it from this page), in
front of krm-foyer, and walks a login from a gated page with several parameters, with
percent-encoding and a literal `+`, and with parameters named like the login's own.

### Envoy Gateway

**Envoy Gateway, with a `SecurityPolicy`.** Its external authorization over HTTP
(`extAuth.http`) asks with the browser's own method, puts `path` before the page's own path and
query, and takes only a `200` for a yes, so it uses [the form with the page
appended](#the-page-appended). Beside [the `HTTPRoute`](ingress.md#sharing-one-domain)
and its `BackendTLSPolicy` for krm-foyer, under which Envoy asks the check over verified TLS too,
the gated pages and the domain backend each have a route and a policy of their own:

```yaml
# Pages behind the login gate. The policy goes before its route, which is open without it.
apiVersion: gateway.envoyproxy.io/v1alpha1
kind: SecurityPolicy
metadata:
  name: workspaces-pages
spec:
  targetRefs: [{ group: gateway.networking.k8s.io, kind: HTTPRoute, name: workspaces-pages }]
  extAuth:
    # What the check reads. Envoy sends no other header of the browser's.
    headersToExtAuth: [Cookie, Origin, X-CSRF-Token, Sec-Fetch-Mode, Sec-Fetch-Dest, Sec-Fetch-Site]
    http:
      backendRefs: [{ name: krm-foyer, port: 443 }]
      # Not pathOverride: the login would not know which page to return to.
      path: /auth/check/redirect=true
---
apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata:
  name: workspaces-pages
spec:
  parentRefs: [{ name: public }]
  hostnames: [workspaces.example.com]
  rules:
    - matches:
        - path: { type: PathPrefix, value: /admin }
      # This check says nothing about who the user is, so the browser may not either.
      filters:
        - type: RequestHeaderModifier
          requestHeaderModifier: { remove: [Cookie, Krm-Foyer-Identity] }
        # Only krm-foyer's own refusal has this, and Envoy answers that before it gets here.
        - type: ResponseHeaderModifier
          responseHeaderModifier: { remove: [Krm-Foyer-Interruption] }
      backendRefs: [{ name: workspaces-frontend, port: 8443 }]
---
# A domain backend that must know who the user is.
apiVersion: gateway.envoyproxy.io/v1alpha1
kind: SecurityPolicy
metadata:
  name: workspaces-domain
spec:
  targetRefs: [{ group: gateway.networking.k8s.io, kind: HTTPRoute, name: workspaces-domain }]
  extAuth:
    headersToExtAuth: [Cookie, Origin, X-CSRF-Token, Sec-Fetch-Mode, Sec-Fetch-Dest, Sec-Fetch-Site]
    http:
      backendRefs: [{ name: krm-foyer, port: 443 }]
      path: /auth/check/identity=true
      # Replaces the browser's copy with krm-foyer's.
      headersToBackend: [Krm-Foyer-Identity]
---
apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata:
  name: workspaces-domain
spec:
  parentRefs: [{ name: public }]
  hostnames: [workspaces.example.com]
  rules:
    - matches:
        - path: { type: PathPrefix, value: /public }
      # Not Krm-Foyer-Identity here: this comes after the check, and would remove its answer.
      filters:
        - type: RequestHeaderModifier
          requestHeaderModifier: { remove: [Cookie] }
        - type: ResponseHeaderModifier
          responseHeaderModifier: { remove: [Krm-Foyer-Interruption] }
      backendRefs: [{ name: workspaces-api, port: 8443 }]
---
# The backend believes the identity it is given, so only this Gateway's Envoy may reach it.
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata:
  name: workspaces-api
spec:
  podSelector: { matchLabels: { app: workspaces-api } }
  policyTypes: [Ingress]
  ingress:
    - from:
        - namespaceSelector: { matchLabels: { kubernetes.io/metadata.name: envoy-gateway-system } }
          podSelector:
            matchLabels:
              gateway.envoyproxy.io/owning-gateway-namespace: krm-foyer
              gateway.envoyproxy.io/owning-gateway-name: public
      ports: [{ port: 8443 }]
```

The network policy needs a network plugin that enforces it. Without one, any pod in the cluster
can name itself any user to this backend.

**Ask each route once without signing in, before anyone relies on it, and after every change:**

```bash
origin=https://workspaces.example.com
failed=0
expect() {
  got="$(curl -sS -m 10 -o /dev/null -w '%{http_code}' "$origin$2")" || true
  if [ "$got" = "$1" ]; then echo "ok: $2 is a $1"; else echo "WRONG: $2 is a $got, want $1"; failed=1; fi
}
expect 401 /auth/session # krm-foyer answers, through the gateway
expect 401 /k8s/api
expect 302 /admin/       # the gate sends a page load to the login
expect 401 /public/      # the domain backend's check refuses
[ "$failed" = 0 ]
```

A `200` on one of the last two is an open route. A policy protects only the
route it names, and one that names none, for a typo in `targetRefs`, leaves the route open to anyone,
with whatever `Krm-Foyer-Identity` they send. Its status does not tell: on Envoy Gateway 1.10.1 a
policy changed that way still said `Accepted`. One that is invalid, such as for a Service that does
not exist, closes its route with a `500`.

Leave `failOpen` out. With it, every request passes unchecked while krm-foyer cannot be
reached, and the domain backend is given whatever identity the browser made up. Without it,
nothing passes then. Envoy Gateway cleans a page's path before it asks
(`//` becomes `/`), and sends a browser that encoded a slash or a backslash in it to the decoded
path first, so the login returns to that path.

The e2e fixture runs this recipe and this check as written here, but for the host name. Its specs walk a login
from a gated page with the queries of the nginx ones, try writes without CSRF proof, from
another origin and claiming to be a `GET`, send forged identities, ask the domain backend
directly from another pod, and stop krm-foyer.

Gateway API's experimental `ExternalAuth` filter asks the same way: a `path` put before the
page's, the browser's method, and a `200` for a yes. No spec runs it.

### Recipes for several clusters

When krm-foyer serves [several clusters](clusters.md), a check with identity names one, as
[the check, per cluster](clusters.md#the-check-per-cluster) explains. The login gate asks
nothing about a cluster and stays as it is. The backend compares `cluster` in the identity
with the cluster it is about to act on.

**nginx, several clusters.** The name comes from the page's own address, here
`/teams/<cluster>/`, so one location serves them all.

```nginx
location ~ ^/teams/(?<foyer_cluster>[a-z0-9.-]+)/ {
    auth_request /_check_cluster;
    auth_request_set $foyer_identity $upstream_http_krm_foyer_identity;
    # Overwrites the browser's copy, with krm-foyer's or with nothing.
    proxy_set_header Krm-Foyer-Identity $foyer_identity;
    # Says to the page's script that krm-foyer refused, and why. Without this, nginx answers a 403
    # of its own, and the script cannot tell. What the backend says under that name is left out.
    auth_request_set $foyer_interruption $upstream_http_krm_foyer_interruption;
    add_header Krm-Foyer-Interruption $foyer_interruption always;
    proxy_hide_header Krm-Foyer-Interruption;
    proxy_set_header Cookie "";
    proxy_pass http://voter-backend:8080;
}

location = /_check_cluster {
    internal;
    # The question mark at the end leaves out the page's own query.
    rewrite ^ /auth/check?identity=true&cluster=$foyer_cluster? break;
    proxy_pass https://krm-foyer.krm-foyer.svc;
    proxy_ssl_verify on;
    proxy_ssl_trusted_certificate /etc/nginx/krm-foyer-ca.crt;
    proxy_ssl_name krm-foyer.krm-foyer.svc;
    proxy_pass_request_body off;
    proxy_set_header Content-Length "";
    # Set here, so the browser's own copies count for nothing.
    proxy_set_header X-Forwarded-Method $request_method;
    proxy_set_header X-Original-URI $request_uri;
    # The identity can be larger than the session cookie.
    proxy_buffer_size 16k;
    proxy_buffers 4 16k;
}
```

The name is in a `rewrite` and not in `proxy_pass`: with a variable there, nginx looks the
host up at every request and needs a `resolver`. The pattern keeps out what could end the
value, such as `&`; krm-foyer refuses the rest of what is no cluster name. nginx turns that
refusal (a 400 or 404) into a 500 for the browser, as it does every answer from a check but
2xx, 401 and 403. The backend is not reached.

**Traefik, several clusters.** ForwardAuth's address is fixed, so each cluster has a
middleware and a route of its own:

```yaml
apiVersion: traefik.io/v1alpha1
kind: Middleware
metadata: { name: foyer-identity-team-a }
spec:
  forwardAuth:
    address: https://krm-foyer.krm-foyer.svc/auth/check?identity=true&cluster=team-a
    tls: { caSecret: krm-foyer-ca }
    authResponseHeaders: [Krm-Foyer-Identity]
    trustForwardHeader: false
---
apiVersion: traefik.io/v1alpha1
kind: IngressRoute
metadata: { name: team-a }
spec:
  entryPoints: [websecure]
  routes:
    - match: Host(`voter.example.com`) && PathPrefix(`/teams/team-a/`)
      middlewares: [{ name: foyer-identity-team-a }, { name: no-cookie }]
      services: [{ name: voter-backend, port: 8080 }]
  tls: { secretName: voter-tls }
```

A backend that is about no cluster has one such middleware, for one fixed cluster. The e2e
fixture runs the nginx recipe as written here, and the Traefik one for two clusters.

**Envoy Gateway, several clusters.** The path is fixed there too, so each cluster has a
`SecurityPolicy` and a route of its own, with `path: /auth/check/identity=true&cluster=team-a`.
The fixture does not run this one; unit tests hold the check to the cluster in the options.

## How to deploy the gate

- **Gate page routes only.** JavaScript bundles and images are public by nature; gating
  them only turns an expired session into broken asset loads.
- **Never gate krm-foyer's own prefixes.** `/auth/` would loop. `/k8s` and `/stream` check
  the session themselves and answer a JSON 401.

**The gate is about experience, not security.** A frontend's files contain no data. What
protects the data is the API server checking the user's token on every `/k8s` and
`/stream` request. A missing or misconfigured gate only shows a page to a signed-out
browser, whose API calls then get 401. That is why the gate does not break
the [one-parser rule](ingress-decisions.md#why-routing-by-path-is-safe-when-forward-auth-is-not): it grants
nothing, so there is no decision for two parsers to disagree on.

It does not remove all frontend code either. A session can end while a page is open: it
reaches its absolute timeout or its token's expiry. Then `/k8s` answers 401 and the application
decides what happens next. An editor first offers to keep the user's draft, as
[Login and sessions](design.md#login-and-sessions) requires, and then calls
`login(returnTo)` from the helper. The gate handles arriving signed out; the helper
handles being signed out midway.

`/auth/check` belongs to the login side of krm-foyer. If login ever moves into a
separate program, the check moves with it.

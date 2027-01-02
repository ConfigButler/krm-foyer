# Service design

krm-foyer is a backend for frontend (BFF) for browser applications built on Kubernetes
APIs. It owns OIDC login and sessions sealed into the browser's cookie, proxies Kubernetes API requests with
the user's own credential, and hosts krm-stream resource
streams on the frontend's origin.

This document is the contract: what krm-foyer must do. Login, sessions,
the API proxy, bounds, streams and opt-in shared watches have implementation and tests.
Planned lifecycle requirements are marked below; the [roadmap](roadmap.md)
tracks the evidence still missing. A requirement is not a delivered guarantee until
its test exists and passes. The [vision](vision.md) explains why the service exists.

## Architecture and ownership

```mermaid
flowchart LR
    UI[Browser frontend] -->|HttpOnly session cookie| F[krm-foyer]
    F <-->|OIDC login and token exchange| IDP[OIDC provider]
    F -->|Native API with user credential| K[Kubernetes API server]
    F --> S[krm-stream gateway]
    S -->|Authorized watches| K
    S -->|Resource events through krm-foyer| UI
    O[Domain operator] <-->|Process resources and publish status| K
```

Deploy on the same origin as the frontend. An ingress or gateway routes krm-foyer's
prefixes (`/auth/`, `/k8s/`, `/stream`, `/_foyer/`) to it and everything else to the
frontend and any domain backend; krm-foyer does not host application files or forward
traffic outside its prefixes. Every service on that origin is inside the user's trust
boundary, since it can act as the signed-in user; see
[sharing one domain](ingress.md#sharing-one-domain).
A deployment has one configured OIDC provider, and one cluster or [several behind one
host](clusters.md). No particular identity provider or frontend framework is required.

The API is at `/k8s` on the origin, or at a path the deployment chooses (`-api-path`);
these documents write `/k8s` for it. The cluster is an https URL, and may have a path, for an API server that shares its host
with others: with `https://api.example.com/clusters/team-a`, the browser's `/k8s/api/v1/…`
is asked at `/clusters/team-a/api/v1/…`, and so is everything krm-foyer asks itself:
streams, shared watches, reviews and who the user is. The path is configuration, never the
browser's to choose or leave ([path hygiene](#access)). It is not an access rule: what a
user may do at the host's other paths is decided there. Whatever serves the path receives
every user's token, so it must be as trusted as the API server.

With [several clusters](clusters.md), `{cluster}` stands for one segment of both paths, and
the browser names a cluster there, as `target` for a stream and as `cluster` for
`/auth/whoami` and the identity check. A name chooses among paths of the configured host and
is no permission: the API server it leads to decides. Nothing krm-foyer learned about a user
from one cluster, who they are or what they may still read, is used for another.

krm-foyer terminates TLS itself from a mounted certificate, or
sits behind an ingress that terminates TLS. A renewed certificate is given to new connections
without a restart, open ones go on, and a pair that cannot be served leaves the old one in use
([a renewed certificate](ingress.md#a-renewed-certificate)). Both network models are supported, but
they are not equally safe: behind an ingress, the hop to krm-foyer carries session
cookies, and in plain HTTP anything that can observe that hop can take a session. Plain HTTP is acceptable only
where nothing but the ingress can reach krm-foyer; otherwise the ingress re-encrypts and
verifies krm-foyer's certificate. See [both TLS models](ingress.md#both-tls-models).
Its public URL is configuration: the OIDC redirect URI, same-origin and CSRF checks and return
paths use it, never `Host` or `X-Forwarded-*`. An ingress in front must be transparent: no
buffering of streams, and no authentication or header rewriting of its own on krm-foyer's
routes. `/auth/check` lets an ingress's external-authentication feature
(`auth_request`, ForwardAuth, Envoy's external authorization) act as a login gate for the application's pages, and tell a
domain backend on the same origin who the user is, as the API server names them, never
with the token. The helper's `requireSession()` handles the same navigation where no
ingress gate is configured. The check never decides on `/k8s` or `/stream` traffic. The [ingress decisions](ingress-decisions.md) explain why, and what would make
more worth revisiting.

krm-foyer has two halves. The **login half** (`/auth/...`) obtains the user's OIDC token
and seals it into the session cookie, which only krm-foyer can open. The **API half** (`/k8s`, `/stream`) takes the
user's token from one credential interface and sends the request with that token, and
the API server validates it and decides. The API half's contract is the user's own
token, checked by Kubernetes. Login is a convenience behind that interface: it could
later accept tokens obtained elsewhere, or move into a separate program, without changing
the API half.

The code keeps that split. `internal/session` keeps sessions and states its refusals in
its own terms (no session, not from this origin, no CSRF proof), with no HTTP answers.
`internal/auth` serves the login routes and is the credential interface: it is the one
place a session error becomes an answer. `internal/gate` asks that interface for a token
or an answer, holds every request to the [bounds](bounds.md), and cuts an open response
short when its session or its user's access ends; `/k8s` and `/stream` share it.
`internal/recheck` asks the API server whether a user may still read what they have open, and
`internal/checknow` takes [calls to ask now](#calls-to-check-what-is-open). `internal/proxy` takes a
request the gate let through, with its token, and knows nothing of sessions.
`internal/interruption` writes what
krm-foyer answers instead of the API server, as a `Status` or a page. `cmd/krm-foyer`
reads the configuration, one section per package, and wires them together.

| Component or team | Responsibility |
| --- | --- |
| krm-foyer | OIDC client, sessions, CSRF protection, fixed upstream routing, API proxy and stream host configuration |
| [krm-stream](https://github.com/ConfigButler/krm-stream) | Resource-stream protocol and reference Go gateway, recovery, projections and change suppression, optional watch sharing and browser draft/reconciliation primitives |
| Kubernetes | Discovery, persistence, RBAC, admission execution, API validation and write concurrency |
| Domain team | Resource contracts, admission rules, controller processing, trusted status and domain guarantees |
| Frontend team | Forms, resource queries, save intent, navigation and presentation of domain outcomes |
| Platform team | Deployment, grants that match each application, availability and upgrades |

Application-specific endpoints, DTO transformations, result aggregation and business plugins
are outside krm-foyer's scope; the [vision](vision.md#staying-small) lists what stays out.
Domain services and operators own those responsibilities. Streaming and reconciliation
come from krm-stream, not from a reimplementation here.

## API contract

| Route | Behavior |
| --- | --- |
| `/auth/login` | Start OIDC authorization-code login with PKCE, state and nonce; `return_to` names a local path to come back to, and `oidc.<name>` gives a configured [login parameter](#login-parameters) for the issuer |
| `/auth/callback` | Validate the callback and establish a session, then `303` to the return path |
| `/auth/session` | Return minimal identity/session state and CSRF information, never bearer tokens: `200` with `authenticated`, `issuer`, `subject`, `email`, `displayName`, `groups`, `connector` when configured, `expiresAt`, `csrfToken`, `csrfHeader` and `sessionsRecorded`, or `401` with `{"authenticated":false}`. See [session claims](#session-claims) |
| `/auth/logout` | CSRF-protected POST that clears the session cookie, ends the session's open responses and answers `204`. With [Valkey](#sessions-in-valkey) it ends the session for every copy of the cookie too, or answers `202` with `{"confirmed":false}` when [it cannot say so](#sessions-in-valkey); without, a copy goes on ([sessions](#sessions)). The caller then goes where it likes, `/auth/logged-out` by default |
| `/auth/logout/everywhere` | CSRF-protected POST that ends every session of the user and answers `204`. Any other answer means that it is not done, or not confirmed. See [your own sessions](#your-own-sessions) |
| `/auth/sessions` | The user's open sessions: a page with forms to sign out here or everywhere, or JSON when `Accept` names `application/json`. Its forms post to the same path. See [your own sessions](#your-own-sessions) |
| `/auth/check` | For an ingress's forward-auth: `200` when the browser is signed in and may make the request the ingress forwards (`X-Forwarded-Method`, with the CSRF rules of `/k8s` for a write), the `401` or `403` `/k8s` would give otherwise, or with `?redirect=true` a `302` to the login for a page load. With `?identity=true` the `200` carries `Krm-Foyer-Identity`, the API server's `userInfo` with the session's `displayName` and `connector`, for a domain backend. With several clusters it names one, `&cluster=<name>`. Never a token. At `/auth/check/<options><page>`, for an ingress such as Envoy that puts a prefix before the page's path, it takes every method, as the browser's. See [the check](auth-check.md#the-check) |
| `/k8s/api/...` | Proxy core Kubernetes APIs after stripping the API path: `/k8s`, or [another](clusters.md), which may name a cluster |
| `/k8s/apis/...` | Proxy grouped APIs, including CRDs and aggregated APIs |
| `/k8s/api`, `/k8s/apis`, `/k8s/version`, `/k8s/openapi/...` | Proxy discovery and schema endpoints |
| `/stream/v1` | A [krm-stream](https://github.com/ConfigButler/krm-stream/blob/main/spec/v1.md) resource stream (`GET`, the scope in the query): a watch opened as the user, or an opt-in shared watch guarded by API-server reviews. See [streams and editing](#streams-and-editing) |
| `/auth/whoami` | Who Kubernetes takes the user to be: a fresh SelfSubjectReview with the user's own token, answered as `200` with the API server's `userInfo` (username, UID, groups, extra), the session's `issuer` and `expiresAt`, `no-store`. With several clusters, `?cluster=<name>` says which, and the answer repeats it. Never tokens. See [whoami](#whoami) |
| `/_foyer/foyer.js`, `/_foyer/foyer.d.ts` | The [browser helper](frontend.md#getting-started-quickly), and its types |
| `/_foyer/config.js` | The API path, as the module the browser helper imports: `export const apiPath = "/k8s";`. The same for everyone, with no session |
| `/_foyer/access` | A page (`GET`) with what the user may do, from Kubernetes' own reviews: `namespace` lists the rules there, and `verb` and `resource`, with an optional `name`, ask "can I?". With several clusters, `cluster` names one. See [what may I do](#what-may-i-do) |

The start page (`/`), logout confirmation
(`/auth/logged-out`), probes (`/healthz`, `/readyz`) and static assets under `/_foyer/`
also exist. `/readyz` records that the issuer was discovered once, and, with
[Valkey](#sessions-in-valkey), that it was reached once; it is not a live check of either, nor
of the API server or shared-watch permissions.

Metrics are served on a listener of their own (`-metrics-listen`), never on the origin;
see [metrics](bounds.md#metrics). So is the [webhook for API servers](#ended-tokens-at-the-api-server)
(`-webhook-listen`).

For example, POSTing to
`/k8s/apis/workspaces.example.com/v1/namespaces/team-a/workspacerequests` creates a
resource through Kubernetes (the [vision](vision.md#what-it-takes-from-the-domain) follows
that request through its lifecycle). The response retains Kubernetes' status code and object shape.
Whether it succeeds is Kubernetes' decision alone.

Preserve bodies, Kubernetes `Status` errors, content types, relevant headers and query
parameters. Support pagination, selectors, native watches, CRUD, patch types, dry-run and
Server-Side Apply using their [native semantics](https://kubernetes.io/docs/reference/using-api/api-concepts/).
Clients choose concurrency preconditions and field ownership. The proxy must not force
apply, convert PATCH to PUT or automatically replay mutations after authentication recovery.
A lost response may already have committed a write.

The service has no hardcoded resource catalogue. Its initial transport scope covers ordinary
HTTP APIs, streaming logs and native HTTP watches. Exec, attach and port-forward require
separate upgrade-protocol support and tests; return an explicit unsupported error until
implemented. Any request asking to upgrade the connection (and any `CONNECT`) gets the
same error, whatever its path. The browser cannot supply an arbitrary upstream URL, and
under `/k8s` only the routes in the table above exist: the API server's other endpoints
(`/healthz`, `/metrics`, `/logs`, `/openid/...`) are not routes of krm-foyer.

**Service, node and pod proxy subresources are deferred** and get the same explicit
unsupported error. RBAC would still decide who may use them, but what sits behind them
is an arbitrary application, and an arbitrary application may change state on a `GET`.
krm-foyer cannot tell from the method, and a cross-site page can make a signed-in
browser send a `GET` by navigating to it; holding back the HTML that comes back happens
after the backend has acted. So when they are supported, **every request through a proxy
subresource, whatever its method, needs CSRF proof** and is refused without it, which
also means they cannot be opened by typing a URL into a tab. The
[upstream response](#upstream-responses) rules apply on top. Kubernetes' own `GET`s are
safe by API convention, so the rest of `/k8s` stays navigable.

### Upstream responses

Stripping request headers covers what goes up. What comes back crosses the same
boundary, onto an origin the browser trusts, and needs rules of its own. They hold for
every route, and matter most for aggregated APIs and, once supported, proxy
subresources, which return whatever their backend sends:

- **Content types are allowlisted.** JSON, YAML, Kubernetes protobuf and the watch
  stream types pass; `text/plain` passes for logs. Anything else, `text/html` above all,
  is held back, and so is a body with no content type. A pod log or a proxied service
  must not be able to serve a page that runs as the user on the shared origin. A
  `Content-Type` sent as more than one header field, or containing a comma, is held back
  too: a browser may pick a different value from the one checked. A `HEAD` response has
  no body, so it needs no content type.
- **Every proxied response carries** `X-Content-Type-Options: nosniff`,
  `Content-Security-Policy: default-src 'none'; sandbox` and `Cache-Control: no-store`,
  replacing anything upstream sent. A shared cache in front of the origin must never
  hold one user's answer for another. `/auth/session` and `/auth/check` are `no-store`
  too.
- **Response headers are allowlisted** (content type and length, `Audit-Id`, `Warning`,
  `Retry-After` and the API priority-and-fairness headers). Everything else is dropped,
  including `Set-Cookie`, which would reach every service on the origin, and
  `Access-Control-*`: krm-foyer is same-origin only and never grants CORS. Headers that
  arrive outside the checked response, in an informational (1xx) response or as
  trailers, are dropped with it.
- **Bodies reach the browser decoded.** Dropping `Content-Encoding` while passing a
  gzip body on would hand the browser bytes it cannot read. krm-foyer drops the
  browser's `Accept-Encoding`, so Go's transport asks the API server for gzip and
  decodes it transparently (it does not when the request already names an encoding),
  and the browser receives the body uncompressed with no `Content-Encoding`. The bound
  on response bytes counts decoded bytes, so a small compressed body cannot expand past
  it. A response that still carries a `Content-Encoding` field, even an empty one, is
  held back. Compressing
  towards the browser is a later performance choice, not part of the boundary.
- **Redirects are not followed and not passed on automatically.** A `Location` from an
  aggregated API could send the browser anywhere, so the user decides.

A held-back response is answered as an [interruption](#interruptions): code gets a
`Status` with status 502 and the reason, and a person browsing gets a page that
explains it. For a redirect, both carry the target. For held-back HTML, the page names
the content type; a bounded, escaped source preview is planned. Every interruption is
logged ([how](#interruptions)).

### Interruptions

krm-foyer is meant to be explorable in a browser, not only through a library. Opening
`/k8s/api/v1/namespaces/team-a/configmaps` in a tab shows the API server's JSON, exactly
as code would receive it. Wherever krm-foyer itself stands between the user and that
answer, it says so in a form the requester can read:

| Interruption | Status | For code | For a person browsing | Reached Kubernetes |
| --- | --- | --- | --- | --- |
| No session | 401 | `Status`, reason `Unauthorized` | A page with a **Sign in** link that returns to this URL | No |
| Upstream redirect | 502 | `Status` with the target in `details` | A notice naming the full target, with a link the user can follow when it is an absolute `http` or `https` URL; any other target is shown as text only | Yes |
| Upstream content held back | 502 | `Status` with the content type | A page naming the content type. Later: the response as escaped text, truncated at a bound | Yes |
| The [list of sessions](#your-own-sessions), or signing out everywhere, without [Valkey](#sessions-in-valkey) | 501 | `Status`, reason `NotImplemented` | The page `/auth/sessions`, which says so. Opened, it is no interruption | No |
| Signing out everywhere, and Valkey cannot be reached, or cannot say whether this session is open | 503 | `Status` saying that it is not confirmed | The page `/auth/sessions`, which says so | No |
| Session cannot be checked: [Valkey](#sessions-in-valkey) cannot be reached | 503 | `Status`, with `Retry-After` | A page saying so, with no retry loop. At `/auth/sessions` it can [sign out](#your-own-sessions) | No |
| Non-canonical path | 400 | `Status` naming the [path rule](#access) | A page saying so | No |
| An [`Audit-ID`](#audit-id) that is not one plain value | 400 | `Status` | A page saying so | No |
| Path under `/k8s` that is not an [API route](#api-contract) | 404 | `Status`, reason `NotFound` | A page saying so | No |
| Missing CSRF proof or cross-origin request | 403 | `Status` with reason `CSRFProofRequired` or `CrossOriginRequest`, never RBAC's `Forbidden` | A page saying so | No |
| The user's access ended while the API server's answer was being fetched, and none of it was passed on yet: its [recheck](bounds.md#the-recheck) said no | 403 | `Status`, reason `AccessEnded`. Asked again, the API server gives its own 403 | A page saying so | Yes, and it is a read |
| The same, and what the recheck heard is that the API server does not take the session's token any more, or that its person signed out | 401 | `Status`, reason `Unauthorized`. The helper calls it `signed-out`, so a page offers to sign in | A page with a **Sign in** link that returns to this URL | Yes, and it is a read |
| Unsupported protocol or subresource | 501 | `Status` naming what is unsupported | A page saying so | No |
| A `/stream/v1` request that is not a `GET` | 405 | `Status`, reason `MethodNotAllowed` | The same `Status`: only a `GET` is answered with a page | No |
| A [bound](bounds.md) reached | 429 for the request rate, for concurrent requests and for streams open; 502 for a response known to exceed its size bound before it starts | `Status` naming the bound, with `Retry-After` for the request rate | A page saying so | No for a 429; yes for a 502 |
| API server unreachable | 502 | `Status` | A page saying so | Perhaps: a connection can fail after the request was sent |

This table lists interruptions from the API gate and proxy. Once `/stream/v1` starts,
its protocol uses the [stream errors](#streams-and-editing) below. Login routes have
their own [failure responses](#login).

Rules:

- **A response under way is never replaced.** When a bound, or the end of the session,
  cuts short a response that has already started, the response is aborted and the
  request to the API server cancelled. An aborted response cannot pass for a complete
  one. See [cutting a response short](bounds.md#cutting-a-response-short).
- **The status code is the same in both forms.** Only the body differs. A client that
  checks the code sees one behavior.
- **Every interruption names its reason in a `Krm-Foyer-Interruption` header**, in both
  forms. The proxy passes no upstream header outside its allowlist, so the API server,
  or an aggregated API, cannot send it. A body is no such proof: any API can answer a
  `Status` with reason `CSRFProofRequired`. The header says krm-foyer answered, not that
  Kubernetes never saw the request: the last column says which reasons guarantee that.
  The helper resends a change only on `CSRFProofRequired` with this header, because
  then the change did not reach Kubernetes, and only if the same issuer and subject are still
  signed in. What one person asked for is never sent as another; only signing out of this
  browser is. For an application's own backend behind [`/auth/check`](auth-check.md), the ingress
  passes this header on, and removes a backend's own. The helper does not rely on the second alone: it
  sends a change again only when the session's CSRF token is another one than it sent. It calls a 401 `signed-out` only with this
  header: the cluster's own 401 leaves the session as good as it was.
- **A page is chosen only for a browser navigation:** a `GET` with exactly one
  `Sec-Fetch-Dest: document` field. Browsers set that header, page scripts cannot, and
  non-browser clients do not send it, so `fetch`, the helper and `kubectl`-style clients
  always get JSON. An iframe (`Sec-Fetch-Dest: iframe`), any other method, a repeated
  field or `Accept: text/html` alone gets JSON too.
- **Answers from Kubernetes are never replaced.** A 403 from RBAC, a 404 or a 409 is the
  API server's answer and reaches the tab as its JSON. Interruptions are only what
  krm-foyer itself decided. For a 403, [`/_foyer/access`](#what-may-i-do) is where a
  person can look into the refusal.
- **Every refusal is one log line**, whoever refused: `"msg":"refused"`, with `by`
  (`krm-foyer` or `kubernetes`), the `user` as the issuer named them once the request
  has a session, the `route`, method and path (never the query), and the reason. That is
  an interruption below 500; the API server's 401, 403, 409 or 422 on `/k8s`; and a
  stream's `FORBIDDEN`, `UNAUTHENTICATED` or `SCOPE_INVALID`, with the scope asked for.
  An interruption from 500 is a failure, not a refusal, and is logged as
  `"msg":"interruption"`; except when [Valkey](#sessions-in-valkey) cannot be reached, which
  would be a line for every request: the log says it once. What the API server wrote is never
  logged.
- **Permission is a link, never an action.** Following a redirect is a navigation the
  user starts; nothing is re-sent, and no request with a body is ever continued. An
  upstream HTML page is never rendered on the origin, with or without consent: consent
  to run unknown script as yourself is not consent anyone can meaningfully give.
- **The pages follow the [page rules](frontend.md#what-ships-in-the-binary):** no script,
  a strict Content-Security-Policy, `no-store`, and nothing about configuration beyond
  what the requester is allowed to see.

## Access

**Kubernetes alone decides what a request may do.** krm-foyer adds no access rules of
its own: whatever the user's RBAC allows is reachable through `/k8s` and `/stream`, and
whatever it refuses is refused by the API server, with the API server's answer. There is
no allowlist, so there is nothing to configure and no second set of rules to keep in step
with RBAC.

The consequence has to be said plainly: **a session on krm-foyer carries the user's full
Kubernetes access.** Any script running on the application's origin can use all of it.
Deploy krm-foyer for users whose grants match what the application needs, and keep the
origin to services you trust with that access. Limiting what an application may do
beyond RBAC is a separate, deferred design: [application scope](application-scope.md).

What krm-foyer still does on every request, none of it an access decision:

- **Path hygiene.** Non-canonical paths are rejected rather than normalized: encoded
  slashes, dot segments, empty segments (repeated or trailing slashes), percent-encoding
  of characters that need none (letters, digits, `-`, `.`, `_`, `~`), lower-case or
  malformed percent-encoding, raw characters RFC 3986 does not allow in a path
  segment, and what a less strict server could read as a dot segment (`..;`, `..%5C`,
  `%252E%252E`). The path forwarded is byte-for-byte the path received, minus the API
  path, after the API server's own path when it has one. Real Kubernetes clients never
  send such paths, and a scope layer added later can rely on there being one parse. The
  configured path is held to more: no percent-encoding, and no trailing slash, since
  client-go would write those differently from the proxy. krm-foyer does not start with
  one it refuses.
- **Request headers are allowlisted.** `Accept`, `Content-Type`, `User-Agent` and
  [`Audit-ID`](#audit-id) go to the API server, with the user's token as the only
  `Authorization`. Everything else the browser sends is dropped: its own
  `Authorization`, `Impersonate-*`, `Cookie`, forwarding headers and `Accept-Encoding`
  among them.
- **[Bounds](bounds.md)** on the request rate per session, concurrent requests per
  session and per replica, response duration and response bytes, each configurable with
  a documented default. Native watches are requests like any other: krm-foyer does not
  tell them apart, and the bounds do not need it to. They protect krm-foyer and the API server from a runaway page.
  They are not access rules and do not prevent export: a user allowed to list a
  namespace can retrieve all of it through repeated pages. Nor do they hold back a
  determined user, who can open another session; the API server's Priority and Fairness
  limits each user. There is no bound on page size, because it would not bound anything
  ([why](bounds.md#left-out-a-bound-on-page-size)).
- **Never a privileged service account** as a fallback for a user's request. The one
  identity of krm-foyer's own is the optional [shared-watch identity](#shared-watches):
  given explicitly, used for shared watches and the reviews that guard them alone, and
  never the pod's service account unless pointed at it.

### What may I do

Kubernetes already answers this question, and code should ask it there: a
SelfSubjectAccessReview through `/k8s` says whether the user may do one thing, and a
SelfSubjectRulesReview lists what they may do in a namespace. Without a scope layer,
those native answers are exactly what requests through krm-foyer will get.

For a person with a browser tab, `/_foyer/access` provides:

- **The rules for a namespace,** from a SelfSubjectRulesReview sent with the user's own
  token, as a table of resources and verbs. When Kubernetes marks the answer incomplete,
  which it does for authorizers that cannot list rules, or reports an error with it, the page
  says so in plain words.
- **A "can I?" form** (verb, resource, namespace, optionally a name) answered by a
  SelfSubjectAccessReview, which is authoritative for every authorizer. The form is a
  `GET`; asking changes nothing. A resource is written `deployments.apps` or `pods/log`, and
  the answer repeats the question with its API group: Kubernetes also answers about a
  resource that does not exist. When an authorizer failed, the answer is that Kubernetes
  could not tell, not a no.
- **A page only.** Code uses the native reviews above; a second JSON shape for the same
  answer would only be something to keep in step.
- **Signed-in users only, about themselves.** Anonymous visitors get the 401
  [interruption](#interruptions). Reviews are audited as the user, and rate-limited per
  session.
- **It shows no objects and changes nothing.** Rules and answers, not a resource browser.
- **What krm-foyer does not serve stays unserved.** RBAC may allow `pods/exec`, and the page
  then says that krm-foyer refuses it all the same.

| Situation | Status |
| --- | --- |
| Nothing asked | 200 with the forms; the API server is asked nothing |
| Not a question: a value that is not a name, given twice, or missing | 400, the page with the reason; nothing is asked |
| No cluster named when there are several, or one named when there is one | 400, the same |
| A cluster that is not served | 404, the same |
| The API server refuses the review | Its own status, and its message on the page |
| The API server fails, or redirects | 503 [interruption](#interruptions), never a no |
| The question is answered, and the rules for its namespace are not | 200 with the answer, and why the list is missing |

One review for the question and one for the rules, both within 10 seconds, are sent through
the gate, so they count as one request of the session.

**Review grants before deploying.** An existing application may enforce rules that its
users' Kubernetes grants do not express. Once krm-foyer serves those users, every grant
they hold is reachable from the browser, even if the frontend still calls the old endpoint. Likewise, existing
list/watch grants may reveal records that an application previously returned only as aggregates.
Audit effective grants and deploy required admission/read boundaries before enabling access.

If a migration narrows raw reads, coordinate the replacement read path: an old result handler
using the user's token will also lose those permissions. Admission cannot filter ordinary
resource reads. If a product instead adopts asynchronous acceptance, explicitly redefine
what may be stored and what may be processed before exposing creates.

### Calls to check what is open

What is open is [asked about again](bounds.md#the-recheck) every `-recheck-interval`. A program that changes
access can have it asked at once ([how to use it](live-access.md#a-call-to-check-now)). It is off unless
`-recheck-listen` is set, and then:

- **It is not a way in.** It has a listener of its own, apart from the origin, from metrics and from the
  [token webhook](#ended-tokens-at-the-api-server). A caller needs a client certificate of a CA that is for this listener alone. krm-foyer
  refuses to start if that file and the webhook's have a CA in common.
- **It decides nothing.** A call has the usual question asked, with the token of the person whose answer is
  open. Only the API server's answer ends anything.
- **It tells nothing.** The answer says whether the call was understood and whether the other pods were told. It is
  the same whether somebody has something open or not. No name is logged, or is in a metric.
- **A call is about a username and a cluster, a cluster, or everybody.** The username is the one the
  API server gives, asked with the person's own token once an answer has been open for a second, and compared
  exactly. Until krm-foyer knows it, or if nobody can say, every call about that cluster is about that answer.
- **No answer from before the call counts** for the checks that it leads to, also if it was still under way. Every
  matching open answer is checked, an answer that is just being opened among them. If one is being asked
  about already, it is asked once more after that.
- **It makes nobody else's answer too old.** One identity asks about all [shared streams](#shared-watches), at a limited
  rate, and a question that waits too long ends its stream. So an opening and a turn of the timer go on reusing
  the answers that there are, whatever is called. A stream that is opened within the time that an answer is reused, after a
  call about its user, is queued for a check because of that call too. So is anything opened within a second of
  it, since the API server may not have heard of the change. Up to 1000 calls are remembered for that; past it, they
  are taken to have been about everybody.
- **Twice: at once, and a second later,** for an API server that hears of a change later than the caller.
- **Every pod hears it,** through a channel in Valkey. Messages are sealed with a key derived from the
  [session keys](#rotating-the-session-keys) for nothing else, and for the name of the channel. Each has its
  sender, a number that rises, and the time. A pod takes none with a number that it has had from that sender,
  or that is more than a minute off. So nobody else makes one, or has one taken twice. A pod that has just
  started can take one again that is less than a minute old, which costs a check and no more.
- **A pod that listens again checks everything it has open,** since it does not know what it missed. It notices
  a connection that has gone silent within 4 seconds.
- **The caller hears what is known.** If Valkey did not take the message, the pod that was called still does its part,
  and says that the others were not told.
- **It is bounded.** One answer is checked once a second at most, and a pod checks at most 500 a second, whoever is
  named first. While krm-foyer does not know whose an answer is, it does not go before the others: every name is about
  it. [Shared streams](#shared-watches) have only what the timer and the openings leave of `-shared-watch-qps`,
  and at most half of it: one identity asks about everybody there, and who waits too long for an answer loses the stream.
  If nothing is left, the check waits, and the timer finds it. One whose question was just answered for another stream takes nothing. Calls that come together are one message.

## Login and sessions

Sessions live in the browser: the session, the user's ID token included, is sealed
(AES-256-GCM) into a Secure, HttpOnly, host-scoped cookie with keys only krm-foyer
holds. Page scripts cannot read it and the browser cannot open or change it, so the
token still never reaches the page in a form it can use. A session survives a restart, or a
replacement of the pod, with the same keys. Refresh is planned, with its own lifecycle
requirements below.

**Whether a session can be ended depends on Valkey.** With [Valkey](#sessions-in-valkey),
krm-foyer records which sessions are open, and a logout ends one everywhere: a copy of its
cookie is refused from then on. Without it krm-foyer stores nothing per session. Logout then
clears the browser's cookie and ends what is open, and a copy of the cookie is a session
until it expires.

**The session cookie is a bearer credential.** Whoever holds it can call krm-foyer as the
user, from anywhere, until the session ends. `HttpOnly` keeps it from
page scripts and `Secure` from plain-HTTP requests; neither keeps it out of a log file, a
co-hosted service that sees the `Cookie` header, or an unencrypted proxy hop. So
krm-foyer treats it like a token: it never logs it or puts it in a URL or error page.
**The session keys are worth every session.** Whoever reads them can open every cookie,
and with it read the user's token, and seal sessions of their own. They come from a
Secret the deployment creates and the chart only mounts.

### Login

- **The flow** is the authorization code flow with PKCE (`S256`), `state` and `nonce`,
  through `coreos/go-oidc` and `golang.org/x/oauth2`. The scopes default to
  `openid email profile`; `openid` is required, and `offline_access` is refused, because
  krm-foyer holds no refresh token until it can refresh. The redirect URI is the
  configured public URL plus `/auth/callback`.
- **A login in progress** is kept in the browser that started it: state, nonce, PKCE
  verifier, return path and expiry, sealed (AES-256-GCM) in a cookie of its own named after
  a hash of its state, `__Host-krm-foyer-login-<hash>` (Secure, HttpOnly, Lax, ten
  minutes). The browser can neither read nor change it, and krm-foyer holds nothing per
  login, so anyone starting logins crowds out no one else's. The callback's `state` names the cookie: it must carry
  exactly one of that name, sealed for that name and unexpired, and the `state` it seals,
  before anything else the callback says, an issuer's `error` included, is acted on. The
  callback clears that cookie whether it succeeds or not, so a callback of another browser
  or a guessed state finds nothing, and other logins in progress in the same browser, as
  two tabs start after a restart, each finish their own. A callback replayed with its
  cookie put back, which takes the browser itself, carries a code the issuer has already
  redeemed and refuses: authorization codes are single use. A browser keeps at most three
  logins in progress; starting a fourth ends the oldest.
- **The login cookie's key** is derived from the [session keys](#sessions), for login
  cookies alone, and the cookie names it. So any krm-foyer with the same keys can finish a
  login, and a login in progress survives a restart, a replacement of the pod and a
  [rotation of the keys](#rotating-the-session-keys). It needs no secret of its own: whoever
  has the session keys can make sessions without a login. A session cookie and a login
  cookie never open as each other, whatever name they are sent under. A copied login cookie
  works on every pod for its ten minutes, and is of no use without the issuer's code for
  that login, which the issuer accepts once.
- **The ID token** must come from the configured issuer, for krm-foyer's client ID,
  unexpired, signed by a key the issuer publishes and carrying this login's nonce. Its
  `email` is shown; the API server decides who it belongs to.
- **The return path** must be a local path: it starts with one `/` and not two, and
  holds only printable ASCII other than `\`, at most 2,048 bytes. Anything else, or
  `return_to` given twice, is refused before the issuer is involved. After login the
  browser goes to exactly that path, uncleaned.
- **A refused login** gets the [callback error page](frontend.md#what-ships-in-the-binary)
  with a stable reason (`login-not-in-progress`, `state-mismatch`, `nonce-mismatch`,
  `id-token-invalid`, ...) and a link to try again. An error code from the issuer is
  shown only if it is one OAuth or OIDC defines; nothing else the callback says is
  repeated on the origin. A refused token exchange is logged the same way: the issuer's
  HTTP status and an error code OAuth defines, never its description, URI or body, since
  an issuer may echo the request, client secret and code included. A refused ID token is
  logged by cause (`expired`, `audience-mismatch`, `issuer-mismatch`, `not-yet-valid`,
  `signature`, `keys-unavailable` or `invalid`), never the verifier's error, which quotes
  the token's claims and the issuer's key-set response.
- **Until the issuer's discovery document has been read,** `/auth/login` answers 503 and
  `/readyz` fails; `/healthz` does not. krm-foyer keeps trying in the background.

### Login parameters

An application chooses login options in its own links and QR codes; the deployment
decides which options exist. `-login-config-file` (chart: `login`) names extra query
parameters for the issuer's authorization endpoint, by the issuer's own names:

```yaml
authorizationParameters:
  connector_id: {default: audience, allowFromRequest: true, allowedValues: [audience, operator]}
  login_hint: {allowFromRequest: true}
sessionClaims:
  connector: /federated_claims/connector_id
```

A link gives a value as `oidc.<name>`:
`/auth/login?return_to=%2F&oidc.connector_id=audience&oidc.login_hint=opaque-value`.
krm-foyer recognizes no product and interprets no value; the names above are Dex's.

- **Only what is configured is sent.** A parameter's default is sent when the link gives
  none, and a value the link gives replaces it when `allowFromRequest` allows. With
  `allowedValues`, only those values are sent, the default among them. A link carries
  values, never permission: a QR generator's own list is a convenience, not a check.
- **Anything else is refused before a login starts**, with a 400 `login-parameter-refused`
  and nothing sent to the issuer: an unknown `oidc.*` name, a value for a
  configuration-only parameter, a value not on the list, a repeated or empty value, a
  value over 512 bytes, more than 1,024 bytes of names and values in all, or a query Go
  would only read in part. A login whose cookie, holding the return path and the
  values once escaped, sealed and encoded, would exceed 4,000 bytes gets a 400
  `login-too-large` instead of a cookie the browser would drop. The error page never repeats the value, and no value is
  logged.
- **krm-foyer's own parameters cannot be configured**, so no link can reach them:
  `client_id`, `redirect_uri`, `response_type`, `response_mode`, `scope`, `state`, `nonce`,
  `code_challenge` and `code_challenge_method`; `request` and `request_uri`, which would
  replace the request; and the credentials `client_secret`, `client_assertion` and
  `client_assertion_type`. Such a configuration stops krm-foyer at start. Scopes stay
  `-oidc-scopes`, trusted configuration; the endpoint stays the discovered one.
- **A value is query data, encoded once,** never trimmed, folded or otherwise changed.
  `return_to` is krm-foyer's and never goes to the issuer.
- **A failed login offers the same choice again** for the transaction's lifetime: its
  retry link repeats the values of parameters with `allowedValues`, such as a connector,
  and never a free value such as a hint, which is opaque and may be anyone's. After
  that, the application gives a fresh link.

Whether a hint or a room code is valid, and which connector makes someone a voter, is
for the issuer and its integration to decide; krm-foyer has no tests of their meaning.
An issuer that needs state of its own across its redirects, such as a handoff cookie,
keeps it in that integration.

### Session claims

`/auth/session` shows who the issuer says the user is, from the verified ID token only:
`displayName` (a string, at the JSON Pointer `sessionClaims.displayName`, `/name` by
default), `groups` (a list of strings, `/groups` by default) and, when
`sessionClaims.connector` is set, `connector` (a string). A claim that is missing, or
null, is empty: `displayName` is `""` and `groups` is `[]`, always present, and
`connector` is left out. A claim of another type fails the login with
`session-claims-invalid` (502). The shape is fixed: never a bag of whatever the token
carries.

The connector a link asked for is a request; the one `/auth/session` shows is the
token's claim, and the first never becomes the second. These are for the application
to show. Kubernetes decides access, by its own mapping of the token, which
[`/auth/whoami`](#whoami) shows.

### Whoami

`GET /auth/whoami` creates a SelfSubjectReview with the session's own token, through
the gate, so the per-session bounds hold, to the configured API server (with several, the
one `?cluster=` names, which it must do once) over verified
TLS, bounded at 10 seconds, refusing redirects. It answers the API server's `userInfo`
as it gave it, with the session's `issuer` and `expiresAt`. Its groups are the API
server's mapping, apart from the issuer's groups `/auth/session` shows. A missing,
invalid or expired cookie gets the 401 [interruption](#interruptions). A refusal from the
API server is passed on with its status and `Status`. A failure, or an answer naming no
user, is a 503: krm-foyer never infers a username from a claim and has no other
credential to try. It shares one implementation with the reviews of
[shared watches](#shared-watches).

### Attribution

[gitops-reverser](https://github.com/ConfigButler/gitops-reverser) names a commit's
author from two fixed keys of the Kubernetes user's `extra`, in audit events and
admission requests:

| Key | Signed claim | Use |
| --- | --- | --- |
| `configbutler.ai/claims/display-name` | `name` | Git author name |
| `configbutler.ai/claims/email` | `email` | Git author email |

They are UserInfo extras, not HTTP headers. krm-foyer already sends the user's signed
ID token, which carries both claims; the cluster operator adds the mapping to the JWT
authenticator's `claimMappings` in the API server's
[structured authentication configuration](https://kubernetes.io/docs/reference/access-authn-authz/authentication/#using-authentication-configuration):

```yaml
extra:
  - key: configbutler.ai/claims/display-name
    valueExpression: "claims.?name.orValue('')"
  - key: configbutler.ai/claims/email
    valueExpression: "claims.?email.orValue('')"
```

That is a fragment to merge into the authenticator, not a replacement of its issuer,
audiences, username, groups or validation rules; keep its email verification policy.
A missing claim maps to an empty value, which leaves the key out. krm-foyer sets no
`Impersonate-Extra-*` or `X-Remote-*` header, and strips any a browser sends:
impersonation or front-proxy authentication would change who establishes identity.
Nothing a link, a query or a header says reaches the author. `/auth/whoami` shows the
mapped extras; the e2e suite also checks them in the audit event of an accepted write
and in the admission request a validating admission policy received.

### Audit-ID

Kubernetes lets a client choose the ID its request has in the audit log, with an
`Audit-ID` header. A page may do so through `/k8s`, so that a tool reading the audit log
can tell which change a write belongs to: gitops-reverser reads a change key from
`chg-<key>.<n>`. krm-foyer passes the header on byte for byte and never makes one up;
without it the API server uses a UUID. The response's `Audit-Id` says which ID was used.

**It is a label, never an identity.** The audit event names the user the API server
authenticated, whatever the ID says. Nor is it unique unless its sender makes it so: use
a new one for each request, and never treat one from the log as proof of who wrote it.

It must be sent once, as 1 to 128 printable ASCII characters without spaces. Anything
else is refused before Kubernetes sees the request, not dropped: a write that lost its ID
would succeed without the link its sender relies on.

### Sessions

- **The cookie** is `__Host-krm-foyer-session`: `Secure`, `HttpOnly`, `Path=/`, no
  `Domain` (the `__Host-` prefix makes browsers insist on all three, so no other host can
  set it) and `SameSite=Lax`. Lax rather than Strict, because the browser arrives back from
  the issuer by a cross-site navigation, and a link to a `/k8s` URL should open signed in;
  every request that changes state needs CSRF proof regardless.
- **Its value** is unpadded base64url, with exactly one spelling, of a format version, the
  ID of the key that sealed it, a random nonce, and the session encrypted and
  authenticated with AES-256-GCM: issuer, subject and email, the ID token, a random
  session ID, the CSRF token, and when it was issued and when it ends. The version, the
  key's ID and the cookie's name are authenticated with it, so a cookie of another
  version, key or purpose is no session. Anything that does not open, holds anything
  but a whole session, or has more than one cookie of that name, is no session, and
  never reaches the API server: choosing between two cookies would be a guess.
- **The keys** come from `-session-keys-file`: one to four keys, one per line, 32
  random bytes each in standard base64. The first seals every new cookie; every one opens
  the cookies it sealed. Each is used through keys derived from it (HKDF-SHA256), never as
  it is: for session cookies and for login cookies apart, one to encrypt and one for the ID
  a cookie names it by. Without the file, with a key that is not 32 bytes, or with a key
  repeated, krm-foyer does not start: it never makes keys of its own, which would end every
  session at the next restart. They are [rotated in three steps](#rotating-the-session-keys).
- **Login issues a new session**, with a new ID and CSRF token, and ends the one it replaces
  in that browser, as a logout does. A session an attacker planted in the browser before
  login never becomes the signed-in one.
- **A session ends** at its absolute timeout after login (`-session-absolute-timeout`,
  8 hours by default) or its ID token's expiry, whichever is first, in whole seconds, by
  krm-foyer's clock, on every request. That is fixed at login: no request, restart or
  reconnect renews it, and there is no idle timeout and no refresh yet. The cookie's
  `Max-Age` is the same time; a browser that keeps the cookie longer gains nothing.
  Lowering the timeout shortens sessions already issued too: it is measured from the
  time the cookie was issued.
- **The cookie is set only at login** and cleared only at logout. No ordinary response
  renews it, so a response that races a logout cannot set the cookie again.
- **It fits in a cookie,** or the login is refused. Browsers keep a cookie whose name
  and value are 4,096 bytes at most and drop a longer one silently; krm-foyer seals at
  most 3,800 bytes of value, which leaves the token about 2,600 bytes: a Dex token with
  30 groups is about 2,100. A login whose session does not fit gets
  `session-too-large` (502) and no cookie: the token is never cut short, split across
  cookies or kept on the server. Ask the issuer for fewer claims, not krm-foyer for a
  larger cookie.
- **Logout** is a CSRF-protected `POST /auth/logout` that clears the cookie. It ends the
  responses the session has open, within the
  [session-check interval](bounds.md#the-session-check). With [Valkey](#sessions-in-valkey) it
  ends the session itself, and so that holds on every pod. Without, a process ends only what it
  has open itself, and a copy of the cookie, taken before, authenticates until the session's end:
  after logout, after another login, after a restart, and on any process with the key. A request
  already in flight when the logout arrives may complete. The frontend closes its streams and
  forgets its session and CSRF token on logout. Without a session, the same origin is required
  all the same: a browser keeps its cookie back from another site's form, but would still clear
  it if the answer said so.
- **One replica or several.** The chart installs one, and [more](several-replicas.md) when
  asked, which takes [Valkey](#sessions-in-valkey): without it, a pod does not find out about a
  logout at another. Any pod serves any session and finishes any login, so both survive a
  rollout. The per-session [bounds](bounds.md) are each pod's own.

Use a maintained OIDC library. Bind login transactions to the browser; validate issuer,
audience and callback state; accept only validated local return paths. Issue a new
session at login, enforce absolute and token expiry and serialize supported refreshes per
session. Reject requests when session validity cannot be established. The configured issuer must provide a
credential accepted by the cluster; an arbitrary OIDC login or access token is insufficient.

Unauthenticated API requests return a documented 401 login-required response, not an HTML
redirect; a person browsing gets the same 401 with a sign-in link (see
[interruptions](#interruptions)). An optional framework-independent helper handles login navigation and return paths.
Expose authentication-required state before navigation so an editor can offer draft copy-out
or an explicitly designed preservation flow. A 403 represents permission denial, not a login
loop. Bound refresh attempts and report persistent issuer/cluster configuration errors.

Require CSRF proof and same-origin checks for mutations, logout and, once supported,
every request through a proxy subresource. A mutation is any method but `GET` and `HEAD`.
It needs both:

- **CSRF proof:** exactly one `X-CSRF-Token` header field, equal to the session's CSRF
  token, which `/auth/session` returns to pages on the origin. A page on another site
  cannot read it. The forms of [`/auth/sessions`](#your-own-sessions) run no script, so they
  alone carry it in their body. A token in a body counts nowhere else, and one in a query never.
- **The same origin:** exactly one `Origin` field, equal to the configured public origin;
  or, with no `Origin` at all, exactly one `Sec-Fetch-Site: same-origin`. When `Origin`
  is present it decides. Page scripts can set neither header.

A repeated field is a refusal, never a choice between its values. Either refusal is a
403 [interruption](#interruptions) whose reason (`CSRFProofRequired` or
`CrossOriginRequest`) is not RBAC's `Forbidden`, and the request never reaches the API
server. Strip browser-supplied
Authorization, impersonation and untrusted forwarding headers; never forward the session
cookie to Kubernetes. Pin upstream destinations, verify TLS, bound request/stream resources
and avoid credential/body logging. HttpOnly does not prevent malicious same-origin JavaScript
from making requests as the user.

### Sessions in Valkey

With `-valkey-address` (chart: `valkey.address`), krm-foyer keeps a record of every open
session in [Valkey](session-store.md). **A cookie without a record is no session.** So removing
the record ends the session, on every pod, for every copy of its cookie.

**What is stored.** The cookie still holds the session, the token included. Valkey holds, per
person, an index of their open sessions, and a record for each:

| Key | Value |
| --- | --- |
| `<prefix>:{<person>}:sessions` | The handles of the sessions, sorted by when they end |
| `<prefix>:{<person>}:session:<handle>` | Sealed: when the session began, ends, and was last used, and the browser and system, such as "Firefox on Linux" |

With the token webhook there are [a few more](#ended-tokens-at-the-api-server).

- **The person** is a SHA-256 hash of the issuer and the subject. Nobody reads a name in it, but
  somebody who knows both can work out the hash, and then see how many sessions that person has
  and when they end.
- **The handle** is a hash of the session's ID. Nobody can sign in with it.
- **The seal** is AES-256-GCM, with a key derived from the [session keys](#sessions) for these
  records alone, and is bound to the key's whole name. So nobody without the session keys can
  make a record, and one that was copied to another session or person does not open.
- **No token, cookie, session ID, CSRF token, email address or subject is in Valkey**, and no
  `User-Agent`: the browser and system are names from krm-foyer's own short list.
- **Both expire by themselves:** a record when its session ends, the index with its last session.

**How it is asked.**

- **Every request with a session asks,** before anything else is done with it: `/k8s`, `/stream`,
  `/auth/session`, `/auth/check`, `/auth/whoami`. It never takes the answer to a question that was
  asked before it came: that could be from before a logout.
- **An open answer asks at every [session check](bounds.md#the-session-check).** An answer that is at
  most a second old will do for it.
- **A session is open only if it is in the index and its record opens.** If either is lost, the
  session has ended.
- **Logging in records the session before the browser gets its cookie.** If it cannot be
  recorded, nobody is signed in.
- **Logout removes both, in one step, and then answers 204.** From then on no pod that reaches
  Valkey accepts the cookie. Its CSRF proof comes from the cookie itself, so a logout works while
  Valkey is down.
- **A 204 confirms only what is known:** every session in the request was removed from Valkey, or
  had expired. A cookie that does not open gets a 202, as another pod may have its key, and so does
  the fifth session in one request and any after it: no browser sends those. A request with no
  session cookie gets a 204 that says no more than that it had none to end. It gets a 202 while
  this pod knows that Valkey is down, or still has a logout to write, which can be that of another
  tab of the same browser. Of a logout that waits at another pod it does not know.
- **When a session was last used** is written at most once in 5 minutes, and only over a record
  that is still there. A request counts as use, and so does an answer that stays open, such as a live
  view. If the pod has too much to write, a later request writes it. It never brings a session back, and
  never makes one last longer.
- **A pod that has handled the end of a session, or has once heard of it from Valkey,** refuses it
  from then on, whatever Valkey says later, and even if an answer from before the logout arrives
  late.
- **What has no answer after half its time is sent once more,** on a new connection, while the first
  still waits; the answer that comes first counts. When Valkey's node is lost, connections can lead
  nowhere, and nothing says so. New ones can too, for a while, [depending on the port they come
  from](session-store.md#when-it-is-down): so each takes one at random. Of a login, only the
  permission to write is asked for twice (`WATCH`), and the connection that answers first is the
  only one that writes. If that one goes silent right then, the login fails: two that may write are
  how an ended session could come back.
- **What was sent can reach Valkey late,** minutes after krm-foyer gave up on the connection. If a login
  was sent again because its connection broke, the late one does nothing: Valkey carries it out only if
  nobody has written that session's record since it was sent. So it never brings a session back that has
  ended. A late logout ends what has already ended. A late logout everywhere also ends what that person
  began after it: they sign in again.
- **One session has one question under way at a pod,** and one of each kind of write. Whatever else
  it wants meanwhile waits for the next one, together. So a session that sends thousands of requests
  or logouts at once takes no more of Valkey than any other, and nobody else notices. This is kept per
  session, until the session ends; a cookie that does not open leaves nothing behind. A person can have
  many sessions, and each counts for itself.
- **A pod has 32 questions and 16 writes under way at most.** One more at a time goes beside them: to
  write a logout that still has to be written, or to see whether Valkey takes writes again. The regular
  look at how Valkey is takes one of the 32. The others wait in the order they came. A request that has no answer
  after 5 seconds gets a 503, also for a session that was open a moment ago: a crowd must not let a
  session in that ended elsewhere. An open answer goes on, as it does when Valkey cannot be reached:
  until 10 minutes after Valkey last said that its session is open, and no longer, however often it
  was asked about in vain. Its question stays in the queue, so the next session check knows the
  answer. None of this counts as a Valkey that is down.

**When Valkey cannot be reached,** or this pod alone cannot reach it:

| | What happens |
| --- | --- |
| A session that this pod last saw open in Valkey less than 10 minutes ago | Goes on, streams too |
| Any other session | 503 `ServiceUnavailable` with `Retry-After`, after at most 5 seconds ("How long Valkey may take"). The cookie stays, so it works again once Valkey is back |
| Signing in | Refused, with an error page that says why (`session-store-unavailable`) |
| Logout | The cookie is cleared, this pod refuses the session at once, and keeps trying to remove the record. The answer is `202` with `{"confirmed":false}`, and the helper then shows that it is not confirmed everywhere |
| [Signing out everywhere](#your-own-sessions) | 503: it may have happened or not. The cookie stays, so that the user can try again |
| The page `/auth/sessions` | 503, without a list, and "Sign out here" works. At a pod that cannot say whether the session is open, the page says that, and nothing about the user |
| A pod that starts | Is not ready until it has reached Valkey once, and done there all that it will have to do. Its log says what fails |

The 10 minutes are a trade. Shorter turns a restart of Valkey into an outage of krm-foyer. Longer
leaves a session usable for longer at a pod that could not hear that it ended. Once Valkey counts as
down, requests no longer ask; the pod itself tries again every second, and they ask again once it
succeeds.

**How long Valkey may take.** A question gets 1 second, a login or a logout 2, the second attempt
included. An answer that says no is an answer, and is not asked for again. A request waits longer than
that second only for its turn, or because it has to have an answer and there was none (below), and 5
seconds at most. That is for a pod that has more to do than it has CPU for. Once Valkey is known to be
down, nobody waits for a turn any more. The one request in 5 minutes that also writes when its session
was last used waits for that too, 1 second at most.

**Valkey counts as down** once a question fails: at once if the connection is refused, and after that
second if nothing comes. The one exception is a question without an answer while Valkey has
answered somebody who asked later. Then only that one answer is lost. If this pod saw the session open
less than 10 minutes ago, it goes on. If not, as for everybody who comes to this pod for the first
time, the request asks again within its 5 seconds, 5 questions at most, and gets the 503 only after
that. Everybody else goes on asking. A Valkey that stops answering has answered nobody who asked
after that, so it is found out within about a second however many ask, also if answers from before
still come in; two at worst, if those had every turn.

**Silence is not taken for an outage at once** by a request that cannot go on without an answer, as its
session is new to this pod. A pod that just started, and gets hundreds of people at once on a node with
little CPU, can go without any answer for a second or two while Valkey is well. So in the first 5
seconds after a silent Valkey counts as down, such a request waits until the pod hears from it again, and
then asks. It gets its 503 when those seconds are over, or its own 5. Whoever comes later gets it at once,
and so does everybody who comes when Valkey refuses, as that is an answer: whoever waits by then hears of
it when the pod tries again, a second or so later. Nobody gets in by waiting.

**When Valkey answers and takes no writes** (its disk is full, or a primary has lost its replicas),
signing in, signing out, here or everywhere, and a pod that starts go as in the table: nobody signs
in, and no new pod becomes ready. Everybody who is signed in goes on, for as long as it lasts: a write that is refused never
counts as a Valkey that is down. **A logout then does not reach the other pods for as long as that
lasts,** and not for 10 minutes only: they ask Valkey, and it still says that the session is open. So a
copy of the cookie goes on working there, until Valkey takes writes again or the session expires.

**What stays open:**

- **A pod that is cut off from Valkey does not hear of a logout at another pod,** here or everywhere,
  not even of one that was answered with a 204. A session that it last saw open less than 10 minutes ago goes on
  there until those 10 minutes are over, for a copy of the cookie too. When Valkey itself goes down
  just after a logout, that is so at every pod that had not asked about the session since.
- **A logout while Valkey is down, at a pod that stops before Valkey is back.** The pod keeps trying
  while it stops, for 25 seconds at most. After that the record stays, and a copy of the cookie
  works again until the session ends. That is why the answer says that it is not confirmed. It is
  [counted, and logged](bounds.md#what-is-measured).
- **Somebody who can write to Valkey** can end sessions, by removing records. They can make none,
  and sign in as nobody. But if they kept any record of a session from before its logout, put it
  back under its name, give it any place in the index, and have a copy of that cookie, then that
  session goes on until it expires, except at a pod that has heard that it ended. So Valkey needs a
  password, TLS and a NetworkPolicy, and krm-foyer needs
  [a user of its own](../charts/krm-foyer/README.md#sessions-in-valkey).
- **A Valkey that loses data.** If it loses records, those people sign in again. If it loses the
  *removal* of one, such as the last second before a crash, that session is back. So it must write
  to disk at once (`appendfsync always`), and must not make room by removing keys
  (`maxmemory-policy noeviction`).
- **A token that somebody took from elsewhere,** unless the API server
  [asks krm-foyer about it](#ended-tokens-at-the-api-server).
- **A session that no browser shows.** Two logins that finish at the same moment in one browser both
  stay open, and a login that Valkey answers too late can leave a record that nobody has a cookie
  for. Both count as sessions of that person until they are ended or expire.

### Your own sessions

`/auth/sessions` shows people where they are signed in, and lets them sign out here or
everywhere. It works for every application on the origin.

- **The list** has the user's open sessions: this browser's first, and then the latest login
  first. Each has the browser and system, when it began, when it was last used (some minutes
  behind at most, and now for this browser) and when it ends. One that began under a longer
  `-session-absolute-timeout` ends by the one of today, and is not listed after that. Nothing in it
  names a session: no ID, handle or cookie.
- **Whose sessions** comes from the session in the sealed cookie, and from nothing else in the
  request. A person is an issuer and a subject together, so the same subject at another issuer
  is somebody else.
- **The browser and system** are words of krm-foyer's own, such as "Firefox on Linux". It looks
  for them in the first 512 bytes of the `User-Agent` at login, and shows nothing else of it.
- **It is bounded.** The list holds 100 sessions at most, and then says that there may be more. It
  gives no number: krm-foyer would have to read every record to know which are still open.
  Signing out everywhere ends all of them, shown or not.
- **Signing out here** is the [logout](#sessions) of this session. **Signing out everywhere**
  ends every session of the person in one step, and clears this browser's cookie. A login after
  it is a new session, and stays, but for [one rare case](#sessions-in-valkey): a request that reaches
  Valkey late. What the other browsers have open ends at their next
  [session check](bounds.md#the-session-check).
- **Signing out everywhere has a route of its own,** `/auth/logout/everywhere`, and is no option
  of `/auth/logout`. A krm-foyer that does not know it, such as an old pod during a rollout,
  refuses it. It would overlook an option, and answer `204` for the one session it ended.
- **It does not reach a pod that is cut off from Valkey,** which goes on with a session it knows for
  [up to 10 minutes](#sessions-in-valkey). Nor does it reach a pod without `valkey.address`, such as
  an old one while Valkey is being [turned on](session-store.md#turning-it-on). A pod
  cannot see either from where it is, so the page after it says that in rare cases another browser can
  go on for up to 10 minutes. The second case ends with the rollout.
- **It never says "done" when it may not be.** If [Valkey](#sessions-in-valkey) cannot be reached, the
  answer is a 503: it may have happened or not, and the cookie stays, so that the user can try
  again. If it did happen, that next try finds no session, and gets a 401, or a page that
  explains it. The page after a sign-out here that is not confirmed names no cause, since
  [there are several](#sessions-in-valkey). A cookie that does not open is called that, and not
  "signed out": another pod may have its key.
- **Signing out here works while nobody can say who is signed in.** With Valkey down, a pod that has not
  seen the session within 10 minutes shows the page without a list and without a name, because the
  session may have ended. The form's proof comes from the cookie, as for every logout.
- **Without Valkey** there is no list. The page says so, and offers signing out here.
  Asking for everywhere is a 501. `sessionsRecorded` in `/auth/session` says it in advance.
- **The issuer's own session goes on.** So signing in again may not ask for a password. The page
  says that too.
- **So does a token that another client keeps,** such as `kubectl` on somebody's disk, and the page says
  so. It works until it expires, and the client may renew it. If the API server
  [asks krm-foyer about tokens](#ended-tokens-at-the-api-server), signing out everywhere ends those too. The
  list then has these programs as well, and the page says how `kubectl` signs in again.
- **The forms answer with a page,** never with a redirect to one: anybody can make a link to a
  page that says "you are signed out everywhere". Anybody can link to `/auth/logged-out` too, so
  it looks whether the browser is signed in, and says so if it is.

### Ended tokens at the API server

With `-webhook-listen` (chart: `tokenWebhook`), krm-foyer is also an authorization webhook: the API server
asks it about each request whether the token was ended, before it asks RBAC. Signing out of a session then
ends that session's token at the API server too, for whoever has a copy. Signing out everywhere ends every
token of that person from before, those of `kubectl` included. [Signing out at the API server
too](token-webhook.md) says how to run it, and what it does not end. It needs [Valkey](#sessions-in-valkey).

**It never gives access.** One function writes the answer, a `SubjectAccessReview`, and `"allowed":false` is
a fixed part of it. What it can add is `"denied":true`. Without that the API server goes on to RBAC, and
decides as if krm-foyer were not there. So access stays the API server's decision.

**Who may ask:** whoever has a client certificate of the one CA that is configured for it. The listener has a
port of its own, and is never the origin's. krm-foyer does not start with half of the configuration.

**Which token** a question is about comes from the user's `extra`, which the API server fills in from the
signed token:

| Key | From | |
| --- | --- | --- |
| `configbutler.ai/token/issuer`, `configbutler.ai/token/subject` | `iss`, `sub` | The person. Required |
| `configbutler.ai/token/issued-at` | `iat`, in whole seconds | Required |
| `configbutler.ai/token/client` | `azp` or `aud` | For the list, and to name a token without `jti` |
| `authentication.kubernetes.io/credential-id` | `jti`, by Kubernetes itself | Names the token |

**The answer:**

| | |
| --- | --- |
| No key that starts with `configbutler.ai/token/`: an administrator, a node, a controller | No opinion, at once, and without asking Valkey |
| The token was ended | Denied |
| It cannot be known: the token is older than `-webhook-token-lifetime`, or was issued before Valkey's record of tokens begins, and no open session has it | Denied |
| Valkey cannot be asked, and this pod did not hear from it in the last 10 minutes that the token is open | Denied. It may be another answer in a moment |
| A key that is missing, has no or several values, or is written in other letters; a question that is too long or cannot be read | Denied, and the log says what is wrong, without the token's data |
| Anything else | No opinion |

- **There is always an answer, and within a second,** Valkey included. kcp lets a token through when its
  webhook fails, and has everybody wait up to 30 seconds for one that is slow, or that
  [cannot be reached](token-webhook.md#when-krm-foyer-does-not-answer).
- **It is as with a session:** a question is never answered with what Valkey said before the question came,
  and a pod that has once heard that a token ended refuses it from then on.

**What is stored,** per person, in the same step that ends the sessions. A token's name is a hash of its
`jti`, or without one of its client and its time of issue:

| Key | Value | Kept |
| --- | --- | --- |
| `<prefix>:{<person>}:tokens-open` | The names of the tokens of open sessions | Each until a minute after its token expired |
| `<prefix>:{<person>}:tokens-seen` | The names of other tokens that the API server asked about: the 1000 that were issued last | The same |
| `<prefix>:{<person>}:tokens-ended` | The names of ended tokens | The same |
| `<prefix>:{<person>}:tokens-upto` | T: whatever was issued until then has ended | `-webhook-token-lifetime`, and 20 seconds |
| `<prefix>:{<person>}:clients` | Sealed, for the list: client, time of issue and of last use, of 20 tokens at most | Until the last expires |
| `<prefix>:tokens-since` | When this record of tokens began | For good |

- **Signing out of a session** moves its token to the ended ones. **Signing out everywhere** moves all the
  open and seen ones there, and sets T to now.
- **Two clocks.** T is from krm-foyer's clock, and a token's time of issue from the issuer's. So T is 5
  seconds ahead: a token from just before is then ended too, if the issuer's clock is ahead by no more than
  that. And a token of an open session goes before T. So who signs in again in the browser is in at once,
  whatever the clocks say. Who does so with `kubectl` has to wait for those 5 seconds, or 10 if the issuer's
  clock is 5 behind.
- **An issuer whose clock is further ahead** can date a token later than T. That one ends by its name, if it
  is a session's or among the 1000 seen ones, and the name is kept until it expires. It goes on if no API
  server asked about it before. A token from further ahead than a token can last is denied.
- **krm-foyer and the API server give a token the same name.** The one reads the claims itself, and the
  other as it is [configured](token-webhook.md#2-the-api-server-says-which-token). One
  [table](../internal/session/testdata/tokens.json) of odd tokens holds both to the same answers. A login
  whose token krm-foyer cannot name is refused with `id-token-invalid`: signing out could not end it.
- **Nothing has to be kept for longer than a token can last.** `-webhook-token-lifetime` says how long that
  is, 24 hours by default, as Dex has it. An older token is refused for its age. Raising it later can bring
  a token back that was ended longer ago than the old value.
- **A Valkey that lost its data** has a new `tokens-since`. Tokens from before it are denied: everybody signs
  in again, and no ended token comes back.
- **A krm-foyer without the webhook ends no token.** So with each sign-out it first removes `tokens-since`,
  and then, in the step that ends the session, the person's `tokens-open`. If either fails, the sign-out is
  not confirmed. A pod with the webhook then begins again, 5 seconds ahead, and a sign-out takes 2 at most. That makes it safe to
  turn the webhook on pod by pod, and off and on. It does not hold for
  [versions from before it](token-webhook.md#setting-it-up).

**krm-foyer's own requests pass the same webhook.** They go out with the user's token, so after signing out
the API server can refuse one before krm-foyer itself [looks again](bounds.md#the-session-check). A 403 on
an open stream, or to a [recheck](bounds.md#the-recheck), therefore has krm-foyer look whether the session
or its token has ended. If so, the stream ends as it does for a token that is no longer good,
`UNAUTHENTICATED`, and not with `FORBIDDEN`, which says that somebody may not.

**What stays open:** a client with a refresh token gets a new one; a watch that `kubectl` has open goes on;
the API server keeps an answer for as long as it is told to; on kcp, an ended token is good again while no
krm-foyer answers. An API server whose certificate is no longer good goes on with the connection that it has.
And whoever can write to Valkey can remove what says that a token ended.

### Rotating the session keys

krm-foyer reads the keys when it starts, so each step is a change to the Secret and a
rollout:

1. **Add the new key after the old one.** Every pod learns to open what it seals, and none
   seals with it yet.
2. **Move the new key to the front.** New cookies are sealed with it.
3. **Remove the old key** once everything it sealed has ended. Count from the end of the
   second rollout, and wait the longer of `-session-absolute-timeout` and the ten minutes a
   login may take.

It is three steps, not two, because a rollout may run old and new pods side by side. If
the new key went to the front at once, a pod that still has the old list could not open the
cookies a new pod sealed: signed-in users would get 401s there, and logins would fail. Pods
whose keys differ show in a [metric](bounds.md#what-is-measured).

Removing a key at once ends every session and every login in progress it sealed: that is the
emergency switch, and it is all or nothing, never one user. Putting a removed key back makes
its unexpired cookies good again, so a rollback to an old key is a decision, not a default.

### Session lifecycle

A session ends when it expires, and with [Valkey](#sessions-in-valkey) also when its record is
removed. The table includes future requirements: refresh does not
exist yet. Logout, expiry, restart and open-response cancellation are tested in unit tests
and end to end, on two pods. The [roadmap](roadmap.md#login-and-sessions)
tracks the rest.

| Event | Required behavior |
| --- | --- |
| Logout, or a new login in the same browser, with Valkey | The session is over once the answer is sent, for every copy of the cookie, on every pod that reaches Valkey; on one that is cut off, [within 10 minutes](#sessions-in-valkey). While Valkey cannot be told, it is over on the pod that handled it, and a logout is answered with a 202 that says so. A login that could be recorded, and could not end the session it replaces, does not say so; the pod goes on trying |
| The same without Valkey | The browser's cookie is cleared before the 204. A copy of it stays a session until its expiry, on every process with the key |
| Responses and streams open at logout, or at a new login in the same browser | They are cut short within the [session-check interval](bounds.md#the-session-check) (`-session-check-interval`, 5 seconds by default, twice that at worst), and cancelled at the API server. With Valkey, that holds on every pod that reaches it, since each asks for itself; on one that is cut off, [within 10 minutes](#sessions-in-valkey), and while Valkey takes no writes, [only on the pod that handled it](#sessions-in-valkey). Without, it holds in the process that handled the logout, and a copy of the cookie may open new ones |
| Restart or replacement, same keys | Established sessions go on, with the same CSRF token and end; open responses end with the process and reconnect. A login in progress is finished by the new process |
| Keys rotated [in three steps](#rotating-the-session-keys) | Every session and every login in progress goes on, on every pod, throughout |
| Valkey turned on | Everybody signs in again once: their cookies have no record |
| Valkey, or all it holds, lost | Everybody signs in again once it is back. No ended session comes back |
| A key removed early | Every session and login in progress it sealed ends at once, for everyone |
| Token or session expiry | API requests get 401; open responses and streams are cut short within the session-check interval of the token's expiry or the session's, whichever comes first, whether or not krm-foyer ran in between |
| Logout during a refresh | Planned with refresh: logout wins, and a refreshed token never becomes a cookie the logout cleared |
| RBAC change | Kubernetes applies it on the next request. Everything open, streams, native watches and followed logs alike, is [checked again](bounds.md#the-recheck) and ends within the [full reauthorization budget](watches.md#revocation), 60 seconds at defaults, including decision reuse, a check and a write. After [a call](#calls-to-check-what-is-open) it is two seconds |
| Issuer refuses a refresh | Planned with refresh: the session ends at once, API requests get 401 and its streams close. krm-foyer never retries a refusal into a success or keeps using the old token past its expiry |
| User disabled at the issuer | Provider-dependent; see below. The only bound krm-foyer itself guarantees is the session's absolute expiry |

Today, without refresh, disablement at the issuer does not actively end a session:
the earlier of session expiry and ID-token expiry ends its use here, and so for a copied
cookie. The [recheck](bounds.md#the-recheck) of an open answer asks about the token, or for
a shared stream the subject, it was opened with; it does not re-resolve issuer group
membership.

With refresh implemented, disabling a user can reach krm-foyer as a refused refresh.
Until then the API server
accepts the ID token krm-foyer already holds, so the user keeps access for the rest of
that token's lifetime **plus** however long the issuer goes on granting refreshes after
the account is disabled. That second part belongs to the issuer, and OAuth leaves it to
the implementation: an issuer may cache an upstream identity provider's answer, or not
check it on refresh at all. So krm-foyer documents the bound per issuer configuration,
and claims one only where a test has disabled a user and measured when the refresh is
refused. Elsewhere the documented bound is the absolute session expiry. Operators who
need a tighter one shorten the token lifetime or the absolute expiry, or choose an issuer
that checks the account on every refresh.

By itself, ending a session does not revoke tokens: not the one in the cookie, which nobody but krm-foyer
can read, and not those the issuer handed to other clients. The API server accepts a token until
it expires, unless it [asks krm-foyer](#ended-tokens-at-the-api-server). Nor does it undo writes Kubernetes already accepted.

## Streams and editing

krm-foyer hosts krm-stream's gateway on `/stream/v1` and supplies what the gateway asks
its host for: who the caller is, an authorization decision, a backend, and the
resources it may stream. **What a user may watch is what RBAC lets them watch.** A
stream of a resource that is not [shared](#shared-watches) opens its watch with the
user's own token, built for that stream alone with nothing from the environment: no
kubeconfig, no in-cluster service account, no proxy. So krm-foyer's authorizer allows
every such scope to open, and the API server decides, as for `/k8s`. Kubernetes checks a
watch only when it starts, so while the watch is open the authorizer [asks
again](bounds.md#the-recheck) with the user's own token, and a no ends the stream with
`FORBIDDEN`.
krm-stream asks its host for a list of resources; krm-foyer keeps none, and admits the
one resource asked for. The gateway still checks the request itself, and ends any
scope it will not serve with a terminal `SCOPE_INVALID`: an API-server address or a
credential in the query, a malformed name, or a target that is not served. With one
cluster no target is; with [several](clusters.md), the stream must name one of them.

A stream passes the same [gate](#architecture-and-ownership) as `/k8s`: no session is
the 401 interruption, and the [bounds](bounds.md) and the session check hold it like any
other response. Once the stream has started, krm-foyer's own refusals and Kubernetes'
answers arrive as krm-stream's events under its v1 protocol. Once a response has
started, its HTTP status cannot change; the event carries the terminal/retryable
classification independently of which browser connector reads it:

| The API server answers the watch, at opening or on the open watch, with | The browser receives |
| --- | --- |
| 403 | `FORBIDDEN`, terminal, with Kubernetes' own message. Or `UNAUTHENTICATED`, if the user [has signed out](#ended-tokens-at-the-api-server) |
| 401 | `UNAUTHENTICATED`, terminal |
| 404 | `SCOPE_INVALID`, terminal: the resource is not served |
| 400 or 422 | `SCOPE_INVALID`, terminal, with Kubernetes' message |
| 410 Gone on the open watch | `RESYNC_REQUIRED`, and a fresh snapshot at once |
| A redirect | `INTERNAL`, terminal: it is not followed, as `/k8s` follows none, so the token goes nowhere else |
| An end before the snapshot is complete, or within a second of it | Opened again once on the same stream, as after a routine end; a second such end in a row is `UPSTREAM_UNAVAILABLE`, as below |
| 429, 5xx, or no answer | `UPSTREAM_UNAVAILABLE`, not terminal, with the API server's hint as `retryAfterMs`. The stream closes, and krm-stream's browser client opens it again after a wait that grows, as a new request through the gate and its request rate. (A 429 that names `Retry-After` in its header is first asked again by client-go itself, at the API server's pace, up to ten times) |

What went wrong inside never reaches the browser, and is logged by its kind
(`status_503`, `connection`, `tls`...), never by its text: the API server, or whatever
answered instead, writes that text, and it could hold anything, the token among it.
`/k8s` logs the same way. krm-stream maps the API server's answers, and since 0.6.0
refuses the redirect and stops reopening a watch that ends before it was of use;
krm-foyer logs through krm-stream's diagnostics hook ([feedback](investigations/krm-stream-feedback.md)). Every built-in projection may be
requested: none hides anything from a user who can read the whole object through `/k8s`
(see below).

Native watches through `/k8s` stay available beside streams, bounded like every other
request. The gateway's SSE format stays in place; its projections, recovery and
sharing are separate from that framing choice. krm-stream's browser library has a
connector for each, feeding the same primitives, and each has an example
([which to use](watches.md), [why both](bounds.md#native-watches)).

### Selecting a live view

Scope selects objects by resource, namespace, name and optional label selector.
Projection selects their view: `krm-full/v1` is the default and omits Secret values;
`krm-spec/v1` additionally omits `status` and suppresses status-only changes;
`krm-raw/v1` retains Secret values. All three omit `managedFields` and the
last-applied-configuration annotation. Even `krm-raw/v1` is a transformed stream;
use `/k8s` for native watch semantics.

The gateway suppresses updates whose projected content, excluding `resourceVersion`,
and redaction records have not changed. A hidden Secret value changing advances its
redaction revision and remains observable without sending the value. These revisions
belong to one connection. Suppression can leave the delivered `resourceVersion`
older than the API server's current version; guarded saves must handle that conflict.

The [watch guide](watches.md#choosing-a-projection) gives request examples and the
limits: these are named views, not arbitrary browser-defined field subscriptions.
Raw access remains available as authorized by Kubernetes, so projection is not an
additional confidentiality boundary in krm-foyer.

### Shared watches

Which resources use a shared watch is configuration for efficiency, not for access
(`-shared-watch-resources`; [how to choose and set up](watches.md)). A resource may
instead be shared in named namespaces alone (`-shared-watch-namespaced-resources`), for
an identity granted it there and nowhere else: a stream of it in any other namespace,
or in every namespace at once, is opened as its user, as for a resource not shared, and
never reaches the shared identity. Every stream of one
scope of such a resource reads from one watch at the API server, opened with a narrowly
scoped identity given by token file, never implicitly the pod's service account. That
identity reads more than any one user, so the API server is asked about each user:

- **Who the user is** comes from a SelfSubjectReview sent with the user's own token:
  the username, groups, UID and extras as the API server resolves them, never a claim
  krm-foyer reads or anything the browser sends.
- **Whether they may** comes from two SubjectAccessReviews, `list` and `watch` on the
  scope, sent by the shared-watch identity, before the stream is served from the shared
  watch, at every new snapshot, and every `-recheck-interval`. A denial
  ends that user's stream with `FORBIDDEN` and nobody else's; a review that cannot be
  completed is never an allow. A decision is reused for `-recheck-decision-ttl`
  for exactly the question the reviews ask (the subject; the scope but its label
  selector, which RBAC cannot grant by), never after an error.
- **Revocation** reaches an open shared stream within the recheck interval plus the
  decision's lifetime plus one check plus one write to the browser
  (`-stream-write-timeout`, which bounds every stream's writes, so a browser that stops
  reading cannot hold a recheck off): 60 seconds at the defaults. Logout and session
  expiry end it within the session-check interval, as every stream, without disturbing
  the other streams of its watch; the last stream out closes the watch.
- **The shared-watch identity refused** by the API server is krm-foyer's configuration
  falling short, not the user's permissions: a terminal `INTERNAL` without the API
  server's message, which would name the identity, logged by kind.

Writes never use the shared-watch identity. Metrics count the watches by whose identity
opened them, the streams reading shared watches, and every access decision by source
and result, so the authorization load is measured beside the watch savings
([metrics](watches.md#metrics)).

A stream projection is a view transformation. It cannot protect confidential fields if the
same user can GET the full resource through `/k8s`. Restrict raw routes or separate the
read models when disclosure differs; Kubernetes RBAC does not provide general field-level
permissions.

Keep draft capture and guarded reconciliation in the frontend. A raw GET used to reconcile
a projected editor must follow the same view contract and guards against late responses or
changed UID. Never manufacture redaction revisions from a raw GET. Verify the library APIs
support the chosen composition.

Use conditional PATCH with UID/resourceVersion checks where required. Do not replace a full
resource with its projected view or assume arrays merge safely. A write response must not
overwrite newer watch state or later typing: consume it as a receipt or through guarded
reconciliation. A restricted projected-write policy needs its own validation; transparent
proxying does not supply that policy. Multi-step domain workflows retain explicit handling
of partial success.

## Release criteria

| Capability | Required evidence |
| --- | --- |
| Reuse | Two frontends using different API groups without application-specific backend handlers |
| Authentication | Callback failure, expiry, refresh, restart and logout tests across replicas |
| Session lifecycle | Every bound in [session lifecycle](#session-lifecycle) measured by a test, including logout racing refresh, streams open at logout and a refused refresh; a disablement bound is claimed only for issuer configurations where a test measured it |
| Credential custody | No token krm-foyer holds, including refreshed ones, in any collected response or log; session IDs appear only in the session cookie's issuing `Set-Cookie` header |
| Access | Every answer through krm-foyer equals the API server's answer for the same token, except the [interruptions](#interruptions), each with a test that it happens exactly when the table says; non-canonical paths are rejected; nothing falls back to the service account |
| Proxy semantics | Kubernetes errors and patch types preserved; conflicting writes and ambiguous create outcomes handled without automatic replay |
| Upstream responses | An upstream that sends HTML, `Set-Cookie`, CORS headers, cache headers or a redirect has none of them reach the browser unasked; a gzip response arrives decoded, and the size bound holds for its decoded bytes |
| Proxy subresources | Refused as unsupported until supported; then refused without CSRF proof for every method, including a cross-site `GET` navigation |
| Interruptions | Each interruption gives the same status to code and to a navigation; scripts cannot obtain the page form; no Kubernetes answer is ever replaced |
| What may I do | `/_foyer/access` agrees with what requests actually get, and follows a RoleBinding change without a new login |
| Streams | Cancellation, recovery, expiry, subscriber isolation and measured load under declared capacity targets |
| Editing | Conditional saves and guarded reconciliation preserve newer state and drafts |
| Example domain | Pending, accepted, rejected and failed processing demonstrated; protected status and restart/duplicate tests prove its declared guarantees |
| Operations | Deployment/upgrade procedures, telemetry and tested failure behavior |

The domain operator's tests establish domain guarantees; the gateway's tests establish
transport and access behavior. Publish the service with its own integration fixture,
versioned image and documented supported protocols.

## Related decisions

- [Application scope](application-scope.md): why a browser application might be limited
  beyond RBAC, and why krm-foyer starts without it.
- [Several clusters](clusters.md): how a browser names a cluster in the address, and how a
  deployment chooses the path the API is at.
- [Access that ends when it should](live-access.md): why every open answer is checked
  again, and a design for refresh that waits and is not built.
- [Ingress and TLS](ingress.md): both TLS models, sharing one domain, and what was tested with
  which gateway.
- [`/auth/check`](auth-check.md): the login gate, identity for a domain backend, and their
  recipes.
- [Ingress decisions](ingress-decisions.md): why an ingress never makes the access decision.
- [Bounds](bounds.md): what krm-foyer limits and why, what it leaves to the API server,
  and the metrics that show how close real traffic comes to each limit.
- [Pages](frontend.md): which pages krm-foyer serves itself.
- [Testing](testing.md): how the suite proves krm-foyer invents neither authentication
  nor authorization.
- [Name](name.md): why it is called krm-foyer.

# Why the ingress never decides

The ingress [picks a service by path](ingress.md#sharing-one-domain), and may ask krm-foyer
[whether a browser is signed in](auth-check.md). It does not log users in, and it never decides
what reaches the API server. This document has the reasons, and what would make the other designs
worth another look.

## Why routing by path is safe when forward-auth is not

[Design A](#a-the-ingress-asks-krm-foyer-then-sends-k8s-traffic-to-the-api-server-itself)
is rejected because two programs parse the same path differently. Path
routing also has two parsers, the ingress and krm-foyer, so it is fair to ask why it is
acceptable. The difference is which program does what:

- **In forward-auth, the ingress forwards to the API server.** krm-foyer checks the path
  the ingress *reports*, and the API server receives the path the ingress *sends*. If the
  two differ, the request that runs is not the request krm-foyer checked, and nothing in
  krm-foyer can see that it happened.
- **In path routing, the ingress only picks a service.** krm-foyer checks the path it
  receives and sends that same path on. If the ingress parses a path differently,
  the request reaches the wrong service: a krm-foyer path lands at the frontend, or an
  application path lands at krm-foyer and gets a 404. That is a broken page, not access.
  The ingress never talks to the API server, so nothing it does can skip a check.

The rule is: **the code that checks a request is the code that forwards it.** Path routing
keeps that rule and forward-auth breaks it, so the parser argument still applies. It
now applies inside krm-foyer: Go keeps a decoded path (`URL.Path`) and an escaped one
(`URL.RawPath`), and a check on one followed by forwarding the other is the same
bug in a single binary. So krm-foyer:

- **rejects non-canonical paths instead of normalizing them:** encoded slashes, dot
  segments and what a less strict server could read as one, repeated slashes, and
  percent-encoding of characters that need none. Real
  Kubernetes clients never send these, because resource names cannot contain them.
  Rejecting removes the question of which normalization is right.
- **builds the upstream URL from the path it checked,** never from the incoming request's
  raw form. A fuzz test asserts that the path forwarded is byte-for-byte the path checked,
  after the API server's own path when its URL has one.

## Other external-authentication designs

"Support nginx `auth_request`" can also mean three broader designs. They have very
different consequences, so this section takes them one at a time.

### A. The ingress asks krm-foyer, then sends `/k8s` traffic to the API server itself

The ingress sends each request to an auth endpoint on krm-foyer. krm-foyer checks the
session and answers 200 with the user's token in a response header.
The ingress then forwards the request to the API server with that token.

**Do not build this.** It splits the boundary that krm-foyer exists to keep in one place:

- **The check and the request are parsed by two different programs.** krm-foyer checks
  the path the ingress *reports*; the API server receives the path the ingress
  *forwards*. Repeated slashes, `%2F` and `..` are handled differently by nginx, Traefik,
  Envoy and Go. Today that only undermines path hygiene; with an
  [application scope](application-scope.md) it would be a bypass, and it would sit in
  ingress configuration that krm-foyer cannot test. [Access](design.md#access)
  requires forwarding exactly the path that was checked, and that only works when one
  program does both.
- **The token leaves krm-foyer.** It travels in a response header to the ingress, where
  access logs and debug settings can record it.
- **Streams do not fit.** `/stream` needs the principal inside krm-stream, not a yes or
  no in front of it.
- **Every ingress is different.** nginx, Traefik, Envoy and Gateway API each have their
  own external-auth configuration, and each would need its own tests. Gateway API's
  experimental filter also needs implementation-specific validation. The Kubernetes
  project has retired ingress-nginx, the most
  common place `auth_request` was configured.
- **We have already tried this.** Voter's first design (March 2026) was Traefik
  ForwardAuth deciding from a cookie Voter issued, followed by impersonation. It was
  removed because the application ended up writing the identity the audit log recorded.
  Design A avoids impersonation, but it keeps the other half of that mistake: the
  component that makes the decision is not the one that enforces it.

### B. The ingress runs the OIDC login and passes the user's token to krm-foyer

An auth proxy such as oauth2-proxy logs the user in, keeps the session and adds
`Authorization: Bearer <id token>` to every request. krm-foyer has no login of its own.
It proxies with the token it received.

This one is a reasonable design. **It does not break the central claim.** The token is
the user's own, the API server checks it, and nobody impersonates anyone. Organizations
with a standard SSO proxy will ask for it. The costs are real, though:

- **Most of [Login and sessions](design.md#login-and-sessions) moves out of krm-foyer
  and out of its tests:**
  - logout that closes the session's streams, and the session lifecycle;
  - refresh serialization;
  - JSON 401 responses instead of redirects (oauth2-proxy redirects unless configured
    otherwise);
  - CSRF tokens.

  The proxy turns a cookie into a header, so a cross-site request carries the user's
  credential, and only `SameSite` stands in the way.
- **krm-foyer would have to accept an `Authorization` header** that the design tells it
  to strip. It cannot tell a header the proxy set from one the browser sent, unless the
  proxy always overwrites it. That is one more piece of configuration that has to be
  right.
- **Twice the authentication setups to test,** before there is a first adopter. Voter's
  adoption review pointed out that no second consuming application exists yet.
- **It hollows the product out.** An auth proxy in front of a plain proxy is
  roughly what teams build today. Done properly, login is where most of krm-foyer's value
  is.

So: **not now, but keep it possible.** The code takes the user's credential from exactly
one place, the session, through one small interface. A later "external login" mode would
add a second source behind that interface, without touching the proxy or streams.

Revisit this when an adopter already has an auth proxy they cannot give up. That mode
would be:

- off by default;
- accept the token only from a configured header, only from configured proxy addresses;
- require an `Origin` check and a custom request header on every mutation;
- document which guarantees from the design it no longer provides.

### C. krm-foyer tells a domain backend who the user is

This is the login gate, plus identity. For a hybrid application's own domain endpoints, the
check also answers with identity headers (user, groups), and the backend trusts them.

This fits the [hybrid option](bff-choice.md) in the decision guide, and it is small: one
handler, with no change to `/k8s`. It still creates a contract of its own:

- The receiving backend has to trust identity headers. The ingress must strip those
  headers from browser requests, and only the ingress may reach that backend.
  - Voter's Room Pass relied on exactly this kind of header trust. Keeping it safe took
    a NetworkPolicy and validation rules on the API server to contain forged headers.
- If the token were included, every such backend would hold Kubernetes credentials.
  krm-foyer would then share custody of the credential with services it does not test.

**This one exists, identity only:**
[identity for a domain backend](auth-check.md#identity-for-a-domain-backend), on top of
`/auth/check`, and without the token.
A domain backend that needs to act on Kubernetes as the user is a separate design
question.

## Is this too opinionated?

The other direction is the risk. krm-foyer's opinion is that **login and the proxy are
one unit of trust**: the code that checks a request is the code that sends
it, with a credential it has kept itself. That is what keeps the service small enough to
test completely, and it is what the e2e suite can prove. Supporting every combination of ingress and
auth proxy would make krm-foyer less opinionated, much larger, and impossible to test
across all of those combinations.

The flexibility people need is in the network, not in who decides. Both TLS models are
supported, a transparent ingress is fine, the login gate can cover page loads, and
the seam for external login exists if it is ever needed.

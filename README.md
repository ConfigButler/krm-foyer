# krm-foyer

**The browser's way in to Kubernetes: login, API access and live krm-stream resources.**

krm-foyer is a backend for frontend (BFF) for browser applications built on Kubernetes
APIs. It owns OIDC login and sessions, proxies Kubernetes API requests with
the user's own credential, and hosts
[krm-stream](https://github.com/ConfigButler/krm-stream) resource streams on the same
origin as your frontend. The browser holds the session in a cookie sealed with keys only
krm-foyer has: page scripts never see a token, and sessions survive a restart.

KRM is the [Kubernetes Resource Model](https://github.com/kubernetes/design-proposals-archive/blob/main/architecture/resource-management.md):
the idea that everything is a declarative resource with a spec and a status. krm-foyer is
for applications whose domain is modelled that way.

> **Status: a working prototype, not yet for a cluster that matters.** Sign-in, sessions, the
> API proxy, live streams and opt-in shared watches work, and a Helm chart installs them. Specs
> against a real API server and Dex try to get past each security boundary. What to know before
> you use it: one replica is the default, and [several](docs/several-replicas.md) need a
> [Valkey](docs/session-store.md) and are not yet measured under load; there is no token refresh, so a session lasts no longer than its
> ID token; and a logout ends a copied cookie only with that Valkey. The
> [roadmap](docs/roadmap.md) says what comes next.

## Try it

In the devcontainer:

```bash
task demo
```

This starts a disposable k3d cluster with Dex, krm-foyer and an example application behind Envoy
Gateway, and forwards it to your machine through VS Code. Open <https://foyer.localhost:8443> and
sign in as `alice@example.com`, who may edit the notes, or `bob@example.com`, who may only read
them. The password is `password`. The certificates come from the fixture's own CA, so import
`.e2e/ca.crt` into your browser or accept the warnings. `task e2e-down` removes it all.

The [hello example](examples/hello) is one HTML file and one script with no backend of its own. It
follows the notes live, and changes them through `/k8s` as the signed-in user; the 403 and 409 it
shows are Kubernetes' own answers. Open it in two tabs to see a change in one appear in the other,
and a conflict when both edit the same note. [`/_foyer/access`](docs/design.md#what-may-i-do) on the
same origin shows what Kubernetes lets you do. The routes are in
[gateway.yaml](test/e2e/cluster/gateway.yaml), and [the guide](docs/gateway-api.md) makes them on a
Gateway of your own.

Two more, each a task of its own: `task demo-environments` adds the
[environments example](examples/environments), which asks an operator for something and follows what
becomes of it, and `task demo-room-pass` signs in with a [QR code](docs/room-pass.md).

## Principles

- **The issuer decides who you are; Kubernetes decides what you may do.** Proxied API
  requests and per-user watches use the user's own OIDC token; RBAC and admission answer them.
  No impersonation, and no fallback to krm-foyer's service account. A
  [shared watch](docs/watches.md), where configured, is opened once with an identity of
  its own, and the API server is asked about every user who reads it. What stays open is
  [checked again](docs/bounds.md#the-recheck), so lost access ends it within a minute, and
  within seconds if the program that took the access away
  [calls krm-foyer](docs/live-access.md#a-call-to-check-now).
- **Frontend code never receives a token.** The browser holds the session sealed
  (AES-GCM) in a Secure, HttpOnly cookie that only krm-foyer's keys open. The cookie is
  itself a bearer credential until the session ends, and is guarded like one. With
  [Valkey](docs/session-store.md) a logout ends it everywhere; without, a copy works until it expires.
- **One domain is one trust boundary.** The application, krm-foyer and any domain backend
  share an origin, routed by path. Everything on that domain can act as the signed-in
  user, so host only what you would trust with that access.
  [More](docs/ingress.md#what-a-shared-origin-costs)
- **No access rules of our own.** krm-foyer has no allowlist: what RBAC allows the user
  is reachable, and what it refuses is refused by the API server. So a session carries the
  user's full Kubernetes access; give users grants that match the application.
  [Why, and what a scope would add](docs/application-scope.md)
- **Kubernetes semantics, exactly.** Status codes, errors, patch types and conflicts pass
  through unchanged. A mutation that reached Kubernetes is never automatically replayed.
  [Why](docs/heritage.md#what-broke-on-stage)

## Documentation

**Start here**

| Document | What it answers |
| --- | --- |
| [Vision](docs/vision.md) | Why krm-foyer exists, who it helps, what it expects from your domain, and what it will not become |
| [Choosing a BFF](docs/bff-choice.md) | Whether your application should use a universal BFF like this one, a domain backend, or both |
| [Application scope](docs/application-scope.md) | What a page may do beyond what it needs, and how to give the browser a narrow identity of its own |

**Deploy it**

| Document | What it answers |
| --- | --- |
| [Behind an existing Gateway](docs/gateway-api.md) | Deploying krm-foyer and an application behind a Gateway API Gateway you already have |
| [Ingress](docs/ingress.md) | Who terminates TLS, how one domain is shared, and the recipes for each ingress |
| [The check](docs/auth-check.md) | `/auth/check`: a login gate for pages, and the user's identity for a domain backend |
| [Bounds](docs/bounds.md) | Limits, defaults, metrics and what was measured |
| [Several clusters](docs/clusters.md) | Serving more than one cluster behind one host, or the API at another path |
| [kcp](docs/kcp.md) | krm-foyer in front of kcp, with a workspace per customer |
| [Room Pass](docs/room-pass.md) | Signing an audience in with a QR code |

**Build a page**

| Document | What it answers |
| --- | --- |
| [Integration](docs/integration.md) | The answers your page will get, what they mean, and what to do with them |
| [Watches](docs/watches.md) | Choosing between per-user streams, shared streams and native watches, and setting up sharing |

**Why it is the way it is**

| Document | What it answers |
| --- | --- |
| [Design](docs/design.md) | The contract: routes, access, sessions, upstream responses, streams and release criteria |
| [Testing](docs/testing.md) | How the tests prove krm-foyer invents neither authentication nor authorization, and how to run them |
| [Roadmap](docs/roadmap.md) | What is left to build, and in what order |
| [Access that ends, sessions that last](docs/live-access.md) | How open answers are checked again, and the design for refresh |
| [Sessions in Valkey](docs/session-store.md) | Ending a session everywhere at logout: what to install, what it needs, and what happens when it is down |
| [Several replicas](docs/several-replicas.md) | Running more than one pod: what works on any of them, what each does for itself, what it costs, and what is still to be measured |
| [Ingress decisions](docs/ingress-decisions.md) | The ingress designs that were weighed, and why these were chosen |
| [Frontend](docs/frontend.md) | Which pages krm-foyer serves itself, and why it ships no single-page application |
| [Alternatives](docs/alternatives.md) | Nearby tools, and the goals each meets |
| [Heritage](docs/heritage.md) and [the name](docs/name.md) | Where it comes from, and why it is called krm-foyer |

## Run it

```bash
task run          # http://localhost:8080
task verify       # everything CI checks, including e2e against k3d and Dex
```

Without flags, krm-foyer serves its start page and probes only. Sign-in and the API
proxy and streams come together, and need:

| Flag | |
| --- | --- |
| `-public-url` | krm-foyer's origin as browsers reach it, such as `https://app.example.com` |
| `-oidc-issuer`, `-oidc-client-id`, `-oidc-client-secret-file` | The issuer the API server trusts, and krm-foyer's client there |
| `-session-keys-file` | The keys session and login cookies are sealed with: one to four lines, each `head -c 32 /dev/urandom \| base64`, the first sealing. Keep them across restarts ([sessions](docs/design.md#sessions)) |
| `-kubernetes-server` | The API server, such as `https://kubernetes.default.svc`, or with the path it is at: `https://api.example.com/clusters/team-a` |

The OIDC redirect URI to register is `<public-url>/auth/callback`. The public URL, issuer and
Kubernetes server must use HTTPS. `krm-foyer -h` lists every other flag with its default; the
documents above explain them: [login parameters and session claims](docs/design.md#login-parameters),
[bounds](docs/bounds.md), [shared watches](docs/watches.md#setting-up-shared-watches) and
[several clusters](docs/clusters.md).

With `-valkey-address` and `-valkey-password-file`, krm-foyer records the open sessions in
[Valkey](docs/session-store.md), and a logout ends one everywhere, for a copy of its cookie too. Without
them it stores nothing. [Several replicas](docs/several-replicas.md) need it. On top of that,
`-webhook-listen` has signing out [end the token at the API server too](docs/token-webhook.md), and
`kubectl`'s with it.

With `-tls-cert-file` and `-tls-key-file` krm-foyer serves TLS, and a
[renewed certificate](docs/ingress.md#a-renewed-certificate) without a restart. CA bundles, the
session keys, the OIDC client secret and Valkey's password are read at startup; restart after
changing them.

Or as a container:

```bash
task image
docker run --rm -p 8080:8080 ghcr.io/configbutler/krm-foyer:$(git describe --tags --always)
```

Or in a cluster, with the [Helm chart](charts/krm-foyer), which the e2e suite installs
too. Each release publishes it beside the image (from a checkout, `charts/krm-foyer`
works in its place). The client secret, the session keys and the TLS certificate are Secrets you create
first:

```bash
kubectl create namespace krm-foyer
kubectl -n krm-foyer create secret generic krm-foyer-oidc --from-literal=client-secret=...
kubectl -n krm-foyer create secret generic krm-foyer-session-keys \
  --from-literal=session-keys="$(head -c 32 /dev/urandom | base64)"
kubectl -n krm-foyer create secret tls krm-foyer-tls --cert tls.crt --key tls.key
helm install krm-foyer oci://ghcr.io/configbutler/charts/krm-foyer --version <release> \
  --namespace krm-foyer \
  --set publicURL=https://app.example.com \
  --set oidc.issuer=https://issuer.example.com,oidc.clientID=krm-foyer \
  --set oidc.clientSecret.secretName=krm-foyer-oidc,tls.secretName=krm-foyer-tls \
  --set sessionKeys.secretName=krm-foyer-session-keys
```

<div class="artifacthub-widget" data-url="https://artifacthub.io/packages/helm/krm-foyer/krm-foyer" data-theme="light" data-header="true" data-stars="true" data-responsive="false"><blockquote><p lang="en" dir="ltr"><b>krm-foyer</b>: Browser login, Kubernetes API access and live resources on one origin, with every access decision left to the API server</p>&mdash; Open in <a href="https://artifacthub.io/packages/helm/krm-foyer/krm-foyer">Artifact Hub</a></blockquote></div><script async src="https://artifacthub.io/artifacthub-widget.js"></script>

The repository comes with a devcontainer that has Go, Task, the linters CI runs, and
k3d/kubectl for testing against a real API server. See [CONTRIBUTING.md](CONTRIBUTING.md).

## License

[Apache 2.0](LICENSE)

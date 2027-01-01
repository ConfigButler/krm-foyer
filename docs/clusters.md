# Several clusters, and the path they are at

How one krm-foyer serves more than one cluster, and how a deployment chooses the path
the Kubernetes API has on its origin.

**Status (2026-12-24): built**, for clusters behind one host. The browser names the cluster
in the address, the API server decides whether the user may use it, the path is
configurable, and an ingress asks who the user is per cluster. [Clusters at different
hosts](#later-clusters-at-different-hosts) wait.

It belongs with [access that ends when it should](live-access.md). One krm-foyer in front of
many teams' clusters makes that matter more: someone removed from one team stops seeing it
within a minute, while their pages on the others carry on.

## The idea

A cluster is one more part of a resource's address, before the namespace and the name:

```text
/k8s/clusters/team-a/api/v1/namespaces/shop/configmaps/menu
              ^^^^^^                   ^^^^            ^^^^
              cluster                  namespace       name
```

The browser already names the namespace, and krm-foyer does not check whether that
namespace is the user's: the API server does. A cluster works the same way. Naming one
gives no permission, and krm-foyer adds no access rule.

A cluster differs from a namespace in two ways, and the [security rules](#security)
follow from them: it decides **who receives the user's token**, and **who the user is**,
since two clusters may give one token different usernames.

## Configuring it

Three settings. A deployment with one cluster at `/k8s` needs only the second:

| Setting | Flag | Chart value | Default |
| --- | --- | --- | --- |
| Where the API is on your origin | `-api-path` | `apiPath` | `/k8s`, or `/k8s/clusters/{cluster}` when the server URL has `{cluster}` |
| Where the API server is | `-kubernetes-server` | `kubernetes.server` | none for the flag; the chart uses `https://kubernetes.default.svc` |
| Which cluster names exist (optional) | `-cluster-name-pattern` | `kubernetes.clusterNamePattern` | every valid name |

`{cluster}` stands for one path segment. What the browser puts there in `-api-path` is
put in the place of `{cluster}` in `-kubernetes-server`. The examples show only the chart
values that matter here; the issuer, client and keys are as for any deployment.

### One cluster

Leave everything out. The API is at `/k8s`.

```yaml
publicURL: https://app.example.com
```

### One cluster, at a path of your own

```yaml
publicURL: https://app.example.com
apiPath: /data
```

The browser asks for `/data/api/v1/...`, and `/k8s` no longer exists.

### Several clusters behind one host

For API servers that share a host and differ by path, as with [kcp](kcp.md) or a front that
serves many clusters:

```yaml
publicURL: https://app.example.com
kubernetes:
  server: https://clusters.example.com/clusters/{cluster}
  caConfigMap:
    name: clusters-ca
```

| The browser asks for | krm-foyer asks for |
| --- | --- |
| `/k8s/clusters/team-a/api/v1/pods` | `https://clusters.example.com/clusters/team-a/api/v1/pods` |
| `/k8s/clusters/team-b/apis` | `https://clusters.example.com/clusters/team-b/apis` |

### Several clusters, your own path, and only some names

```yaml
publicURL: https://app.example.com
apiPath: /workspaces/{cluster}/data
kubernetes:
  server: https://clusters.example.com/clusters/{cluster}
  clusterNamePattern: "team-[a-z0-9-]+"
```

`/workspaces/team-a/data/api/v1/pods` works. `/workspaces/root/data/api/v1/pods` is a
404, and nothing is sent to the host.

### Then change your ingress

The ingress must route the new path to krm-foyer instead of `/k8s`. Route the part before
`{cluster}`: `/data`, `/k8s/clusters` or `/workspaces` above. An ingress that already routes
`/k8s` needs no change for the default. Everything under the path's first segment belongs to
krm-foyer, so an application page cannot be there. The [recipes](auth-check.md#recipes) otherwise stay the same.

### In the page

The [browser helper](frontend.md) knows the configured path, so a page never repeats it.
With several clusters, the page says which one:

```js
import { k8s, apiURL } from '/_foyer/foyer.js';

await k8s('/api/v1/namespaces/shop/configmaps');                         // one cluster
await k8s('/api/v1/namespaces/shop/configmaps', { cluster: 'team-a' });  // several

link.href = apiURL('/api/v1/namespaces/shop/configmaps/menu', { cluster: 'team-a' });
```

A stream names the cluster as krm-stream's `target`, and `/auth/whoami` as `cluster`:

```js
resourceStreamURL('/stream/v1', {
  target: 'team-a', group: '', version: 'v1', resource: 'configmaps', namespace: 'shop',
});
await fetch('/auth/whoami?cluster=team-a');
```

The answer of `/auth/whoami` names its cluster too, as `cluster`. Asking the helper for a
path without a `cluster` when there are several, or with one when there is one, throws: it is
a mistake in the page, and no request is sent for it.

A page that shows several clusters at once must key objects by cluster and UID, as the
[krm-stream protocol](https://github.com/ConfigButler/krm-stream/blob/main/spec/v1.md)
requires.

krm-foyer does not list the clusters a user may use. The page learns that elsewhere: from
its own configuration, a domain backend, or a resource in one of the clusters.

## The check, per cluster

[`/auth/check`](auth-check.md#the-check) answers an ingress two different questions, and only
one of them has to do with a cluster:

| The ingress asks | Depends on the cluster? | With several clusters |
| --- | --- | --- |
| Is this browser signed in? `/auth/check` | No: there is one login and one session | One check for all |
| Who is this user? `/auth/check?identity=true` | Yes: each cluster maps the token to a username and groups of its own | `/auth/check?identity=true&cluster=team-a`, one check per cluster |

The second asks `team-a` itself, with the user's own token. A yes carries the
[same identity](auth-check.md#identity-for-a-domain-backend) as with one cluster, and says which
cluster answered:

```json
{
  "cluster": "team-a",
  "userInfo": { "username": "oidc:alice@example.com", "groups": ["system:authenticated"] },
  "displayName": "Alice",
  "issuer": "https://dex.example.com",
  "expiresAt": "2026-12-24T20:00:00Z"
}
```

`expiresAt` matters to a backend with long responses of its own. The ingress checks such a
response only when it starts, so the backend ends it then.

- **The ingress must name the cluster.** Without a name the check is a 400. krm-foyer does
  not pick a cluster, because a backend would trust the wrong username without noticing.
- **The backend must compare it.** A backend that acts on `team-a` refuses an identity
  whose `cluster` is anything else. The page's address may say one cluster and the check's
  another, and only the backend knows which one it is about to act on.
- **A yes is not permission to use the cluster.** It says who the user is there. When a
  cluster refuses the question, the check passes on that refusal, but many clusters answer
  it for anyone who is signed in. What the user may do stays with the API server and, for
  its own data, the backend.

**A backend that is about no cluster names one fixed cluster.** A home page, or a list of a
person's teams, comes before any cluster is chosen, but its backend still needs to know who
is asking. Its route always asks the same cluster: `&cluster=accounts`, for example, one that
every user can sign in to and that need hold nothing else. The backend then knows people by
the names that cluster gives them. This is a supported use, and works with any ingress. Check
first that the cluster answers a SelfSubjectReview for a user with no other access there.
Kubernetes does by default; a cluster behind another front may not.

How the ingress gets a name that varies depends on the ingress. nginx can take it from the address of
the page and put it in the check's. Traefik's ForwardAuth has a fixed address, so it needs
a middleware, and a route, for each cluster ([both recipes](auth-check.md#recipes-for-several-clusters)). That is fine for a few known clusters, and not
for clusters that come and go. For those, krm-foyer could read the name from the page's
address, which Traefik already sends, with a template like the one for the API path. Build
that when an adopter needs it.

## What another path hides, and what it does not

Changing `/k8s` keeps the word out of your URLs and avoids a clash with a route you
already have. **It is not a security measure.** Anyone who opens the browser's developer
tools still sees `/api/v1/namespaces/...`, `apiVersion` and `kind` in every object, and
Kubernetes' own error messages. An application that must not show it is built on
Kubernetes needs a backend with an API of its own.

`/auth/`, `/stream` and `/_foyer/` stay fixed. None of them names Kubernetes,
`/auth/callback` is registered at the issuer, and a page needs one known address to load
the helper from.

## Why a template and not a regular expression

A regular expression with a replacement, as in an nginx `rewrite`, could describe the
path too. A template is better here for three reasons:

- **It works in both directions.** krm-foyer reads a URL with it, and the helper builds
  one. A regular expression can only read.
- **It has one meaning.** Segments are compared one by one, and `{cluster}` is exactly
  one of them. A regular expression that matches a little too much would send a user's
  token to a path nobody meant.
- **It has a fixed start**, which the ingress needs for its route.

A regular expression does fit the one part that varies, the name, and that is what
`clusterNamePattern` is. It uses [RE2 syntax](https://github.com/google/re2/wiki/Syntax),
must match the whole name, and can only narrow what is valid, so even `.*` allows nothing
new. It holds for every user alike: it says which clusters this deployment serves, not
who may use them.

## The rules

**A cluster name** has lower-case letters, digits, `-` and `.`, starts and ends with a
letter or digit, and has at most 253 characters. This is the rule krm-stream has for
`target`, so one name works everywhere. It leaves out `..`, `*`, `/`, `:` and
percent-encoding. With [kcp](kcp.md), use a workspace's logical cluster name: its path, such as
`root:team-a`, has a `:`.

**The configured path**, checked at start:

- It starts with `/`, has no trailing slash, and is not `/` alone.
- Its segments follow the [path hygiene](design.md#access) rules and need no
  percent-encoding.
- `{cluster}` is a whole segment, appears at most once, and is not the first.
- Its first segment is not one krm-foyer uses: `auth`, `stream`, `_foyer`, `healthz` or
  `readyz`.

**Both or neither.** krm-foyer does not start when only one of `-api-path` and
`-kubernetes-server` has `{cluster}`, or when a name pattern is given without it. In the
server URL, `{cluster}` is a whole path segment, and never part of the host.

**What a request gets:**

| Request | Answer |
| --- | --- |
| A valid name | What the API server answers, a 403 for a cluster that is not the user's included |
| A name that is not valid, or not in the pattern | 404 interruption; nothing is sent |
| A non-canonical path, such as an encoded character in the name | 400 interruption |
| A stream whose `target` is missing, not valid, or not in the pattern | `SCOPE_INVALID`, terminal |
| `/auth/whoami` without `cluster`, when there are several | 400 interruption |
| A question on [`/_foyer/access`](design.md#what-may-i-do) without `cluster`, when there are several, or for one that is not served | 400 or 404, on the page with its form |
| `/auth/check?identity=true` without `cluster`, when there are several, or `cluster` without `identity=true` | 400 interruption |
| `/auth/whoami` or the identity check with a name that is not valid, or not in the pattern | 404 interruption |
| `cluster` or `target` given when there is one cluster | Refused: a 400 interruption, or `SCOPE_INVALID` |
| Anything under `/k8s` when the API is at another path | 404 |

## Security

- **The browser chooses a name, never a destination.** Scheme, host, CA and the rest of
  the path are configuration. A name fills one segment, and the path after it is still
  held to the API routes in the [contract](design.md#api-contract).
- **Everything behind the host is trusted with the token.** Whatever serves the host
  receives the token of each user who names a cluster there. Do not put a host in front
  of API servers run by people who may not see each other's users' tokens.
- **Nothing learned about a user on one cluster is used on another.** The identities
  `/auth/check` reuses are keyed by the API server and the token, and so are the
  [checks of open answers](bounds.md#the-recheck).
- **A domain backend is told which cluster named the user**, since the same username can be
  different people on two clusters. See [the check, per cluster](#the-check-per-cluster).
- **Shared watches are refused at start** together with `{cluster}`. A shared watch is
  opened with one identity, for one API server, and two clusters with the same namespace
  name would otherwise share one. It needs
  [a backend and a review authorizer per API server](https://github.com/ConfigButler/krm-stream/blob/main/docs/adopting.md#several-api-servers),
  which can follow later.
- **Bounds stay per session and per replica**, over all clusters together, so naming more
  clusters gives nobody more room. No metric has the cluster as a label, since the
  browser chooses it. Log lines name it.

## How it is built

The path and the clusters are one mechanism:

- One type reads and builds paths from the template
  ([internal/kubeapi](../internal/kubeapi/kubeapi.go)). The proxy, the router and the
  interruptions' messages all use it.
- The router hands the proxy every spelling of the path's fixed start, so a
  disguised path is refused and never redirected.
- The cluster is resolved once per request, to one server URL that the proxy, the stream
  or the review then uses.
- krm-foyer serves the path as a small module, `/_foyer/config.js`, which the helper
  imports. The browser loads it once, with the helper; after that no request needs a lookup
  first, and none of it needs a session.
- The e2e fixture has a second API server behind the same host, which gives the same token
  another username ([the e2e fixture](testing.md#the-e2e-fixture)). Two paths to one API
  server would prove much less.

**The tests try to get past it:**

- Dot segments, encoded or not, before, in and after the name never reach the host.
- `*`, `root:team-a`, `%2E%2E`, `team-a%2F..`, an empty name and one of 254 characters
  are refused, in the path, in `target` and in `cluster`.
- A fuzz property: every path sent starts with the server's path, with the name the
  browser gave in place of `{cluster}`.
- A second one: a URL the template builds is read back as the same name and path.
- An identity check with no cluster, two, or one that is not served is refused, and never
  answered from another cluster.
- With another path configured, `/k8s` is a 404 in every spelling.
- Two clusters that give one token different usernames never get each other's answer from
  `/auth/check`, or each other's objects in a stream, with the same namespace name in both.
- e2e: a user with access to one of two clusters gets the other's own 403.
- e2e: a user who loses one of two clusters has everything open there end, while a stream and
  a native watch on the other carry on, and both audit logs agree.
- e2e with a real [kcp](kcp.md#the-scenarios): the same, and more, for its workspaces.

## Later: clusters at different hosts

**Decision (2026-12-24): one host for now.** `{cluster}` covers clusters that share a
host. Clusters with a URL and a CA each need a list instead, such as:

```yaml
kubernetes:
  clusters:
    staging:    { server: https://staging.example.com:6443,    caConfigMap: { name: staging-ca } }
    production: { server: https://production.example.com:6443, caConfigMap: { name: production-ca } }
```

The browser's side would not change: the same path, helper and `target`. Only where a name
is looked up differs, so this can be added without breaking a page.

It has a cost that a shared host does not. All these clusters would accept the same token,
since a session has one. Whoever runs one API server could then use the tokens it receives
at the others. That is fine for clusters with the same administrators, and not otherwise.

**Build it when** an adopter has such clusters. Until then, run one krm-foyer per cluster,
each on its own origin.

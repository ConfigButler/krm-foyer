# Watches: which kind to use

A page that shows live Kubernetes state can get it three ways through krm-foyer. This
page helps you choose one, then explains how to set up the one that needs setting up:
shared watches. **Use the gateway for projected views and shared watches; use native
watches when native semantics are sufficient and the client handles their lifecycle.**
krm-stream's browser library has a connector for each, with the same connection states and the
same store: `connectResourceStream` and `connectNativeWatch`.

## The three kinds

| | Per-user stream | Shared stream | Native watch through `/k8s` |
| --- | --- | --- | --- |
| How the page opens it | `/stream/v1`, krm-stream's client | `/stream/v1`, krm-stream's client: the page cannot tell the two apart | `connectNativeWatch` on a list's URL under `/k8s`, or `GET /k8s/...?watch=1` read with `fetch` |
| Who opens the watch at the API server | The user, with their own token | krm-foyer's shared-watch identity, once per scope | The user, with their own token |
| Watches at the API server for N streams of one scope | N | 1 | N |
| Who decides what the user sees | The API server, on the user's own request, and by a SelfSubjectAccessReview at every recheck | The API server, by a SubjectAccessReview about the user, at opening and every recheck | As per-user stream |
| When RBAC changes | The stream ends at the next recheck, with `FORBIDDEN`: within a minute at the defaults ([bound](#revocation)) | The same | The response is cut short at the next recheck, and a retry gets Kubernetes' 403: within a minute at the defaults |
| What the page gets | Snapshot, changes, resync after a gap, reconnect with backoff, drafts kept | The same | The original objects. krm-stream's connector lists, watches, resumes and reconnects; with a bare `fetch`, the page does |
| In the audit log, the watch is by | The user | The shared-watch identity; the reviews name the user | The user |
| Configuration | None | A list of resources and an identity | None |

All three end when their session ends, and count against the [bounds](bounds.md).

## Choosing

**1. What view does the page need?** Use a stream for projections, Secret redaction,
suppression of irrelevant updates or shared watches. Its gateway handles upstream
list/watch recovery, while a browser reconnect receives a fresh snapshot. The
[hello example](../examples/hello) uses one.

Use a native watch when the page needs the original objects, status changes included, or a
selector that a stream does not take, such as a field selector. It goes through the same
session gate and API-server authorization. A reconnect resumes without a new list, as long as
the API server still has the changes since; otherwise the connector lists again. The
[environments example](../examples/environments) uses one. See
[native watches](bounds.md#native-watches).

**2. Per-user or shared?** Share a resource when all of these hold:

- **Many users watch the same scope.** A scope is one resource in one namespace (or
  every namespace), optionally one name, optionally one label selector. A team's
  dashboard, a namespace everyone in a group follows, the hello example's notes:
  sharing turns N watches into one. If scopes are mostly personal (each user their own
  namespace), sharing saves little and costs a review per user; stay per-user.
- **You can name an identity that may list and watch the resource wherever users
  watch it.** Usually a ClusterRole on that one resource. That identity reads more than
  any one user, so keep it narrow, and never share Secrets or anything you would not
  give that identity cluster-wide.
- **The audit log naming the reviewed user, rather than the watcher, is enough.** The
  watch is the shared identity's; the SubjectAccessReviews record who was asked about.

Otherwise stream per-user, which needs no configuration. You can switch a resource
either way later: only krm-foyer's flags change, never the page.

| Situation | Choose |
| --- | --- |
| A list many people watch in a shared namespace | Shared stream |
| Per-user or per-tenant namespaces | Per-user stream |
| Secrets, or anything sensitive cluster-wide | Per-user stream |
| One user with many tabs on the same list | Either; shared saves the extra watches |
| A tool that speaks the Kubernetes watch protocol | Native watch |

## Choosing a projection

These views are implemented in the pinned krm-stream **0.12.0** gateway, and krm-foyer
accepts all three. Pass `projection` on `/stream/v1`; omitting it selects `krm-full/v1`.

| Projection | Status | Secret values | Use when |
| --- | --- | --- | --- |
| `krm-full/v1` | Included | Omitted; paths and change revisions reported | The page edits resources and follows controller progress |
| `krm-spec/v1` | Omitted; status-only updates suppressed | Omitted; paths and change revisions reported | The page does not display status and should not receive its churn |
| `krm-raw/v1` | Included | Included | The page needs Secret values and the user may read them |

All three remove `metadata.managedFields` and the
`kubectl.kubernetes.io/last-applied-configuration` annotation. `krm-raw/v1` therefore
does **not** mean an unmodified native watch.

For example, watch a team's deployments without receiving status-only updates:

```http
GET /stream/v1?group=apps&version=v1&resource=deployments&namespace=app&labelSelector=team%3Da&projection=krm-spec%2Fv1
```

The existing browser URL helper accepts the same choice:

```js
const url = resourceStreamURL('/stream/v1', {
  group: 'apps', version: 'v1', resource: 'deployments', namespace: 'app',
  labelSelector: 'team=a', projection: 'krm-spec/v1',
});
```

Import `resourceStreamURL` from the krm-stream browser library, as the
[hello example](../examples/hello/web/app.js) does, and pass this URL to the connector.

There are three separate choices behind "only what this page is interested in":

- **Scope selects objects:** resource, namespace, optional name and label selector.
  The v1 gateway does not support general field selectors.
- **Projection selects content:** the three named views above. There is no arbitrary
  field list or status-only projection in the built-in set, and no automatic detection
  of sensitive fields inside custom resources.
- **Suppression selects updates:** the gateway compares projected content excluding
  `metadata.resourceVersion`, together with redaction records. An unchanged view
  produces no object event. A hidden Secret value rotation changes its redaction
  revision, so the page can learn that it changed without receiving the value. These
  revisions start again on a new connection; they are not a durable change history.

Every completed snapshot still includes every in-scope object. Suppression may leave
the page with an older `resourceVersion`; a guarded save can conflict and needs
reconciliation. Never replace that guard with a fresh version on an old patch, or
round-trip a projected object as a full replacement.

Projection reduces data exposure in this stream and avoids unnecessary browser work.
It does not restrict the user's other access: krm-foyer also permits `krm-raw/v1` and
native `/k8s` reads when Kubernetes allows them. Selectors likewise filter results;
they do not grant or restrict permissions. See the [design](design.md#streams-and-editing).

## Setting up shared watches

Shared watches are off until two flags are given:

```text
-shared-watch-resources=notes.hello.krm-foyer.example,configmaps
-shared-watch-token-file=/etc/krm-foyer/shared-watch/token
```

They are refused at start together with [several clusters](clusters.md): a shared watch is one
identity's, at one API server. A page on several clusters streams per user, and names the
cluster as `target`.

Resources are named as kubectl names them: `resource.group`, or `resource` for the core
group. Every other resource is streamed per-user, as before.

### Shared in some namespaces only

Some resources the identity must not read cluster-wide. RoleBindings are the example:
an application can watch the grants in its own namespace to learn when to ask "what may
I do?" again, but a ClusterRole for them would let the shared identity read every grant
in the cluster. Name those with the namespaces they are shared in:

```text
-shared-watch-namespaced-resources=voter/rolebindings.rbac.authorization.k8s.io
```

A stream of such a resource in a named namespace reads the shared watch, checked per
user exactly as below. In any other namespace, and across every namespace at once, it
is the user's own stream, opened with their token: krm-foyer never sends it to the
shared identity, which has no grant there. A resource is named in one flag or the
other, not both. With the chart:

```yaml
sharedWatches:
  namespacedResources:
    voter: [rolebindings.rbac.authorization.k8s.io]
```

The chart grants these with a Role and RoleBinding in each namespace, never a
ClusterRole.

### The identity

The token file holds a service account's token. That account needs:

- `list` and `watch` on each shared resource, wherever users will watch it: a
  ClusterRole bound with a ClusterRoleBinding, or for a namespaced resource a Role and
  RoleBinding in each of its namespaces;
- `create` on `subjectaccessreviews` in `authorization.k8s.io`;
- nothing else.

The chart grants the reviews with a ClusterRole of their own, holding only that rule.
Not `system:auth-delegator`: that built-in role also grants `create` on `tokenreviews`,
which krm-foyer does not need.

krm-foyer reads the file again as it changes, so a rotating token works. It never uses
the pod's own service account by itself: if you want that account to be the
shared-watch identity, point the flag at its projected token
(`/var/run/secrets/kubernetes.io/serviceaccount/token`) and give it only the grants
above. Otherwise mount a token of a separate account, as the
[Helm chart](../charts/krm-foyer) does with `sharedWatches.resources`, and as the
[e2e fixture](../test/e2e/cluster/foyer-values.yaml) relies on, where the pod's own
account is cluster-admin bait that must never be used.

### What happens for each stream

1. The browser opens `/stream/v1` for a shared resource, through the same gate as every
   stream: session, bounds, request rate.
2. krm-foyer asks the API server who the user is, with a SelfSubjectReview sent with
   the user's own token: the username, groups, UID and extras the API server makes of
   it. Nothing the browser sends, and no claim krm-foyer reads, decides this.
3. krm-foyer asks, as the shared-watch identity, whether that user may `list` and
   `watch` the scope (two SubjectAccessReviews). A denial wins over an allow; anything
   short of an allow is a refusal.
4. Only then is the stream served, from the scope's shared watch, which the first
   stream opened and the last stream out closes.
5. The question is asked again every `-recheck-interval` (30 seconds) and
   at every new snapshot. A no ends that user's stream with `FORBIDDEN`, and nobody
   else's.

A decision is reused for `-recheck-decision-ttl` (10 seconds) by the same user's
other streams of the same scope and by their rechecks: exactly the question the
reviews ask (the whole subject; the scope's group, version, resource, namespace and
name), nothing broader. The label selector is not part of that question, since RBAC
cannot grant by label, so streams that differ only in it share a decision. An error is
never reused.

### Revocation

A grant taken away ends a stream, shared or per-user, within:

| | Default | Flag |
| --- | --- | --- |
| The recheck interval | 30 seconds | `-recheck-interval` |
| plus the decision's lifetime | 10 seconds | `-recheck-decision-ttl` |
| plus one check | at most 10 seconds | |
| plus one write to the browser in progress | at most 10 seconds | `-stream-write-timeout` |
| **In all** | **60 seconds** | |

A program that changes access can [have it checked at once](live-access.md#a-call-to-check-now), and then it is within
two seconds.

The same two settings hold every open answer, native watches and followed logs included; how
the others are asked about is in [the recheck](bounds.md#the-recheck).

The write is there because krm-stream delivers events and rechecks one at a time:
a recheck waits for the write in progress. Without a bound on writes, a browser that
stopped reading would hold its stream open, unchecked, until the 30-minute response
duration. With it, the write fails and the stream ends. Since 0.7.0 krm-stream refuses
timed rechecks without a write timeout, and its
[revocation budget](https://github.com/ConfigButler/krm-stream/blob/main/docs/auth.md#revocation-budget)
breaks down the same parts.

Logout and session expiry are not affected: they end every stream within the
session-check interval, as before. A shared stream's reviews use the subject captured by
the SelfSubjectReview when the stream opened, and the others use the token the answer was
opened with. Neither refreshes the OIDC token or
learns new issuer group membership; the RBAC bound is not an issuer-disablement bound.

### What the browser gets when something fails

| What happened | The browser receives |
| --- | --- |
| RBAC does not allow the user `list` and `watch` | `FORBIDDEN`, terminal, with the API server's reason |
| The API server does not take the user's token | `UNAUTHENTICATED`, terminal |
| The API server could not answer a review, or its authorizer failed: a webhook that timed out, whichever way it is set to fail | `UPSTREAM_UNAVAILABLE`, not terminal, with the API server's hint if it gave one: the client retries |
| The API server takes the user's token but cannot say who it is (its SelfSubjectReview refused or empty) | `INTERNAL`, terminal: not `UNAUTHENTICATED`, since signing in again would not help, and a page that signs in again on it would loop |
| The API server refuses the shared-watch identity itself | `INTERNAL`, terminal, without the API server's message, which would name the identity. This is a configuration error: the log says `status_403` |

### Load on the API server

This is the load of shared streams. For the others see
[what rechecking costs](bounds.md#measured-what-rechecking-costs). Per stream opened: one SelfSubjectReview. Then two SubjectAccessReviews per decision,
and decisions are made per **user and scope**, not per stream. While a user has
streams of a scope open, the API server is asked about that pair roughly:

- once per recheck interval, when all its streams recheck within one decision's
  lifetime of each other, as one page's do;
- up to once per decision lifetime, when its streams were opened far apart and recheck
  at scattered times.

So, **as a planning estimate,** the steady load is around `2 × pairs / recheck
interval` reviews a second, and up to `2 × pairs / decision lifetime`, where *pairs* is
the number of distinct (user, scope) combinations with a stream open. Exact counts
depend on timing: a decision's lifetime starts when its review is sent, so a recheck
can land just inside it (and reuse it) or just outside (and ask again), and a run can
come out below the first figure. The rehearsal, 200 users on one scope opening
together, measured 12.9 reviews a second ([the rehearsal](bounds.md#measured-the-rehearsal)).
The same 200 users on nine distinct scopes each are nine times as many pairs, so nine
times the load; reusing decisions cannot remove that, since each scope is its own
question.

What a review costs depends on the cluster's authorizers. With RBAC alone, it is an
in-memory evaluation, with no storage. With a webhook authorizer in the chain, it can be
a blocking HTTP call to that webhook, so the load lands there too, at the webhook's
latency; measure it with `krm_foyer_access_check_duration_seconds{identity="shared"}`. The shared-watch
identity's client sends at most `-shared-watch-qps` (100) requests a second, bursts
twice that (at least one request). Reviews, watch openings, fallback lists and retries
share one transport budget; SelfSubjectReviews use each user's separate client. The
API server's priority and fairness applies on top. Reviews that
cannot be sent in time show as `error` results and `UPSTREAM_UNAVAILABLE` streams,
never as streams served without a check.

So that limit is also how many pairs a pod can hold: `-shared-watch-qps × recheck interval / 2`, which is 1500 by default. With
more, streams end because their turn does not come. Stay well below it, or raise the limit.

[Calls to check now](live-access.md#a-call-to-check-now) add two checks for each pair they are about, so four reviews, and
never more than one check a second for a pair, however many calls come. They take at most half of `-shared-watch-qps`,
and only what the rest leaves. So calls can bring the load up to the limit, and not past it, and with too many pairs they
are late.

How the two flags trade revocation time against load, as planning estimates for 200
users each on one scope (nine scopes each: multiply the load by nine):

| `-recheck-interval` / `-recheck-decision-ttl` | Revocation, at most | Reviews a second, together … scattered |
| --- | --- | --- |
| 30s / 10s (default) | 60 s | about 13 … up to 40 |
| 30s / 30s | 80 s | about 13 or fewer |
| 60s / 30s | 110 s | about 7 … up to 13 |
| 120s / 60s | 200 s | about 3 … up to 7 |

A lifetime as long as the interval caps the scattered case at the together figure, for
20 seconds more revocation time at the default interval. The defaults favour
revocation; relax them where the load matters more, and measure the result with
`krm_foyer_access_checks_total{identity="shared", source="api_server"}` rather than relying
on the table. The settings are the same ones that hold every other open answer.

#### Why not check only when something changes?

Kubernetes sends no notice that what a user may do has changed, so there is nothing to
wait for. One could watch RBAC's Roles and Bindings and recheck when they change, but:

- **RBAC is not all of authorization.** A webhook authorizer, the Node authorizer, or
  an external policy service can change an answer with no RBAC object to watch.
  Periodic reviews cover those changes for the captured subject. Issuer group changes
  also have no RBAC event, but require fresh identity resolution and a new token;
  repeating a SubjectAccessReview alone does not pick them up.
- **The shared-watch identity would read every Role and Binding** in the cluster: the
  whole access policy, a broader grant than it has now. A host that needs RBAC events
  for one namespace can share RoleBindings there alone (see
  [Shared in some namespaces only](#shared-in-some-namespaces-only)); krm-foyer itself
  does not watch them.

So krm-foyer rechecks on a timer, per stream, and takes [a call](live-access.md#a-call-to-check-now) from
whoever does know that something changed. Such a program may well be one that watches RBAC: it then has the
grant to read it, and krm-foyer does not. With it in place the timer can be longer, minutes for example, which
cuts the load by as much. The timer is then what holds for a change that nobody calls about.

Each replica holds its own shared watches. With several replicas, a scope has at most
one watch per replica.

### Metrics

| Metric | What to watch |
| --- | --- |
| `krm_foyer_upstream_watches_open{identity="shared"}` | Watches the shared-watch identity holds open: one per scope in use. The bare name selects both series, `user` and `shared`; `sum()` them for the total |
| `krm_foyer_upstream_watches_open{identity="user"}` | Watches opened with a user's own token, one per per-user stream |
| `krm_foyer_shared_subscriptions_open` | Streams reading from a shared watch. Divided by the shared watches, the reuse |
| `krm_foyer_shared_overflows_total` | Streams that fell so far behind that they got a fresh snapshot from the cache instead |
| `krm_foyer_access_checks_total{identity, source, result}` | Access decisions, `shared` streams' or a `user`'s own: from the API server or reused, allowed, denied or failed |
| `krm_foyer_access_check_duration_seconds{identity}` | How long a decision that asked the API server took. Near 10 seconds, rechecks start failing |
| `krm_foyer_subject_reviews_total{result}` | SelfSubjectReviews: resolved, refused, or failed |

How many streams one shared watch serves, as PromQL:

```text
krm_foyer_shared_subscriptions_open / ignoring(identity) krm_foyer_upstream_watches_open{identity="shared"}
```

Worth an alert: `krm_foyer_access_checks_total{result="error"}` rising (reviews failing:
answers end or are refused, which is safe, but users notice), and the check duration's p99
approaching 10 seconds.

### What sharing does not change

- **Writes** go through `/k8s` with the user's token, always. Nothing is ever written
  with the shared-watch identity.
- **Projections** are chosen per stream, as before.
- **Bounds** count each stream, shared or not: the stream limits per session and per
  replica bound the shared watches too, since a scope has a watch only while a stream
  reads it.

## Why sharing stays opt-in

The rehearsal turned 1800 watches into one, and it is tempting to share every
resource. krm-foyer does not, and does not plan to make it the default:

- **The identity would need everything.** Sharing every resource means one identity
  that may read everything any user may, and krm-foyer's reviews become the only thing
  between that identity's cache and each browser. Kept narrow, a mistake exposes one
  resource; kept broad, everything. krm-stream keeps sharing opt-in for the same
  reason.
- **The savings depend on overlap; the costs do not.** Sharing saves watches only where
  many streams watch the same scope. The reviews cost per user and scope wherever
  sharing is on, and on per-user scopes save nothing.
- **What every stream still costs stays.** Each stream still gets its own snapshot,
  connection and per-object work in krm-foyer and in the browser. The rehearsal's
  memory figures compare different snapshots, so they do not isolate what sharing
  saves there.
- **What is measured is consolidation.** The rehearsal shows many streams of one scope
  on one watch. It does not yet show varied scopes, streams opened at scattered times,
  sustained change, or the API server's CPU; measure those before sharing broadly.

Share the resources whose common scopes you know, with an identity narrowed to them:
in an application's own deployment, that can well be on by default.

## Native watches through `/k8s`

They work, they are bounded like any request, and they end with their session or their
user's access ([bounds](bounds.md#native-watches)). krm-foyer does not tell them apart from other
requests and measures nothing about them separately. A page follows one with krm-stream's
`connectNativeWatch`, which needs no route of its own. The two paths have not been compared
under the same workload yet; the views and the sharing are the gateway's alone.

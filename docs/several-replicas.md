# Several replicas

How krm-foyer runs as more than one pod, so that losing one, or upgrading, is not an outage.

**Status (2027-01-01): three of [four steps](#the-order-of-work) are built.** Any pod finishes a login, a
logout [reaches every pod](design.md#telling-the-other-pods), and the chart runs several replicas when
`replicaCount` says so. The default is one until a rollout and a lost pod have been measured under load.

## In short

krm-foyer needs no database for this, unless a logout must also end a session for
[a copy of its cookie](session-store.md). A session is [in its cookie](design.md#sessions), so any pod with
the same keys serves it, and finishes a login that another pod started. A logout, or a new login in the
same browser, has to end the streams that are open on every pod, so the pods tell each other. No sticky
sessions are needed. What is left is to measure.

## What works on any pod

| What | Why |
| --- | --- |
| Requests of a signed-in user, with CSRF proof | The session, its CSRF token and its end are in the cookie, and every pod has the keys |
| A login in progress | It is in a cookie too, sealed with [a key every pod derives](design.md#login) from the session keys |
| Rotating the session keys | In [three steps](design.md#rotating-the-session-keys), every pod opens every cookie throughout |
| A stream that reconnects | krm-stream has no resume: each connection starts with a fresh snapshot |
| A native watch that reconnects | It resumes from a `resourceVersion`, which is the API server's |
| Lost access | Each pod [asks the API server again](bounds.md#the-recheck) about the answers it has open |
| `/auth/check` and `/auth/whoami` | Each pod asks the API server, and reuses an answer for its own callers |
| A renewed certificate | Each pod reads the mounted files again |
| Logout, or a new login in the same browser | With `-notice-listen` and `-notice-peers`, the pods [tell each other](design.md#telling-the-other-pods), and the streams end on all of them |

## What each pod does for itself

With two pods and requests spread evenly, a session gets up to twice its limits. That is
[on purpose](#limits-stay-per-pod).

## Decisions

### Logins: a key derived from the session keys

Built: see [the login cookie's key](design.md#login) in the design.

### Logout: the pods tell each other

Built: [the design](design.md#telling-the-other-pods) says what is sent, when, and what happens when it
does not arrive. Three things about it matter here:

- **The promise is for pods that are reached at once:** their streams end within the
  [session check](bounds.md#the-session-check). A pod that only the second notice reaches ends them
  about 30 seconds later.
- **A repeated or replayed notice** can also end streams that a copy of the cookie opened since the
  logout. It only ever ends streams of that one session.
- **The chart adds** a headless Service, which lists the pods that are not ready too, since they may
  still have streams open, and a NetworkPolicy rule that admits no pods to the listener but
  krm-foyer's own. Nodes, and pods on a node's own network, get past any NetworkPolicy; for them
  there is the seal.

**That is about streams.** Only with [Valkey](design.md#sessions-in-valkey) is the session itself over,
on every pod and for a copied cookie. Every pod then also finds out by itself, so a notice that is lost
costs one session check at most, or [10 minutes](design.md#sessions-in-valkey) at a pod that cannot reach
Valkey.

### Limits stay per pod

Sharing counters would put a network call in front of every request, and something that must be up for
krm-foyer to work. The limits [are not a defense](bounds.md) against a determined user, and the ones that
protect a pod's memory are per pod by nature. With N pods, a session gets at most N times its limits.

Dividing the limits by N is worse: connections are not spread evenly, so users would get 429s well
below the limit.

### Rotating keys takes three steps

Built: see [rotating the session keys](design.md#rotating-the-session-keys). The old key goes once what
it sealed has ended: after the longer of `-session-absolute-timeout` and the ten minutes a login may take.
Pods with different keys are noticed by [a counter](bounds.md#what-is-measured).

The same goes for upgrades, where two versions run side by side: **a release must open the cookies of
the release before it.** A change of format takes two releases, or says that it signs everyone out.

### Rollouts

With two or more replicas, the chart has:

- **The new pod ready before an old one stops:** `RollingUpdate`, with `maxUnavailable: 0` and
  `maxSurge: 1`.
- **An old pod that keeps serving for 10 seconds** while the cluster stops sending it connections.
  Kubernetes does that itself (`preStop.sleep`, on by default from 1.30), so krm-foyer needs no flag.
  The grace period is 45 seconds, to fit the sleep and the 25 seconds krm-foyer takes to stop at most.
- **Streams that then end, and reconnect** to the other pods.

**With one replica, the pod is stopped before the next one starts** (`Recreate`), and for some seconds
nothing answers. A rolling update would have two pods side by side, and a single replica has no
listener to be told of a logout on: signing out at the old pod would leave a stream at the new one
open for up to `-max-response-duration`. Giving a single replica the listener too would open a port that
nobody needs.

**Going from one replica to several is the one rollout where that can happen.** Kubernetes first brings
the old version up to the new number, and then replaces it, so for a while there are several pods that
have no listener and tell nobody. To rule it out, scale to zero first; that is the outage an upgrade of
one replica is anyway.

An [earlier attempt](investigations/rollout-connections.md) with one pod and a delay of its own still left 0 to 2
connections unanswered in about half of the rollouts, and the cause was not found. So this is to be
measured, through a gateway as well as the NodePort, not assumed.

### The chart

| Value | Default | What for |
| --- | --- | --- |
| `replicaCount` | `1`, until step 4 below has passed; at most 8 | How many pods |
| `podDisruptionBudget.enabled` | on with two or more, never with one, where it would stop every drain | A node drain takes one pod at a time |
| `topologySpreadConstraints` | prefer different nodes, counting pods of the same version | One lost node is not an outage |

The rolling update, the headless Service (`<fullname>-pods`), the listener on port 9091 and its
NetworkPolicy rule come with two or more replicas and have no settings. The rule admits the release's
own pods, in its own namespace.

**At most 8 replicas,** because a pod [tells 15 others](design.md#telling-the-other-pods) of a logout. New
pods can be ready before the old ones have stopped, so a rollout of 8 can have 16 at once.

More than one replica needs Kubernetes 1.30, and the chart says so on an older one.

## What it costs

- **Size for one pod less.** When a pod stops, its streams open again on the others, all at once. Two
  pods with the default `-max-streams` of 2000 are good for 2000 streams in all, not 4000: with more, a
  lost pod means refusals.
- **The API server does more.** Each pod has its own shared watches and remembers its own access
  decisions, so N pods cost up to N times the watches and reviews of one. `-shared-watch-qps` is per pod.
- **Streams do not move.** After a rollout the last pod replaced has few. That evens out as streams
  reach `-max-response-duration` and reconnect.
- **Metrics are per pod.** Prometheus must scrape the pods, or the Service's endpoints. Scraping the
  Service by name gives one pod at random.

## Considered, and not chosen

| Option | Why not |
| --- | --- |
| **Valkey for the limits too** | krm-foyer uses it for [one question](design.md#sessions-in-valkey): is this session still open. Shared counters would write on every request, for limits that [need no sharing](#limits-stay-per-pod) |
| **Kubernetes objects** (Leases, ConfigMaps) | The pod would need permissions, and that its account [has none](design.md) is a promise of krm-foyer's |
| **Sticky sessions alone** | Each ingress has its own way to do it, and it fails when a pod goes away, which is when it matters. It is allowed, and never needed |
| **Leaving logout as it is** | Someone who signs out on a shared computer would leave another tab showing live data for up to 30 minutes. Today that is seconds |

## Proving it

Each test is seen to fail first. Those marked *attack* try to get past a boundary.

**Logins:** built, and [tested](testing.md#unit-tests) that way.

**Logout, and rotating the keys:** built, and [tested](testing.md#e2e-tests) end to end on two pods:
streams and native watches that end on both, also [with Valkey](testing.md#e2e-tests), the port between the pods tried from elsewhere, a pod that
cannot be told, and the three steps of a rotation.

**Rollout and loss,** which is left:
- A rolling upgrade under load, through Envoy Gateway and the NodePort: no failed login, and no
  request refused or left unanswered. This replaces the
  [pending spec](../test/e2e/foyer_rollout_test.go).
- A pod killed without warning, with 1800 streams over two pods: all are back on the other, within its
  memory limit.

**Everything else:** the e2e fixture's main krm-foyer runs two replicas without sticky sessions, so the
other claims are tested on them too. Specs that need a certain pod reach it through a Service of its own.

## The order of work

Each step is a pull request, and useful without the next:

1. **Logins finish on any pod.** Built: the derived key, the counter for unknown keys, and the three-step
   rotation. With one replica, a login in progress survives a restart.
2. **Logout reaches every pod.** Built: the notice, its listener, and the tests against forged ones.
3. **The chart runs several replicas.** Built: `replicaCount`, the rolling update, the disruption budget
   and the headless Service, with the e2e suite on two.
4. **Measure, then promise.** The rehearsal over two pods, the lost pod and the rollout. Put the numbers
   in [bounds](bounds.md), make two replicas the default, and take "one replica" out of the README, the
   design and the chart.

## Left out

- **Scaling by load.** Streams stay where they are, so a new pod helps only new ones. First measure what
  a pod can hold.
- **[Refresh](live-access.md#part-2-refresh).** It remembers a refreshed token for a minute, in one
  process, for tabs that refresh together. On several pods, two tabs could each spend a refresh token
  that works once. That is for refresh to solve when it is built.

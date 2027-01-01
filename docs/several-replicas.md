# Several replicas

How krm-foyer runs as more than one pod, so that losing one, or upgrading, is not an outage.

**Status (2027-01-01): the first two of [four steps](#the-order-of-work) are built:** any pod can finish
a login, and a logout [reaches every pod](design.md#telling-the-other-pods). The chart still installs one
replica. This page is the plan; what it describes moves to [the design](design.md) as each part is built.

## In short

krm-foyer needs no database for this. A session is [in its cookie](design.md#sessions), so any pod with
the same keys can already serve it, and finish a login that another pod started. A logout, or a new login
in the same browser, has to end the streams that are open on every pod. For that the pods tell each
other, which is built; the chart does not turn it on yet. The rest is the chart, a rollout that drops
nobody, and measurements.

## What works on any pod already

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

## What does not

With two pods and requests spread evenly:

| What | What happens | After this plan |
| --- | --- | --- |
| Limits per session | A session gets up to twice as much | The same, on purpose |
| Upgrades | The chart stops the old pod before it starts the new one | The new one is ready first |

## Decisions

### Logins: a key derived from the session keys

Built: see [the login cookie's key](design.md#login) in the design.

### Logout: the pods tell each other

Built: [the design](design.md#telling-the-other-pods) says what is sent, when, and what happens when it
does not arrive. Three things about it matter for the plan:

- **The promise is for pods that are reached at once:** their streams end within the
  [session check](bounds.md#the-session-check). A pod that only the second notice reaches ends them
  about 30 seconds later.
- **A repeated or replayed notice** can also end streams that a copy of the cookie opened since the
  logout. It only ever ends streams of that one session.
- **What the chart adds:** the headless Service, which lists the pods that are not ready too, since they
  may still have streams open, and a NetworkPolicy rule that admits krm-foyer's own pods alone to the
  listener.

Logout still revokes nothing: a copied cookie works until the session ends, on every pod, as it does
now.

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

### A rollout that drops nobody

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
open for up to `-max-response-duration`.

An [earlier attempt](investigations/rollout-connections.md) with one pod and a delay of its own still left 0 to 2
connections unanswered in about half of the rollouts, and the cause was not found. So this is to be
measured, through a gateway as well as the NodePort, not assumed.

### The chart

| Value | Default | What for |
| --- | --- | --- |
| `replicaCount` | `1`, then `2` once step 4 below has passed | How many pods |
| `podDisruptionBudget.enabled` | on with two or more, never with one, where it would stop every drain | A node drain takes one pod at a time |
| `topologySpreadConstraints` | prefer different nodes, counting pods of the same version | One lost node is not an outage |

The rolling update, the headless Service (`<fullname>-pods`), the listener on port 9091 and its
NetworkPolicy rule come with two or more replicas and have no settings. The rule admits the release's
own pods, in its own namespace. More than one replica needs Kubernetes 1.30, and the chart says so on
an older one.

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
| **Redis or Valkey** | It would give shared limits and real revocation of a session. But it is one more thing to run, secure and keep available, and every request would depend on it. It is the one to come back to if revocation is ever a requirement |
| **Kubernetes objects** (Leases, ConfigMaps) | The pod would need permissions, and that its account [has none](design.md) is a promise of krm-foyer's |
| **Sticky sessions alone** | Each ingress has its own way to do it, and it fails when a pod goes away, which is when it matters. It is allowed, and never needed |
| **Leaving logout as it is** | Someone who signs out on a shared computer would leave another tab showing live data for up to 30 minutes. Today that is seconds |

## Proving it

Each test is seen to fail first. Those marked *attack* try to get past a boundary.

**Logins:** built, and [tested](testing.md#unit-tests) that way.

**Logout.** What unit tests can show [is shown](testing.md#unit-tests), forged notices included. End to
end, with two pods, is left:
- Streams and native watches of one session are open on both pods. A logout on either ends them all
  within 10 seconds, and the API server's audit log shows its watches end. Another user's go on.
- *Attack:* the listener is not reachable through the origin, nor from a pod that is not krm-foyer's.
- With the other pod unreachable, logout still answers, and the failure is counted.

**Rollout and loss**
- Key rotation in the three steps, with users signed in: no 401.
- A rolling upgrade under load, through Envoy Gateway and the NodePort: no failed login, and no
  request refused or left unanswered. This replaces the
  [pending spec](../test/e2e/foyer_rollout_test.go).
- A pod killed without warning, with 1800 streams over two pods: all are back on the other, within its
  memory limit.

**Everything else:** the e2e fixture itself runs two replicas without sticky sessions, so every existing
claim is tested on them. Specs that need a certain pod reach it through a Service of its own.

## The order of work

Each step is a pull request, and useful without the next:

1. **Logins finish on any pod.** Built: the derived key, the counter for unknown keys, and the three-step
   rotation. With one replica, a login in progress survives a restart.
2. **Logout reaches every pod.** Built: the notice, its listener, and the tests against forged ones.
3. **The chart runs several replicas.** `replicaCount`, the rolling update, the disruption budget and the
   headless Service, with the e2e suite on two. Its metrics helper has to add up the pods first.
4. **Measure, then promise.** The rehearsal over two pods, the lost pod and the rollout. Put the numbers
   in [bounds](bounds.md), make two replicas the default, and take "one replica" out of the README, the
   design and the chart.

## Left out

- **Scaling by load.** Streams stay where they are, so a new pod helps only new ones. First measure what
  a pod can hold.
- **Revoking one session everywhere.** It needs a store; see Redis above.
- **[Refresh](live-access.md#part-2-refresh).** It remembers a refreshed token for a minute, in one
  process, for tabs that refresh together. On several pods, two tabs could each spend a refresh token
  that works once. That is for refresh to solve when it is built.

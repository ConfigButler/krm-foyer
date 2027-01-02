# Several replicas

How krm-foyer runs as more than one pod, so that losing one, or upgrading, is not an outage.

**Status (2027-01-01): three of [four steps](#the-order-of-work) are built.** Any pod finishes a login, a
logout ends the session on every pod, and the chart runs several replicas when `replicaCount` says so and
there is a [Valkey](session-store.md). A rollout and a lost pod have not been measured under load yet.

## In short

A session is [in its cookie](design.md#sessions), so any pod with the same keys serves it, and finishes a
login that another pod started. What a pod cannot know by itself is that a session has ended at another.
So every pod [asks Valkey](design.md#sessions-in-valkey), and the chart refuses more than one replica
without it. No sticky sessions are needed. What is left is to measure.

## What works on any pod

| What | Why |
| --- | --- |
| Requests of a signed-in user, with CSRF proof | The session, its CSRF token and its end are in the cookie, and every pod has the keys |
| A login in progress | It is in a cookie too, sealed with [a key every pod derives](design.md#login) from the session keys |
| Rotating the session keys | In [three steps](design.md#rotating-the-session-keys), every pod opens every cookie throughout |
| A stream that reconnects | krm-stream has no resume: each connection starts with a fresh snapshot |
| A native watch that reconnects | It resumes from a `resourceVersion`, which is the API server's |
| Lost access | Each pod [asks the API server again](bounds.md#the-recheck) about the answers it has open. [A call to do so now](live-access.md#a-call-to-check-now) reaches every pod through Valkey |
| `/auth/check` and `/auth/whoami` | Each pod asks the API server, and reuses an answer for its own callers |
| A renewed certificate | Each pod reads the mounted files again |
| Logout, or a new login in the same browser | It removes the session's [record in Valkey](design.md#sessions-in-valkey). Every pod asks for that record at every request, and for what is open at every [session check](bounds.md#the-session-check) |

## What each pod does for itself

With two pods and requests spread evenly, a session gets up to twice its limits. That is
[on purpose](#limits-stay-per-pod).

## Decisions

### Logins: a key derived from the session keys

Built: see [the login cookie's key](design.md#login) in the design.

### Logout: every pod asks Valkey

Built: see [sessions in Valkey](design.md#sessions-in-valkey). A pod that asks does not depend on being
reached by another, and a pod that starts later gets the same answer. Streams on other pods end within one
session check, or 10 minutes at a pod that cannot reach Valkey. It also ends the session itself, so that a
copy of the cookie is worth nothing. Without Valkey, not even a single pod can do that.

### Limits stay per pod

Sharing counters would mean a write to Valkey for every request, and limits that stop working when it is
down. The limits [are not a defense](bounds.md) against a determined user, and the ones that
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

With Valkey, the chart has, for one replica as for several:

- **The new pod ready before an old one stops:** `RollingUpdate`, with `maxUnavailable: 0` and
  `maxSurge: 1`.
- **An old pod that keeps serving for 10 seconds** while the cluster stops sending it connections.
  Kubernetes does that itself (`preStop.sleep`, on by default from 1.30), so krm-foyer needs no flag.
  The grace period is 45 seconds, to fit the sleep and the 25 seconds krm-foyer takes to stop at most.
- **Streams that then end, and reconnect** to the other pods.

**Without Valkey, the pod is stopped before the next one starts** (`Recreate`), and for some seconds
nothing answers. Two pods side by side would not know of each other's logouts: signing out at the old one
would leave a stream at the new one open for up to `-max-response-duration`. So do not use `kubectl scale`
there, which the chart cannot refuse.

An [earlier attempt](investigations/rollout-connections.md) with one pod and a delay of its own still left 0 to 2
connections unanswered in about half of the rollouts, and the cause was not found. So this is to be
measured, through a gateway as well as the NodePort, not assumed.

### The chart

| Value | Default | What for |
| --- | --- | --- |
| `replicaCount` | `1`. More needs `valkey.address` | How many pods |
| `podDisruptionBudget.enabled` | on with two or more, never with one, where it would stop every drain | A node drain takes one pod at a time |
| `topologySpreadConstraints` | prefer different nodes, counting pods of the same version | One lost node is not an outage |

The rolling update comes with Valkey and has no settings. It needs Kubernetes 1.30, and the chart says so
on an older one.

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
| **Pods that tell each other of a logout,** without Valkey | It ends streams, and not the session: a copy of the cookie opens new ones. A pod that is not reached goes on, and nobody finds out. It takes a port between the pods, and a bound on how many there are |
| **Kubernetes objects** (Leases, ConfigMaps) | The pod would need permissions, and that its account [has none](design.md) is a promise of krm-foyer's |
| **Sticky sessions alone** | Each ingress has its own way to do it, and it fails when a pod goes away, which is when it matters. It is allowed, and never needed |
| **Leaving logout as it is** | Someone who signs out on a shared computer would leave another tab showing live data for up to 30 minutes. Today that is seconds |

## Proving it

Each test is seen to fail first. Those marked *attack* try to get past a boundary.

**Logins:** built, and [tested](testing.md#unit-tests) that way.

**Logout, and rotating the keys:** built, and [tested](testing.md#e2e-tests) end to end on two pods: the
session and a copy of its cookie refused on both, streams and native watches that end on both, and the
three steps of a rotation.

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
2. **Logout reaches every pod.** Built: the records in Valkey, which every pod asks for.
3. **The chart runs several replicas.** Built: `replicaCount`, the rolling update and the disruption
   budget, with the e2e suite on two.
4. **Measure, then promise.** The rehearsal over two pods, the lost pod and the rollout. Put the numbers
   in [bounds](bounds.md), recommend two replicas and Valkey for production, and take "not yet measured"
   out of the README.

## Left out

- **Scaling by load.** Streams stay where they are, so a new pod helps only new ones. First measure what
  a pod can hold.
- **[Refresh](live-access.md#part-2-refresh).** It remembers a refreshed token for a minute, in one
  process, for tabs that refresh together. On several pods, two tabs could each spend a refresh token
  that works once. That is for refresh to solve when it is built.

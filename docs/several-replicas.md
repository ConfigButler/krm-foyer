# Several replicas

How krm-foyer runs as more than one pod, so that losing one, or upgrading, is not an outage.

**Status (2027-01-01): the first of [four steps](#the-order-of-work) is built,** logins that any pod can
finish. The chart still installs one replica. This page is the plan; what it describes moves to
[the design](design.md) as each part is built.

## In short

krm-foyer needs no database for this. A session is [in its cookie](design.md#sessions), so any pod with
the same keys can already serve it, and finish a login that another pod started. One thing is still tied
to one pod: **a logout** only ends the streams that are open on the pod that handles it. For that, the
pods tell each other. The rest is the chart, a rollout that drops nobody, and measurements.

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

## What does not

With two pods and requests spread evenly:

| What | What happens | After this plan |
| --- | --- | --- |
| Logout, or a new login in the same browser | A stream another tab has on the other pod goes on for up to `-max-response-duration`, 30 minutes | It ends within the [session check](bounds.md#the-session-check), as today |
| Limits per session | A session gets up to twice as much | The same, on purpose |
| Upgrades | The chart stops the old pod before it starts the new one | The new one is ready first |

## Decisions

### Logins: a key derived from the session keys

Built: see [the login cookie's key](design.md#login) in the design.

### Logout: the pods tell each other

The pod that handles a logout ends the session's streams itself, as today, and sends a notice to every
other pod, which does the same.

- **What is sent:** the session's [handle](../internal/session/session.go) and the time. The handle is a
  hash: nobody can sign in with it.
- **Sealed** with a third key derived from the session keys. Only a krm-foyer with the same keys can
  write or read a notice, so the pods need no certificates for each other. A notice older than a minute
  is refused; a replayed one only ends what was ended already.
- **Where:** a listener of its own, like the metrics, never on the origin. A headless Service lists the
  pods, those that are not ready included, since they may still have streams open. The NetworkPolicy
  admits krm-foyer's own pods alone.
- **When:** at once, and again after 30 seconds with a new lookup, for a pod that DNS did not list yet
  or that did not answer. The user does not wait for it.
- **If it never arrives,** the stream ends at `-max-response-duration`. The failure is logged and
  counted.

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

- **The new pod is ready before an old one stops:** `RollingUpdate`, with `maxUnavailable: 0` and
  `maxSurge: 1`.
- **An old pod keeps serving for 10 seconds** while the cluster stops sending it connections. Kubernetes
  can do that itself (`preStop.sleep`), so krm-foyer needs no flag. The grace period goes from 30 to 45
  seconds, to fit the sleep and krm-foyer's own 20 seconds.
- **Its streams then end, and reconnect** to the other pods.

An [earlier attempt](investigations/rollout-connections.md) with one pod and a delay of its own still left 0 to 2
connections unanswered in about half of the rollouts, and the cause was not found. So this is to be
measured, through a gateway as well as the NodePort, not assumed.

### The chart

| Value | Default | What for |
| --- | --- | --- |
| `replicaCount` | `1`, then `2` once step 4 below has passed | How many pods |
| `podDisruptionBudget.enabled` | on with two or more | A node drain takes one pod at a time |
| `topologySpreadConstraints` | prefer different nodes | One lost node is not an outage |

The headless Service, the listener and its NetworkPolicy rule come with two or more replicas and have
no settings.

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

**Logout**
- Streams and native watches of one session are open on both pods. A logout on either ends them all
  within 10 seconds, and the API server's audit log shows its watches end. Another user's go on.
- *Attack:* a notice that is not sealed, sealed with another key, too old, or too large ends nothing; the
  listener is not reachable through the origin; no notice, log line or metric holds a token, a cookie or
  a session ID.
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
2. **Logout reaches every pod.** The notice, its listener, and the tests against forged ones.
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

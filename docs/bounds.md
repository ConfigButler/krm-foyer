# Bounds

What krm-foyer limits on its own, why, and what it deliberately leaves alone. The
[design](design.md#access) lists the bounds as requirements; this document explains each
choice, records what was left out and why, and says how to read the metrics that show
how close real traffic comes to each bound.

A *bound* is something krm-foyer limits, such as how long a response may stay open. Its
*limit* is the configured value, such as 30 minutes.

**Decisions (2026-10-02):**

- **Native watches stay open, and are not a special case.** Every bound applies to every
  request through `/k8s`, so krm-foyer never has to tell a watch from any other request.
  Live-view recovery belongs in a client library ([watches](watches.md)); the gateway
  connector and krm-stream's native connector both do it. See [native watches](#native-watches).
- **Five bounds**, each configurable with a documented default: the request rate per
  session, concurrent requests per session and per replica, how long a response may
  stay open, and the bytes of a response, counted decoded. On top of them, every open
  response ends when its session ends.
- **Every open answer is checked again** (2026-12-24): every 30 seconds krm-foyer asks the
  API server whether its user may still read it, and a no ends it. This is not a bound of
  krm-foyer's but the API server's own answer, asked more than once. See
  [the recheck](#the-recheck).
- **A response cut short is aborted, never ended cleanly**, so a part of an answer can
  never pass for the whole of it. See [cutting a response short](#cutting-a-response-short).
- **A response too large gets a 502 only when its size is known before it starts.**
  Otherwise the answer has begun, and it is cut short. See [response bytes](#response-bytes).
- **No bound on page size.** It would not reliably bound what a list costs. See
  [left out](#left-out-a-bound-on-page-size).
- **Streams are bounded on their own** (2026-10-02): how many a session, and a replica,
  may have open, counted apart from requests through `/k8s`. Opening one draws on the
  same request rate, and the response duration and the session check hold it like any
  other response. See [streams](#streams).
- **Metrics come from the Prometheus client**, on a listener of their own, labelled only
  by fixed sets of values. OpenTelemetry is kept for tracing, if that is ever added. See
  [metrics](#metrics).

## What a bound is for

krm-foyer is for applications that talk to Kubernetes from a browser, so the bounds are
shaped by what a browser does: what a page sends when it loads, what a tab keeps open,
and what goes wrong in page code. They protect krm-foyer and the API server from load
that no person generates: a retry loop, a leaked watch, a component that turns every
render into a request, a compressed answer that expands a thousandfold.

They are not three other things:

- **Not an access rule.** A bound never changes what a request may do, only how much and
  how long. [Kubernetes alone decides](design.md#access) what is allowed.
- **Not a limit on export.** A user allowed to list a namespace can retrieve all of it
  through repeated pages, and should be able to.
- **Not a defense against a determined user.** The per-session bounds are per session,
  and a new session costs one login. A signed-in user who wants to cause more load can
  open more sessions, or sign in at the issuer and call the API server directly. Load
  from a user is the API server's to limit: [API Priority and
  Fairness](https://kubernetes.io/docs/concepts/cluster-administration/flow-control/)
  charges every request to the user who made it, whichever client sent it.

**Every bound is per replica.** krm-foyer keeps no shared counters. With one replica, the
chart's default, that is the whole deployment. With [several](several-replicas.md#limits-stay-per-pod),
a session whose requests reach N replicas gets up to N times its per-session limits, and the
per-replica limits are what hold.

The per-replica bounds on concurrent requests are the ones that protect krm-foyer itself,
however many sessions there are. The byte bound limits one response, not the total:
krm-foyer streams, so a response costs it the same memory whatever its size, and the
number of responses in flight is what the concurrency bound caps.

## Native watches

A native watch is a `GET` that the API server answers with a stream of events. A browser
can read one: `fetch` exposes a response body as a stream, so page code can read events
as they arrive. The code must then do what every Kubernetes client does: parse events,
complete initialization before resuming from a checkpoint, reconnect when the stream
ends, and start a fresh snapshot when history expires.

krm-stream's gateway and browser library handle live-view recovery for applications.
They are the current browser recommendation ([watches](watches.md)), and the hello
example uses them. So the question was whether native watches through `/k8s` should stay at
all. **They stay**, for three reasons:

- **Refusing them would be an access rule.** RBAC already says who may watch what.
  krm-foyer refusing a verb that RBAC allows is exactly the second set of rules the
  design avoids. krm-foyer blocks as little as possible.
- **They work today**, against the real API server, and a spec proves it.
- **They cost almost nothing extra.** What they need, an end when the session or the
  user's access ends and cancellation at the API server, every long response needs too: a
  followed log, or a slow list open at logout. krm-stream's per-user streams use the same gate.
- **They are no way around a check.** An open native watch is [checked
  again](#the-recheck) as a stream is, so refusing them would protect nothing.

There is no watch client in the [browser helper](frontend.md). krm-stream's browser library has
one, `connectNativeWatch`, which lists, watches and resumes with the same connection states and
the same store as a stream, so no page has to write recovery itself. The
[environments example](../examples/environments) follows its requests with it.

**krm-foyer does not tell watches apart.** It was going to, and two measurements against
the real API server (k3s in the e2e fixture, 2026-10-02) showed why it should not:

- **The response does not say.** A JSON watch is served as plain `application/json`;
  only the other encodings get `;stream=watch`. That is in Kubernetes'
  [watch handler](https://github.com/kubernetes/apiserver/blob/master/pkg/endpoints/handlers/watch.go).
- **The request has many spellings.** The API server takes the first `watch` value after
  Go's query parsing: anything but `0` or `false`, in any case, is a watch, including an
  empty value, `watch=yes` and a bare `watch`. `%77atch=1` is a watch, a pair with a
  semicolon is dropped, and the deprecated `/watch/` paths are watches too. A `GET` of
  one named object ignores `watch`. Matching all of that is a second parser of exactly
  the kind krm-foyer [avoids for paths](design.md#access).

So the bounds are written not to need it. Concurrency counts every request in flight,
the duration, the session check and the recheck apply to every response, and a response
cut short is aborted whatever it is. A watch is simply a request that stays open.

krm-stream's streams are bounded on their own: see [streams](#streams).

## The bounds

| Bound | Flag | Default | When it is reached |
| --- | --- | --- | --- |
| Request rate per session | `-session-request-rate`, `-session-request-burst` | 20 a second, bursts of 100 | 429 `RequestRateExceeded` with `Retry-After` |
| Concurrent requests per session | `-max-session-concurrent-requests` | 64 | 429 `TooManyConcurrentRequests` |
| Concurrent requests per replica | `-max-concurrent-requests` | 2000 | 429 `TooManyConcurrentRequests` |
| Streams open per session | `-max-session-streams` | 32 | 429 `TooManyStreams` |
| Streams open per replica | `-max-streams` | 2000 | 429 `TooManyStreams` |
| Response duration | `-max-response-duration` | 30 minutes | The response is [cut short](#cutting-a-response-short) |
| Response bytes, decoded | `-max-response-bytes` | 32 MiB | 502 `ResponseTooLarge` if known in advance; otherwise [cut short](#cutting-a-response-short) |
| Session check | `-session-check-interval` | 5 seconds | An open response whose session has ended is [cut short](#the-session-check) |
| Recheck | `-recheck-interval`, `-recheck-decision-ttl` | 30 seconds, answers reused for 10 | An open answer its user may no longer read [ends](#the-recheck) |
| One write of a stream | `-stream-write-timeout` | 10 seconds | The stream ends: its browser stopped reading |

Why these defaults:

- **20 requests a second, bursts of 100.** The burst covers a cold page load, discovery
  included, which can send dozens of requests at once. Twenty a second, sustained, is
  far above what a person clicking generates, and a tight loop meets the bound within
  seconds.
- **64 concurrent requests per session.** Over HTTP/1.1 a browser opens at most six
  connections to one host, so it never gets near this. Over HTTP/2, a cold page load can
  have dozens of requests in flight for a moment. Sixty-four leaves room for that next
  to a dozen open watches. A page that leaks watches meets the limit, and from then on
  every request of that session is refused, which makes the leak hard to miss.
- **2000 concurrent requests per replica.** Each one holds a connection or HTTP/2 stream
  to the browser and another to the API server. This is still a capacity hypothesis:
  [the rehearsal](#measured-the-rehearsal) measured streams, not native watches through
  `/k8s`, which pass through a lighter path. Measure them before relying on it.
- **32 streams per session.** A page shows a handful of live lists, and one session is
  every tab of the application in that browser. Thirty-two leaves room for several tabs
  with several streams each, and a page that leaks streams meets it.
- **2000 streams per replica, provisionally.** In [the rehearsal](#measured-the-rehearsal),
  1800 streams of one small note each took about 250 MiB of resident memory on one
  replica, so 2000 like them would take about 300 MiB. That holds for that workload only:
  a stream's cost grows with its snapshot, its objects and how often they change. Measure
  your own scopes before sizing a replica by it.
- **30 minutes per response.** Ordinary requests finish in seconds; the API server gives
  them 60 at most. What stays open is a watch or a followed log. Thirty minutes is the
  shortest time the API server itself keeps a watch open when the client names no
  `timeoutSeconds` (it picks between `--min-request-timeout`, 1800 seconds by default,
  and twice that). Clients that name a shorter `timeoutSeconds`, as client-go does
  (five to ten minutes), never meet this bound. A session's end is fixed at login, so
  neither an open response nor a reconnect keeps it, or ends it sooner.
- **32 MiB per response.** That fits an unpaginated list of a few thousand ordinary
  objects. gzip expands at most about a thousandfold, so a compressed bomb is stopped
  after some 32 KiB of what the API server sent.
- **A session check every 5 seconds.** Logout and expiry cut open responses short within
  that time, or twice it at worst (see [the session check](#the-session-check)).
- **A recheck every 30 seconds, an answer reused for 10.** Lost access ends an open answer
  within a minute. [Measured](#measured-what-rechecking-costs), 200 users with nine
  different questions each cost 58 small reviews a second.

### How a bound answers

A refusal is an [interruption](design.md#interruptions), like every other answer
krm-foyer gives instead of the API server's. It carries the `Krm-Foyer-Interruption`
header, and its `Status` names the bound in `details.causes`: one cause with reason
`BoundReached`, the bound as the metrics name it in `field` (such as
`session_concurrent_requests`), and its limit in `message`.

That header is what tells krm-foyer's 429 from the API server's. The API server sends
429s of its own, from Priority and Fairness, and they pass through unchanged and without
the header, since the proxy passes no upstream header outside its allowlist.

The header says that krm-foyer answered. It does not, on its own, say that Kubernetes
never saw the request; that depends on the reason, and the
[interruptions table](design.md#interruptions) says it for each:

- **`RequestRateExceeded`, `TooManyConcurrentRequests` and `TooManyStreams`** are decided
  before anything is sent. The request did not reach Kubernetes, so code may send it again, a change
  included.
- **`ResponseTooLarge`** is decided on the API server's answer. The request reached
  Kubernetes and may have taken effect. Code may repeat a `GET`, but must never resend
  a change on this answer without finding out first whether it happened.

`Retry-After` comes only where waiting is known to help: for the request rate it is the
time until the session may send its next request, rounded up to whole seconds. A
concurrency slot frees when another request ends, and nobody knows when that will be, so
`TooManyConcurrentRequests` carries no `Retry-After` rather than a number made up.

### Cutting a response short

A response can end in six ways:

| Cause | What the browser sees |
| --- | --- |
| The API server ends it: the answer is complete, or a watch reached its `timeoutSeconds` | The end of the response |
| The browser goes away | Nothing; nobody is left |
| The response duration is reached | An aborted response |
| The response-byte bound is reached | An aborted response |
| Its session ends: logout or a new login in the same browser, or absolute or token expiry. Or Valkey gives no answer about it [for too long](design.md#sessions-in-valkey) | An aborted response, within the [session check](#the-session-check) |
| Its user may no longer read it, or the API server could not say | An aborted response, within [the recheck](#the-recheck). A stream ends with an event that says why. If the API server says no before any of the answer was passed on, it is [a 403](design.md#interruptions) |

When krm-foyer cuts a response short, it does two things:

- **It cancels its request to the API server**, so the API server releases the watch, or
  stops the work, at once rather than at its own timeout.
- **It aborts the response to the browser.** Over HTTP/2 the stream is reset; over
  HTTP/1.1 the connection is closed before the final chunk. The browser sees a network
  error, never a clean end.

A clean end would be friendlier to a watch, but krm-foyer does not know which responses
are watches, and for anything else a clean end would make the first part of an answer
look like the whole of it. For a watch the abort makes no difference: Kubernetes clients
resume after a broken connection exactly as after an end, from the last
`resourceVersion` they saw. If the session has ended, the resumed request gets the 401
[interruption](design.md#interruptions), and the application signs in again. If access
has ended, it gets Kubernetes' own 403.

Both steps must work while the response is blocked. A read from the API server is
unblocked by cancelling its request. A write to a browser that has stopped reading is
unblocked by a write deadline, so a stalled tab cannot keep a response open past its
bound.

### The session check

Every open response asks, once per interval, whether its session is still live: not past
its end, and not ended since the response opened, by a logout or a new
login in the same browser. The end came with the cookie, and a logout marks the responses
that a small registry holds while they are open.

With [Valkey](design.md#sessions-in-valkey), the check also asks there whether the session is still
open, so a logout at any pod ends the responses at every pod within this bound. All responses of one
session at a pod share the question, and its answer for a second. So a session asks once a second at
most for these checks, however many streams it has open: with one stream every 5 seconds, and with
streams that were opened at different moments up to 5 times as often. While Valkey cannot be
reached, or has too much to answer, they go on for up to 10 minutes since it last said that the
session is open.

Without Valkey, a response that a copy of the cookie opens after the logout is not marked: such a
copy stays a session ([sessions](design.md#sessions)).

The check is given at most one interval to answer, and one that does not ends the
response: fail closed, as the [session lifecycle](design.md#session-lifecycle)
requires. So a response is cut short within one interval of its session ending, plus at
most one more for a check that hangs: 5 seconds normally, 10 at worst, with the defaults.

Without Valkey the check reads nothing: it compares two times and a flag, in memory. A logout
then ends responses in the process that handles it alone, which is why the chart runs
[several pods](several-replicas.md) only with Valkey.

### The recheck

Kubernetes checks a watch when it starts and never again. So while an answer is open,
krm-foyer asks the API server every `-recheck-interval` whether its user may still read it:
a SelfSubjectAccessReview, sent with the user's own token. Only a yes lets the answer go on.
([Why, and what was decided](live-access.md#part-1-every-open-answer-is-checked-again).)

| Open answer | Asked: may the user | On a no |
| --- | --- | --- |
| Native watch, or a list still being sent | `list` or `watch` what its path names | [Cut short](#cutting-a-response-short); a retry gets Kubernetes' 403 |
| Followed log, or another `GET` of one object or subresource | `get` it | The same |
| Per-user stream | `list` or `watch` its scope | `FORBIDDEN`, terminal |
| [Shared stream](watches.md#what-happens-for-each-stream) | `list` and `watch` its scope, asked by the shared-watch identity | `FORBIDDEN`, terminal |
| A write, or discovery | Nothing: a write has happened, and discovery holds no objects | |

- **`list` or `watch` is enough**, because krm-foyer [does not tell a watch from a
  list](#native-watches), and whoever may still list a resource can read all a watch of it
  would say. `watch` is asked only when `list` is refused, so most checks are one review.
- **The question is the request's own.** The resource, namespace, name and subresource are
  read from the path that was checked and forwarded, as the API server reads them. A field
  selector that requires one `metadata.name` counts as the name, so a role that names one
  object keeps a watch of it. Both selectors go along, for authorizers that use them,
  except for the deprecated `/watch/` paths, for which Kubernetes tells its own authorizers
  none either.
- **Nothing is asked at opening.** The API server has just decided the request itself, so the
  first question comes one interval later. The same holds when a per-user stream opens its watch
  again. (A shared stream's watch is another identity's, so its user is asked about first.)
- **No answer is not a yes.** When a review fails, or takes more than 10 seconds, the answer
  ends as one that may be tried again: a stream with `UPSTREAM_UNAVAILABLE`, not terminal,
  and anything else is cut short. The API server decides on the retry. An authorizer that
  failed (`evaluationError`, without an allow) is no answer either, even if it says denied,
  as a webhook with `failurePolicy: Deny` does: the API server would have answered the
  request itself with a 500.
- **An answer is reused** for `-recheck-decision-ttl` for exactly the same question: the API
  server (so never for [another cluster](clusters.md)), the token, the verbs, the resource and both selectors. Ten tabs on one list ask once.
  Its age counts from when it was asked for. A review that failed is never reused.

Lost access therefore ends an open answer within the interval, plus the reuse of an answer,
plus one check of at most 10 seconds: 50 seconds at the defaults. A stream may add one write
in progress, at most `-stream-write-timeout`: 60 seconds in all. An authorization webhook
adds whatever time the API server caches that webhook's answers
(`--authorization-webhook-cache-authorized-ttl`, 5 minutes unless set): krm-foyer asks the
API server, and cannot see past its cache.

A program that changes access can have what is open [asked about at once](live-access.md#a-call-to-check-now). Such a
call brings nothing but this same question sooner, and reuses no answer from before it. A pod asks about
at most 500 open answers a second because of calls.

`-recheck-interval=0` turns the recheck off, and an open answer then outlives lost access for
up to the response duration. krm-foyer refuses to start with that setting and
[shared watches](watches.md) together: nothing else would check a shared stream.

**The user must be allowed to ask.** Kubernetes grants every signed-in user `create` on
`selfsubjectaccessreviews` through the `system:basic-user` ClusterRole. In a cluster that
withdrew it, every open answer ends at its first check, and the log says so by name. The
log says the same of an API server that refuses a user everything, reviews included, as kcp
does for a workspace they [may no longer enter](kcp.md#two-things-to-take-away).

### Response bytes

The bound counts decoded bytes. krm-foyer asks the API server for gzip and
[decodes it](design.md#upstream-responses), so the bound applies to what the browser
receives, and a small compressed body cannot expand past it.

The design first said a response over the bound gets a 502. That can only be true before
the response starts, and usually it has started already. krm-foyer streams: it passes on
the status and headers as soon as they arrive, then the body as it comes. The API server
compresses large answers, so their decoded size is unknown until every byte has been
counted, and by then the 200 is on its way to the browser.

The exact rule, for a limit of *L* bytes:

- **A response of up to *L* decoded bytes passes**, whether its length was known in
  advance or not.
- **Known in advance:** a response whose `Content-Length` is more than *L* gets a 502
  `ResponseTooLarge` before any of it is sent.
- **Counted as it streams:** when byte *L* + 1 arrives, it is not forwarded, and the
  response is [cut short](#cutting-a-response-short).
- **A `HEAD` response is never too large:** it has no body, and its `Content-Length`
  describes the `GET`.

The tests send *L* − 1, *L* and *L* + 1 bytes, both with a known length and gzip-encoded.

Other ways to keep the 502, and why not:

- **Buffer the response until it is complete or over the limit.** Then the status could
  still change. But memory becomes the limit times the requests in flight, 32 MiB a
  hundred times over is more than 3 GiB, and a bound meant to protect krm-foyer would
  become the easiest way to exhaust it.
- **Ask the API server not to compress.** Large lists would then cross the network
  several times larger, and a chunked response still has no length in advance.
- **Report the overflow in a trailer.** `fetch` does not expose trailers, so no browser
  code would see it.

Revisit when the held-back page of the [interruptions](design.md#interruptions) table
learns to show a response as escaped text. It needs a small buffer for that page anyway,
and a 502 for small bodies could share it.

## Streams

A stream on `/stream/v1` is krm-stream's: a snapshot of a resource, then its changes, for
as long as the page keeps it open ([design](design.md#streams-and-editing)). krm-foyer
counts streams apart from requests, and counts the watches they hold at the API server
apart again:

- **Streams have limits of their own,** per session and per replica. A page that keeps a
  few streams open should not lose its room for ordinary requests, and a request
  should not be refused because live views are open. Past a limit, a stream is a 429
  `TooManyStreams` interruption, and krm-stream's browser client tries again later.
- **Opening a stream is a request** for the request rate: one budget per session for
  `/k8s` and `/stream`, so a page that reconnects in a loop meets the rate bound. A
  stream that fails in a way that may pass closes, and krm-stream's browser client opens
  it again after a wait, so its retries are requests too, and meet the same bound.
- **The response duration, the session check and [the recheck](#the-recheck)** hold a stream
  as they hold every response: it is cut short at 30 minutes, and krm-stream's client opens it again with a
  fresh snapshot, with the same session; it is cut short within
  the session-check interval of its session ending; and it ends with `FORBIDDEN` once its
  user may no longer read it.
- **The response-byte bound does not apply.** It bounds one answer, and a stream is not
  one: it is many snapshots and changes over half an hour. The size of a snapshot is
  the size of a list, which the API server answers the same way through `/k8s`.
- **Upstream watches are counted, not bounded.** A per-user stream holds one watch at the
  API server, opened as its user; a [shared](watches.md) stream holds none of its own,
  and its scope's shared watch stays open only while some stream reads it. So there are
  never more upstream watches than streams, and the stream limits bound them. A bound of
  their own was planned for shared watches, and left out (2026-10-03) for that reason:
  it could only be reached by first reaching a stream limit. They are counted apart, by
  whose identity opened them (`krm_foyer_upstream_watches_open{identity}`), because with
  sharing the two counts differ: the reuse is their ratio.

- **Each write of a stream is bounded** (`-stream-write-timeout`, 10 seconds). A tab
  that stops reading ends its stream within that once the buffers between are full,
  rather than holding its slot until the response duration. It also keeps the recheck on
  time: krm-stream delivers and rechecks one at a time, so a
  blocked write would hold off the recheck that applies a revoked grant. A test
  stops reading, fills the buffers, revokes the grant and sees the stream end.
- **Sessions cost krm-foyer nothing to hold.** Each is in its own cookie, so there is
  no count to bound; what a session can do here is bounded per session above, and its
  cookie by size, at 3,800 bytes of value ([sessions](design.md#sessions)). Sealing one at
  login and opening one per request cost microseconds (`BenchmarkSealAndOpen` in
  `internal/session`); the rehearsal records the cookie's size with Dex's tokens.

- **The garbage collector knows the container's memory limit.** Go does not read it by itself,
  and lets the heap grow to about twice what is in use; near the limit, the kernel would kill
  krm-foyer, and end every stream, over memory that could have been freed. So krm-foyer sets Go's
  limit to nine tenths of the container's (cgroup v2) when it starts, and logs it. A
  `GOMEMLIMIT` that is already set is left alone; the chart has no value for one. It is no cap:
  if what is in use does not fit, krm-foyer slows down and can still be killed.

What is not bounded yet:

- A native watch through `/k8s` whose tab stops reading has no separate write timeout;
  its session or its user's access ending, or the response duration, still cuts it short.
- Snapshot size, per-stream object bookkeeping and shared-cache bytes have no foyer
  limit. `-max-response-bytes` applies only to `/k8s`; it does not protect `/stream`.
  A few large scopes can therefore exhaust memory below the stream-count limit.
- There is no rate limit on anonymous login/callback traffic. A login in progress is
  held by the browser, so starting many costs krm-foyer no memory and locks no one out,
  but each callback with a valid login costs a token request to the issuer. The API
  gate's per-session rate applies to `/k8s` and `/stream`, not `/auth`.

These are capacity/admission questions for the [next work](roadmap.md#order-of-work),
not guarantees established by the small-snapshot rehearsal.

## Measured: the rehearsal

The rehearsal ([rehearsal_test.go](../test/e2e/rehearsal_test.go)) is part of the e2e
suite and runs with every `task verify`. It restarts krm-foyer, signs in 200 identities
through Dex's login form, opens nine streams for each, 1800 on one replica, near the
2000 it allows by default, and changes one note they all watch. It restarts krm-foyer
with every stream open, and every identity opens its streams again with the session
cookie it had: no new login. Then every identity signs out. It fails unless every stream had the change within 10 seconds, every stream
was aborted within the session-check interval of its logout, and the streams, the
watches at the API server and the goroutines all went back to where they were. It
prints what it measured with its report.

Three runs on 2026-10-02, against the e2e fixture (k3s 1.36.4 in k3d, krm-stream 0.4.0,
one replica, the suite and the cluster on one devcontainer host):

| Measured | Result |
| --- | --- |
| Opening 1800 streams at once, until every snapshot was complete | 0.7 to 1.1 seconds |
| One change reaching all 1800, from `kubectl patch` starting | under 110 ms, the slowest; the spread from first to slowest under 50 ms |
| Logout to stream aborted, the slowest of 1800 | 4.1 to 4.5 seconds, within the 5-second check |
| Goroutines per open stream | 6 |
| Resident memory | 30 MiB idle, 34 MiB with 200 sessions, 235 to 267 MiB with 1800 streams: about 110 to 130 KiB per stream, for this workload |
| Watches at the API server | one per stream, 1800, all released at logout |

One run each on 2026-10-03, after shared watches came (krm-stream 0.6.0, otherwise the
same fixture), now that the rehearsal runs twice: streams of ConfigMaps, each a watch
of its user's own, and streams of shared notes, all on one watch:

| Measured | Per-user (ConfigMaps) | Shared (notes) |
| --- | --- | --- |
| Opening 1800 streams at once, until every snapshot was complete | 0.6 seconds | 2.2 seconds: a SelfSubjectReview for each stream, and the access checks, come first |
| One change reaching all 1800, the slowest | 84 ms | 47 ms |
| Logout to stream aborted, the slowest | 4.4 seconds | 1.6 seconds |
| Goroutines per open stream | 6 | 5 |
| Resident memory with 1800 streams | 326 MiB, about 164 KiB per stream | 220 MiB, about 103 KiB per stream |
| Watches at the API server | 1800 | 1 |
| Access checks while opening | none | 200 asked the API server (two SubjectAccessReviews each), 1600 reused |
| Access checks while held for 31 seconds | none | 200 asked, 12.9 reviews a second; 1600 reused |

One run each on 2026-10-05, after sessions moved into sealed cookies (krm-stream 0.7.0,
otherwise the same fixture):

| Measured | Per-user (ConfigMaps) | Shared (notes) |
| --- | --- | --- |
| The session cookie, name and value, with Dex's ID token | 1,589 bytes, of the 4,096 browsers keep | 1,589 bytes |
| Reopening all 1800 streams after a restart, with the cookies from before it | 0.7 seconds, no new login | 2.1 seconds, no new login |
| Opening 1800 streams at once | 0.6 seconds | 2.0 seconds |
| One change reaching all 1800, the slowest | 80 ms | 47 ms |
| Logout to stream aborted, the slowest | 4.6 seconds | 3.3 seconds |
| Resident memory with 200 sessions, before any stream | 40 MiB, 35 idle | 39 MiB, 35 idle |
| Resident memory with 1800 streams | 288 MiB, about 141 KiB per stream | 226 MiB, about 106 KiB per stream |

Opening a sealed cookie costs about 6 µs and 10 KB of allocation per request, and
sealing one at login about 9 µs (`go test -bench SealAndOpen ./internal/session/`, on
the same host), next to the milliseconds a request to the API server takes.

With sharing, the API server holds one watch instead of 1800, and is asked about each
identity once per recheck rather than about each stream: 12.9 reviews a second for 200
identities at the 30-second default, the rate krm-stream's own estimate gives. The
ConfigMap snapshot holds two objects (the namespace's `kube-root-ca.crt` beside the
one created), the note snapshot one, so the memory columns are not a like-for-like
comparison of the two paths.

Every stream watches the same scope: one small object. So the memory figures describe
that workload, not a stream in general. krm-stream keeps per-object bookkeeping for each
stream, and its list-then-watch fallback holds a whole snapshot while it lists, so
larger scopes, larger objects and frequent changes cost more, possibly much more.
Resident memory is measured in a fresh process, where it only grows over a run this
short; the garbage collector made smaller measurements too noisy to use. What the
rehearsal does not cover: representative scopes and objects, sustained change, native
watches through `/k8s`, many replicas, many scopes per shared resource, a slow or
distant API server, and the browser's side. A real cluster's
numbers belong next to these when someone measures them.

### Measured: what rechecking costs

One run each on 2026-12-24, when per-user streams came to be [checked again](#the-recheck)
(krm-stream 0.11.0, the same fixture and host). Every stream is held for 31 seconds, so each is
asked about once. The middle column is a one-off: every one of an identity's nine streams had
a label selector of its own, so no answer could be reused.

| Measured | Per-user, one question an identity | Per-user, nine questions an identity | Shared (notes) |
| --- | --- | --- | --- |
| Checks while opening 1800 streams | none | none | 200 asked, 1600 reused |
| Checks while held | 200 asked, 1600 reused | 1800 asked, none reused | 200 asked, 1600 reused |
| Reviews a second | 6.5 | 58.1 | 12.9 (two reviews a check) |
| One check, on average | 1.0 to 2.7 ms | 2.2 ms, all under 25 ms | 6.2 ms |
| krm-foyer's CPU meanwhile | 0.02 to 0.03 cores | 0.04 cores | 0.02 cores |
| The API server's CPU, before and during | 0.06 and 0.08 cores | 0.06 and 0.11 cores | not measured |
| Resident memory with 1800 streams | 306 to 308 MiB, about 151 KiB per stream | 361 MiB, about 182 KiB per stream | 252 MiB, about 119 KiB per stream |
| Goroutines per open stream | 7 | 7 | 5 |

So rechecking is on by default. The API server here authorizes with RBAC alone, in memory. With
a webhook authorizer, a review can be a call to that webhook: measure
`krm_foyer_access_check_duration_seconds` there. The estimate for a deployment is one review a
second for every 30 different questions open, up to three when several answers to one question
were opened at scattered times. A longer interval lowers it in proportion.

What this does not cover is native watches in such numbers: they are asked about in the same
way, from the gate rather than from krm-stream.

### Measured: a rollout and a lost pod

On 2027-01-02, with two pods, Valkey, and the cluster and the clients on one host (k3s in k3d, one node).

**90 rollouts under load, and nothing failed** (`task measure-rollouts`). Each is a `rollout restart`, which
replaces both pods as an upgrade does, and takes 22 to 24 seconds. Meanwhile people sign in, send requests
and have 100 streams open. Had a fault shown in one rollout of ten, 45 on a path would have found it with a
probability of 99%.

| | Through Envoy Gateway | Through the NodePort |
| --- | --- | --- |
| Rollouts, and those with a failure | 45, none | 45, none |
| Requests, all answered as at any other time | 442,672 | 443,189 |
| Logins, all of them finished and known afterwards | 16,192 | 16,180 |
| Sent again by the client, and then answered | 0 | 4 |
| Streams that opened again | 4500 | 4500 |
| Such a stream was not live for | 0.6 seconds (p99), 0.8 at most | 0.6 seconds (p99), 0.6 at most |

The four were sent on a used connection just as it closed. That can happen with any HTTP server, and a browser
sends such a request again by itself.

**A pod killed without warning, with 1800 streams over the two.** All were back on the other pod, with no new login, in
each of three runs:

| | Per-user (ConfigMaps) | Shared (notes) |
| --- | --- | --- |
| Streams on the pod that was killed | 890 to 908 | 918 to 927 |
| The last of them back after | 0.9, 3.0 and 3.1 seconds | 0.5, 0.6 and 3.0 seconds |
| One change after that, in all 1800 | within 70 ms | within 67 ms |
| The container that is left, at most | 338 to 373 of 512 MiB | 240 to 260 of 512 MiB |

In the three runs of 3 seconds, some 500 attempts were refused first, because the cluster still sent connections to the
pod that was gone.

**The rehearsal over two pods,** three runs, with the streams spread about evenly:

| | Per-user (ConfigMaps) | Shared (notes) |
| --- | --- | --- |
| Opening 1800 streams at once, until every snapshot was complete | 1.8 to 2.2 seconds | 2.1 to 2.3 seconds |
| One change reaching all 1800, the slowest | 52 to 59 ms | 45 to 49 ms |
| Logout at either pod to stream aborted, the slowest | 5.0 to 5.3 seconds | 5.0 to 5.2 seconds |
| Each pod's resident memory with every stream open | 187 to 205 MiB | 167 to 226 MiB |
| Watches at the API server | 1800 | 2, one for each pod |

Not covered: losing a node, and load balancers other than these two.

### Measured: a call about everybody

One run each on 2027-01-02, with the streams of 200 identities at one pod, and two pods in all. Everybody's
access is taken away, and [a call](live-access.md#a-call-to-check-now) about the whole cluster goes to the other
pod. Per-user streams are of ConfigMaps, each asked about with its user's own token. Shared ones are of
RoleBindings, at the default `-shared-watch-qps`.

| Streams | Half had ended after | All had ended after | Within 2 seconds |
| --- | --- | --- | --- |
| 400 per-user | 0.4 seconds | 0.8 seconds | 400 |
| 800 per-user | 0.8 seconds | 1.7 seconds | 800 |
| 1000 per-user | 1.0 seconds | 2.1 seconds | 969 |
| 1800 per-user | 1.9 seconds | 3.8 seconds | 959 |
| 200 shared, one for each person | 2.1 seconds | 6.0 seconds | 99 |
| 400 shared, two of the same for each | 2.1 seconds | 6.0 seconds | 197 |
| 1000 shared, five of the same for each | 2.1 seconds | 6.0 seconds | 495 |

So with shared streams it is the number of different questions that counts, and not the number of streams.

One person who was named in a second call, 0.2 seconds after the first, did not have to wait for the per-user
ones: 3 to 10 ms. The pod used 0.3 to 0.8 seconds of CPU for each row.

**Too many calls end nothing.** Calls about shared streams have only what the timer and the openings leave of
`-shared-watch-qps`, and at most half of it. Measured with a stand-in for the API server and the default settings (one run each,
2027-01-02), where the limit is 100 reviews a second and 1500 different questions:

| Shared streams, and calls about everybody | Reviews a second while held | Ended | Somebody who lost access and was named |
| --- | --- | --- | --- |
| 1200 people with one each, no calls | 80 | none | under 10 ms |
| The same, a call every second | 81 | none | 40 ms |
| The same, a call every 0.1 seconds | 85 | none | 10 ms |
| 1450 people with one each, a call every second | 98 | none | 30 ms |
| 200 people with nine each, a call every second | 50 | none | 50 ms |
| 500 people who all open one at the same moment, a call every 0.1 seconds | 66 | none | 1.5 seconds |

The last ones of those 500 had their stream after 8.1 seconds, with and without calls. With more people than the limit allows,
streams end without any call too: see [the load](watches.md#load-on-the-api-server).

## The token webhook

An API server that [asks about tokens](token-webhook.md) has bounds of its own, and none is a setting:

| Bound | | When it is reached |
| --- | --- | --- |
| One answer | 0.8 seconds, Valkey included | Denied, unless Valkey is down and the token was open less than 10 minutes ago |
| One question | 1 MiB | Denied |
| Questions to Valkey under way, per pod | 32, and apart from those of sessions | The rest wait, for as long as an answer may take |
| Tokens a pod remembers, for when Valkey is down | 20,000 | The others are asked about all the same, and denied when Valkey is down |
| Programs in a person's list | 20, and each is written at most once in 5 minutes | The one used longest ago goes. Signing out everywhere ends its token all the same |
| Names of tokens that Valkey keeps per person, of those that API servers asked about | 1000 | The one that was issued longest ago goes. Signing out everywhere ends it all the same, by its time. It does not if the issuer's clock is more than 5 seconds ahead |

**What it adds to a request,** by the API server's own clock
(`apiserver_authorization_webhook_duration_seconds`), in the e2e fixture with Valkey behind it and about 1000
requests a second: all of 1000 within 5 ms. The first use of a token is written down, which takes longer: 90 of
100 within 25 ms. That needs CPU: with a limit of a tenth of one, 78 of 100 were within 5 ms, and with a
Valkey that hangs every answer still came within a second. The chart sets no CPU limit.

## Left out: a bound on page size

A Kubernetes list takes `limit`, the most items to return in one page; the API server
then answers with a `continue` token for the next page. A bound on page size would refuse
a `limit` above some maximum. It was in the design and the roadmap until 2026-10-02.

It would not reliably bound what a list costs:

- **Only a `limit` the client sends can be checked.** A list without one returns every
  item, so a client that wants everything at once leaves `limit` out, and the bound
  never applies.
- **Adding a `limit` where there is none would break clients silently.** A client that
  sends no `limit` does not expect a `continue` token; given a partial list, it shows a
  partial list, and nobody finds out. Rewriting the request also breaks the rule that
  krm-foyer passes requests on as they came, or answers itself with an
  [interruption](design.md#interruptions).
- **What a large list costs krm-foyer and the browser is its bytes**, and the
  response-byte bound holds those, with or without `limit`.
- **The API server already charges for it.** Priority and Fairness estimates the work of
  a list from its `limit` and the number of objects, and charges it to the user.

Telling a list from a single object, so as to require a `limit` on lists, would mean
parsing resource paths the way the API server does: a second parser, which krm-foyer
avoids everywhere else.

Revisit when an adopter shows a list that the byte bound lets through and that hurts, or
when an [application scope](application-scope.md) brings resource-path parsing for
reasons of its own. Built then, it should refuse a `limit` above the maximum with a 400,
not a 429: waiting does not make the request smaller.

## Metrics

**Decision (2026-10-02): the Prometheus client, scraped.** krm-foyer records its metrics
with the Prometheus Go client and serves them on a listener of its own
(`-metrics-listen`, `:9090` by default, `/metrics` only). The metrics are never served on
the origin, where any page could read them. **Keeping the port to the monitoring system
is the deployment's job:** a NetworkPolicy that admits only the monitoring system to
it. The Helm chart ships one, which limits the port to `networkPolicy.metricsFrom` once
that names the monitoring system; left empty, anyone in the cluster may scrape. The e2e
fixture leaves it empty, and reaches the port as admin through the API server.

Each pod counts for itself. With several, scrape every one, as a ServiceMonitor does, which
scrapes a Service's endpoints. The Service's name alone answers from one pod at random.

The other candidate was the OpenTelemetry metrics API, exported through OpenTelemetry's
Prometheus exporter, as gitops-reverser does. It instruments the same way and scrapes the
same way. It was not chosen:

- **It is the Prometheus client plus a layer.** The exporter is built on the Prometheus
  client, so OpenTelemetry comes on top of it: 21 modules in the build, against 10 for
  the client alone, for the same scrape.
- **Its names are translated.** The exporter turns dots into underscores, appends unit
  suffixes and `_total`, and adds scope labels and a `target_info` series unless told
  not to. With the client, the name in the code is the name in the scrape, and in the
  alerts people build on it.
- **What it would buy is not needed.** Its one advantage is export to more than one
  backend, and a scrape already reaches them all: an OpenTelemetry Collector scrapes
  `/metrics` with its Prometheus receiver. Nobody has to run a collector for krm-foyer,
  and a collector that is down never touches a request.

What is left out on purpose:

- **No automatic HTTP instrumentation.** Middleware of that kind labels requests by
  route, and under `/k8s` the path names namespaces and objects: unbounded label values,
  and a record of what each user looks at, kept outside the audit log. krm-foyer's
  metrics use fixed label sets: bound, cause, interruption reason, identity
  class, access-check source and result, and which cookie. They never label a series with a user or scope. Details of a single request belong in its log line.
- **No tracing yet.** Tracing is where OpenTelemetry is the right choice, and it would
  come with its tracing SDK only, not its metrics. But the API server accepts a W3C
  `traceparent`, and forwarding the browser's would let a page write into the cluster's
  traces. That changes the request header allowlist, and needs a decision of its own.
- **Names, labels and buckets are an interface.** People build alerts on them, so a test
  reads `/metrics` and fails when one changes, and changing one is a breaking change in
  the changelog. Go runtime and process metrics (`go_goroutines` shows a leaked
  response) come with the client.

### What is measured

Names as scraped:

| Metric | Type | Labels | Meaning |
| --- | --- | --- | --- |
| `krm_foyer_bound_limit` | gauge | `bound` | The configured limit of each bound, in its own unit (below) |
| `krm_foyer_bound_usage_ratio` | histogram | `bound` | How much of its bound each request or response let through used, from 0 to 1 |
| `krm_foyer_bound_reached_total` | counter | `bound` | Requests refused, and responses cut short, because a bound was reached |
| `krm_foyer_requests_in_flight` | gauge | | Requests through `/k8s` open now, watches included |
| `krm_foyer_streams_open` | gauge | | Streams through `/stream` open now |
| `krm_foyer_upstream_watches_open` | gauge | `identity` | Watches open at the API server now: `user`, one per per-user stream, or `shared`, one per scope in use by [shared](watches.md) streams |
| `krm_foyer_shared_subscriptions_open` | gauge | | Streams reading from a shared watch now |
| `krm_foyer_shared_overflows_total` | counter | | Streams that fell behind their shared watch and got a fresh snapshot from its cache |
| `krm_foyer_access_checks_total` | counter | `identity`, `source`, `result` | Decisions whether a user may still read what they have open: asked as the `user`, or by the `shared` watch identity; from the `api_server` or the `cache`; and `allowed`, `denied` or `error` |
| `krm_foyer_access_check_duration_seconds` | histogram | `identity` | How long a decision that asked the API server took, with one review or two |
| `krm_foyer_recheck_calls_total` | counter | `result` | [Calls to check what is open now](live-access.md#a-call-to-check-now): `told` to the other pods, `not_told`, `alone` without Valkey, or `invalid`. Also 0 without that listener, as are the next two |
| `krm_foyer_recheck_messages_total` | counter | `result` | Messages about such calls from other pods: `taken`, or `refused` because no pod of this krm-foyer sent it, or it came again. Refused ones rise when pods do not have the same session keys |
| `krm_foyer_recheck_called_checks_total` | counter | `result` | Checks of an open answer because of a call: `allowed`, `denied` or `error` |
| `krm_foyer_recheck_listening` | gauge | | 1 while this pod hears of calls to other pods, 0 while it does not. Absent without Valkey |
| `krm_foyer_recheck_certificate_expiry_timestamp_seconds` | gauge | | When the certificate for calls expires, in seconds since 1970. Absent without that listener |
| `krm_foyer_subject_reviews_total` | counter | `result` | SelfSubjectReviews before a shared stream: `resolved`, `refused` or `error` |
| `krm_foyer_responses_cut_short_total` | counter | `cause` | Responses krm-foyer cut short, by why |
| `krm_foyer_session_store_questions_total` | counter | `result` | Times krm-foyer asked [Valkey](design.md#sessions-in-valkey) whether a session is open: `open`, `ended`, `failed` when there was no answer, or `busy` for a request or an open answer that did not get one in time while Valkey was up: too many others were asked first, or the answers kept coming too late, which `failed` counts as well |
| `krm_foyer_session_store_question_duration_seconds` | histogram | | How long such a question took. Every request with a session waits for one |
| `krm_foyer_session_store_reachable` | gauge | | 1 when Valkey answered last, 0 when it did not. Absent without Valkey |
| `krm_foyer_session_store_writable` | gauge | | 1 when Valkey takes writes, 0 from a write that it did not take until it takes them again. Absent without Valkey |
| `krm_foyer_logouts_waiting` | gauge | | Logouts that Valkey could not be told of yet: until then, other pods accept a copy of those cookies. Absent without Valkey |
| `krm_foyer_logouts_lost_total` | counter | | Logouts that still waited when krm-foyer stopped. It rises in a pod's last moment, so a scrape can miss it; the log has the number too |
| `krm_foyer_token_webhook_answers_total` | counter | `result` | Answers to an API server that [asked about a token](token-webhook.md). "No opinion": `no_token`, `open`, or `presumed` while Valkey is down. "Denied": `ended`, `unaccounted` (from before the record of tokens, or too old), `unknown` (Valkey cannot say) or `invalid` (the question cannot be read) |
| `krm_foyer_token_webhook_answer_duration_seconds` | histogram | | How long such an answer took. Every request to the API server with a person's token waits for one |
| `krm_foyer_token_webhook_certificate_expiry_timestamp_seconds` | gauge | | When the certificate of the webhook expires, in seconds since 1970. Absent without the webhook |
| `krm_foyer_interruptions_total` | counter | `reason` | Answers krm-foyer gave instead of the API server's, by the reason in the `Krm-Foyer-Interruption` header |
| `krm_foyer_unknown_key_cookies_total` | counter | `cookie` | Cookies that name a key this krm-foyer does not have: a `session`, or a `login` in progress |
| `krm_foyer_tls_certificate_expiry_timestamp_seconds` | gauge | | When the certificate being served expires, in seconds since 1970; absent when krm-foyer serves plain HTTP. See [a renewed certificate](ingress.md#a-renewed-certificate) |

The `bound` label, and when usage is measured:

| `bound` | Limit, in | Usage is measured | as |
| --- | --- | --- | --- |
| `session_request_rate` | requests a second | (limit only: the rate the burst refills at) | |
| `session_request_burst` | requests | at every request let through | the share of the session's burst spent, this request included |
| `session_concurrent_requests` | requests | at every request let through, as it starts | the session's requests in flight, this one included, over the limit |
| `concurrent_requests` | requests | at every request let through, as it starts | the replica's requests in flight, this one included, over the limit |
| `session_streams` | streams | at every stream let through, as it opens | the session's streams open, this one included, over the limit |
| `streams` | streams | at every stream let through, as it opens | the replica's streams open, this one included, over the limit |
| `response_duration` | seconds | when a response ends | how long it was open, over the limit |
| `response_bytes` | bytes | when a response ends | its decoded bytes, over the limit |

A refusal for the request rate is counted under `session_request_burst`: a request is
refused when the session's burst is spent, and the burst refills at the rate.

The `cause` label of `krm_foyer_responses_cut_short_total` is `response_duration`,
`response_bytes`, `session_ended`, `session_unknown` (Valkey gave no answer about the
session for too long), `access_ended` (the API server said no) or
`access_unknown` (it gave no answer), the rows of
[cutting a response short](#cutting-a-response-short) that are krm-foyer's doing. The
first two are also counted in `krm_foyer_bound_reached_total`; this counter puts them
next to the causes that are not bounds. A stream that ends at a recheck is not cut short:
it ends with an event, and is counted in `krm_foyer_access_checks_total` alone.

`krm_foyer_unknown_key_cookies_total` is there to notice pods that have different [session
keys](design.md#rotating-the-session-keys). Such a cookie does not open, so its user gets a
401 or has to start the login again. A session cookie is counted once for each request that uses
it. A login cookie is counted at the callback, and each one the browser still has when it starts
another login. Anyone can send such cookies, many in one request, since nothing vouches for the key
a cookie names, so a burst means nothing.
A steady rate during a rollout does: pods do not have the same keys, or a key was removed
before what it sealed had ended.

The usage ratio is the point of these metrics. It shows how close real traffic comes to
each bound, in one unit for all of them, and it stays meaningful when a limit changes.
Multiply by `krm_foyer_bound_limit` for absolute numbers. The buckets are 0.1, 0.25, 0.5,
0.75, 0.9 and 1.

A value of 1 means the whole bound was used, not that anything was refused: the last
concurrency slot taken, the last of the burst spent, or a response cut short at its
limit. Refusals are not observed in the ratio at all. Only
`krm_foyer_bound_reached_total` says that a bound refused a request or cut a response
short.

### Reading them

Which bounds were reached today, and how often:

```promql
sum by (bound) (increase(krm_foyer_bound_reached_total[1d]))
```

The 99th percentile, over every request let through, of how much of its session's
concurrency limit was in use when it started. It describes requests, not sessions: it
does not single out the busiest session, or give any session's peak.

```promql
histogram_quantile(0.99,
  sum by (le) (rate(krm_foyer_bound_usage_ratio_bucket{bound="session_concurrent_requests"}[1d])))
```

The share of responses that used more than 90% of the byte bound:

```promql
1 - sum(rate(krm_foyer_bound_usage_ratio_bucket{bound="response_bytes", le="0.9"}[1d]))
  / sum(rate(krm_foyer_bound_usage_ratio_count{bound="response_bytes"}[1d]))
```

Why krm-foyer cuts responses short:

```promql
sum by (cause) (rate(krm_foyer_responses_cut_short_total[1h]))
```

Cookies of a key that a pod does not have, by pod (`instance` is Prometheus' own label):

```promql
sum by (instance, cookie) (rate(krm_foyer_unknown_key_cookies_total[5m]))
```

Rules of thumb for tuning:

- **Raise a limit when real users reach it.** Look at the bound's refusals together with
  its top bucket: a busy 0.9 to 1 bucket with refusals means the limit is in the way of
  ordinary use.
- **Lower a limit when the 99th percentile stays far below it** for weeks: the room
  above it serves only runaway pages.
- **Expect `session_ended` at logout and at expiry**, one for each response the tab had
  open. Absolute and token expiry, logout and a new login in the same browser can all
  end a session's responses. One session can own many responses, so compare against
  open-response counts rather than expecting one cut per logout.
- **With Valkey, alert on `krm_foyer_session_store_reachable == 0`** for a minute: nobody can sign
  in, and after 10 minutes everybody is refused. Alert on `krm_foyer_session_store_writable == 0`: nobody
  can sign in, though everybody else goes on. Alert on `krm_foyer_logouts_waiting > 0` too, and do
  not replace the pods while it is: what waits in a pod that stops is lost. None of them names a
  session or a person.
- **With the token webhook, alert on a steady `unknown` or `invalid`** in
  `krm_foyer_token_webhook_answers_total`: people are refused at the API server, and not for what they did.
  Alert on the certificate's expiry too.

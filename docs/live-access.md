# Access that ends when it should, and sessions that last

A page stays open for hours. In that time a person can lose access to a namespace, leave
a team at the issuer, or simply outlive their token. This document designs what krm-foyer
does about each while the page is open.

**Status (2026-12-24): part 1 is built.** How it behaves, and what it costs, is in
[bounds](bounds.md#the-recheck); this document keeps why. A program that changes access can have it
checked [at once](#a-call-to-check-now). **Part 2, refresh, waits and is not
built:** it is designed here so that it can be picked up later, and part 1 does not need it.

## What changes

| Someone… | An open answer ended before | With this design |
| --- | --- | --- |
| loses access in the cluster (RBAC) | Shared stream: within 60 seconds. Per-user stream, native watch or followed log: after up to 30 minutes | **All of them: within 60 seconds** |
| is disabled, or loses a group, at the issuer | When the session ends: 8 hours, or the token's expiry | **Within one token lifetime**, with refresh on, plus what the issuer itself takes |
| keeps a page open past the token's expiry | It ends, and they sign in again | **They stay signed in** until the session's fixed end, with refresh on |
| signs out | Within 10 seconds | The same, and no late refresh can sign them in again |

New requests need no design: the API server checks each one already.

The two halves need each other. Refresh allows long sessions, which are only acceptable if
access is checked again during them. The check sees changes in the cluster, and only a new
token shows changes at the issuer.

## Part 1: every open answer is checked again

**Built (2026-12-24).** Kubernetes checks a watch when it starts and never again. So krm-foyer asks again: while an
answer is open, every 30 seconds, **may this user still read this?** It asks the API server,
with a SelfSubjectAccessReview sent with the user's own token. A no ends the answer.

This is not an access rule of krm-foyer's. It is the API server's own answer, asked more
than once.

### One rule for all of them

| Open answer | Asked about | A no gives the page |
| --- | --- | --- |
| Per-user stream | `list` or `watch` on its scope | `FORBIDDEN`, terminal |
| Native watch or a slow list through the API path | `list` or `watch` on its path | The response is cut short; a retry gets Kubernetes' own 403 |
| Followed log, or another `GET` of one object | `get` on the object or its subresource | The same |
| Shared stream | `list` and `watch`, by SubjectAccessReview, as today | `FORBIDDEN`, terminal |

Discovery and writes are not asked about: discovery holds no objects, and a write has
already happened.

**`list` or `watch`, not both.** krm-foyer does [not try to recognise a
watch](bounds.md#native-watches): a request can spell one in many ways, and reading them all
would take a second parser that has to agree with the API server's. It does not need to know.
Someone who may still `list` a resource can read everything a watch of it would tell them, so
the answer ends when neither is allowed. A shared stream keeps asking for both, since its
watch is opened by another identity.

**Why not a setting that refuses native watches?** That would be the second set of access
rules this project avoids. Once an open watch is checked like a stream, it is no longer a
way around the check, and there is nothing left to refuse.

### What it asks exactly

- The resource, namespace, name and subresource come from the path that
  [was checked and forwarded](design.md#access), so there is still one parse of it.
- A field selector that requires one `metadata.name` counts as the name, as it does for the
  API server. Otherwise a user whose role names that one object would be cut off. The
  selectors are sent along too, for authorizers that use them.
- The first question comes after one interval. Before that, the API server has just decided
  the request itself.
- **A review that fails is never an allow.** The answer ends as one that may be tried again,
  and the API server decides on the retry.

### Settings

One pair for every open answer, shared streams included. It replaced
`-shared-watch-recheck-interval` and `-shared-watch-decision-ttl`, which was a breaking change.

| Flag | Chart value | Default |
| --- | --- | --- |
| `-recheck-interval` | `recheck.interval` | `30s` |
| `-recheck-decision-ttl` | `recheck.decisionTTL` | `10s` |

The bound is the interval, plus the reuse of an answer, plus a check of at most 10 seconds,
plus for a stream one write of at most 10 seconds: 60 seconds in all, as for
[shared streams](watches.md#revocation) today.

It is on by default. `-recheck-interval=0` turns it off. With shared watches krm-foyer refuses
to start with it, because nothing else would check their users, and a setting that was quietly
ignored for some streams would be worse than an error. The user
must be allowed to create SelfSubjectAccessReviews, which Kubernetes grants every signed-in
user through `system:basic-user`. In a cluster that withdrew that grant, open answers would
end at their first check, so krm-foyer logs that cause by name.

### Load

An answer is reused for exactly the same question: cluster, token and what is asked about,
selectors included, since an authorizer may decide by them. Ten tabs on one list cost one
review per interval. They are sent as the users, so the API server's Priority and Fairness
counts them per user.

The estimate was about 7 reviews a second for 200 users with one scope each, and about 60 with
nine. The rehearsal [measured](bounds.md#measured-what-rechecking-costs) 6.5 and 58, at 1 to 3
ms each and about 0.05 of an API server core at most, so the defaults stayed.

## A call to check now

Everything open is checked every 30 seconds, so lost access ends it within a minute. A program that
**changes** access knows of it at once: an operator that removes somebody from a workspace, for example.
It can call krm-foyer, and then what is open is checked at that moment, at every pod. What somebody may no
longer read ends **within two seconds**.

It is off until you [turn it on](#turning-it-on).

```mermaid
sequenceDiagram
    participant O as Your operator
    participant A as krm-foyer, one pod
    participant V as Valkey
    participant B as krm-foyer, every other pod
    participant K as API server
    O->>K: removes alice's RoleBinding
    O->>A: POST /check {"user": "oidc:alice@example.com"}
    A->>V: a sealed message
    A-->>O: 200: this pod is checking, the others are told
    V->>B: the message
    par each pod, for each answer alice has open there
        A->>K: may I still read this? (with alice's token)
        B->>K: may I still read this? (with alice's token)
    end
    K-->>B: no
    Note over B: her stream ends with FORBIDDEN
```

**A call decides nothing.** It has the same question asked sooner, with the token of the person whose answer
is open, and the API server decides. So a wrong call, or one too many, ends nothing that may stay open, as long as the
API server answers. And the caller does not hear who has what open, or whether anybody has.

**Do not call about everybody while the API server is in trouble.** Nobody's access is taken for granted: if the
API server cannot say (an error, a 429, or nothing within 10 seconds), the open answer ends, as at a turn of the timer. But
the timer spreads that over its interval, and a call has it happen within seconds to everybody that it is about. A
stream ends with `UPSTREAM_UNAVAILABLE` then, so a page can open it again.

**Call after the change, not before it.** And keep the timer: it finds what nobody calls about, such as a
change by hand.

### The call

```bash
curl --cert operator.crt --key operator.key --cacert ca.crt \
  https://krm-foyer-recheck.krm-foyer.svc/check -d '{"user": "oidc:alice@example.com"}'
```

| Field | Is | Left out |
| --- | --- | --- |
| `user` | The username **in Kubernetes**, exactly: with the prefix your API server puts before it, and with every capital. [`/auth/whoami`](design.md#whoami) shows a person their own | Everybody |
| `cluster` | The name of the cluster in krm-foyer's path, as the pages use it, where krm-foyer serves [several](clusters.md). With kcp, a workspace can have two names: call with the one your pages use, or once with each | Not allowed there. With one cluster it has to be left out |

**Leave out `user` when you do not know who it is about.** That is right for a change to a group, a Role or
a whole workspace: krm-foyer knows nobody's groups. Then everything open at that cluster is checked. It costs
the API server more, and nobody loses anything by it.

A `user` that nobody has is no error: krm-foyer would otherwise tell who is there. So try your names once,
with somebody's page open.

| Answer | Means | Do |
| --- | --- | --- |
| `200` `{"thisPod": "checking", "otherPods": "told"}` | Valkey has passed it on to every pod that listens. A pod that does not listen at that moment checks everything as soon as it does again | Nothing, as long as the [clocks of the pods](#several-pods) are right |
| `200` `{"thisPod": "checking", "otherPods": "none"}` | There is no Valkey, and so there should be one pod | Nothing |
| `503` `{"thisPod": "checking", "otherPods": "not told"}` | This pod does its part. Nobody knows whether the others have heard | Call again, a few times. The timer finds it in the end |
| `400`, `404`, `405` `{"error": "…"}` | Nothing is checked | Repair the call |

"Checking" is not "checked": the answer does not wait for the API server. It comes within 3 seconds, also when
Valkey is down.

### Turning it on

With the [chart](../charts/krm-foyer/README.md#calls-to-check-what-is-open):

1. Make **a CA for the callers alone**. Whoever has a certificate of it may call. The chart and krm-foyer refuse the CA
   of the [token webhook](token-webhook.md): an API server has no business here, and your operator none there.
2. Give krm-foyer a serving certificate for `krm-foyer-recheck.<namespace>.svc`. That is the Service's name for a release
   `krm-foyer`; for a release `demo` it is `demo-krm-foyer-recheck`.
3. With Valkey, give krm-foyer's user there [one channel more](session-store.md#calls-to-check-what-is-open).
   Until it has that, the log says so, and a call gets the 503.
4. Set `recheck.calls`.

| Flag | |
| --- | --- |
| `-recheck-listen` | The address, apart from the one browsers use. Empty: off |
| `-recheck-tls-cert-file`, `-recheck-tls-key-file` | The certificate it serves with |
| `-recheck-client-ca-file` | The CA of the callers' certificates |

It needs [the recheck](bounds.md#the-recheck) itself, so krm-foyer refuses it together with `-recheck-interval=0`.

It costs one small question at the API server for each answer that is open for longer than a second: whose is it?
(A SelfSubjectReview with the user's own token, reused for 30 seconds.) While that is not known, every call at its
cluster is taken to be about it.

### What holds the two seconds

- **Each answer is checked at once, and again a second later.** An API server decides from a copy of the
  grants that runs a moment behind, and there can be several API servers. The second check is for one that had not
  heard of the change when the first one came.
- **Nothing old counts.** These checks reuse no answer from before the call. If a question is already under way, the
  call has it asked once more. An answer that is being opened when the call comes is checked too, and is
  a 403 if none of it was sent yet. A [shared stream](watches.md) that is opened after the call can still be let in by a reused
  answer from before it. Then it is checked because of the call as well, and ends within the same time.
- **A pod checks at most 500 open answers a second because of calls,** so that one call about everybody does not become a flood. Who
  is named goes first, then whoever has not been checked. So:

| A call about | Is done within two seconds, at each pod, for |
| --- | --- |
| One person | All they can have open. For [shared streams](watches.md), as long as `-shared-watch-qps` has room, see below |
| Everybody at a cluster | About 950. With 1800, half had ended after 1.9 seconds and the last after 3.8 |
| The same, with [shared streams](watches.md) | About 100 different questions: a person's streams of the same objects are one. Each is two reviews by the shared identity, and calls take at most half of its `-shared-watch-qps`, and less when the timer needs more than the other half. With 200 questions, the last stream ended after 6 seconds |

  [Measured](bounds.md#measured-a-call-about-everybody) on one machine, next to the API server.
- **A call takes no turn from anybody else.** All shared streams are asked about by one identity, and a stream
  whose question waits too long ends. So calls only have what the timer and the openings leave of
  `-shared-watch-qps`. Who is named goes first there too. If nothing is left, the checks of a call wait, and the
  timer is what ends lost access: within 60 seconds, as without a call. By default that is so from about 1500 different questions
  open at a pod, or for a moment when more than 50 people open their streams at once.
  [The load](watches.md#load-on-the-api-server) says how much you need.
- **Calls come together.** However many calls come about the same answer, it is checked once a second at most.
- **Your API server's own memory counts.** An [authorization webhook's](bounds.md#the-recheck) answers are
  kept by the API server, 5 minutes unless you set it, and a call does not change that.

### Several pods

The pods tell each other through a channel in [Valkey](session-store.md), which carries nothing else.

- **A message is sealed**, with a key that only the pods of this krm-foyer have. Somebody who can write to Valkey
  cannot make one, and cannot use one of another krm-foyer there. One that was sent before is not taken again. And
  whoever reads along sees no name.
- **A message can be lost, and that is made up for.** Valkey forgets what it has passed on. So a pod that
  did not listen for a while checks everything it has open when it listens again. A connection
  that has gone silent is noticed within 4 seconds.
- **The clocks of two pods may be up to a minute apart.** If it is more, each refuses what the other passes on,
  because it cannot tell it from an old message. The caller still reads `told`: Valkey does not know that. Then
  `krm_foyer_recheck_messages_total{result="refused"}` rises, and the log of the pod that refuses has
  `a message about what to check was refused`, with the clocks as the reason. Pods with other
  [session keys](design.md#rotating-the-session-keys) refuse each other in the same way.
- **Without Valkey it works too,** for the one pod that krm-foyer should then be.

[What is measured](bounds.md#what-is-measured): the calls, the checks they led to, and whether each pod listens, never a name.

## Part 2: refresh

**Not now (2026-12-24).** Nothing in part 1 or in several clusters depends on it.

A session ends with its ID token today. With refresh, the token can be short and the session
long: krm-foyer gets a new ID token from the issuer while the page is open, and the issuer
gets to say no each time.

**It is on when `oidc.scopes` has `offline_access`**, which krm-foyer refuses today:

```yaml
oidc:
  scopes: [openid, email, profile, offline_access]
bounds:
  sessionAbsoluteTimeout: 168h   # the session's fixed end; 8h when left out
```

An issuer that gives no refresh token leaves the session as it is today.

### Still no session store

The session itself is only in the browser, and refresh does not change that: what
[Valkey](design.md#sessions-in-valkey) holds is whether it is still open. There are two
new cookies, both `Secure` and `HttpOnly`:

| Cookie | Holds | Sent to |
| --- | --- | --- |
| `__Host-krm-foyer-session` (exists) | The ID token, as today, and now also when that token expires | Every request to the origin |
| `__Secure-krm-foyer-refresh` | The refresh token and the session's ID, sealed with a key of its own | `/auth/refresh` alone |
| `__Host-krm-foyer-ended` | A hash of the IDs of the last few sessions this browser ended | Every request to the origin |

- **A cookie of its own for the refresh token** keeps it off every other request, so no
  ingress or domain backend sees it. It also leaves the ID token the room it has now. Each
  cookie that does not fit is refused at login, as today.
- **The session cookie gets a new format,** so everyone signs in once after the upgrade.
- **`__Secure-`, because `__Host-` would send it everywhere.** Another host of the same domain
  could therefore plant one. It is sealed, and krm-foyer accepts it only beside the session
  it names, so a planted one can only make a refresh fail.

### One route

**`POST /auth/refresh`** needs CSRF proof like any change. It exchanges the refresh token,
checks the new ID token as at login, requires the same issuer and subject, and sets both
cookies. The session's ID, CSRF token and fixed end stay the same. No other route renews a
cookie.

| Situation | Answer |
| --- | --- |
| The token still has more than half its life | `200`, and the issuer is not asked, so a looping page cannot flood it |
| Refreshed | `200` with the new expiry |
| The issuer refuses | `401`. The session ends: cookies cleared, open answers cut short |
| The issuer cannot be reached, or fails | `503`. The session goes on until its token expires |
| `/k8s`, `/stream` or a check with an expired token in a session that has not ended | `401` with reason `TokenExpired` |

### The races

- **Sign-out wins.** A refresh still under way when the user signs out would set the cookie
  again. The *ended* cookie stops that: sign-out writes the session's hash into it, and
  krm-foyer refuses a session named there, whatever order the answers arrive in. It needs no
  store and works after a restart. A new login does the same to the session it replaces. It
  protects this browser; a stolen copy of a cookie still works until its end, unless
  [Valkey](design.md#sessions-in-valkey) has the sessions.
- **Two tabs at once.** Many issuers accept a refresh token once. The helper lets one tab at a
  time refresh, with the browser's Web Locks. krm-foyer also joins refreshes of one session
  that arrive together, and gives a late one the same answer for a minute. That minute is in
  memory only.
- **A lost answer.** If the browser never receives the new cookies, the old refresh token may
  be spent. The user then signs in again when the current token ends.
- **Open answers are not moved to a new token.** They end when the token they were opened with
  expires, and the page reopens them with the new one. A watch never changes who it is for.

### In the page

```js
import { keepSession, k8s } from '/_foyer/foyer.js';

keepSession();   // refreshes in time, for as long as this page is open
```

- `keepSession()` refreshes before the token ends, and when a laptop wakes up.
- `k8s()` refreshes once on `TokenExpired` and sends the request again. That is safe for a
  write too, because krm-foyer refused it before Kubernetes saw it.
- A stream that ends with `UNAUTHENTICATED` is terminal for krm-stream. The page refreshes and
  opens it again; the hello example shows how.
- A page load with an expired token goes to the login, as today. The issuer often answers
  that without asking the user anything.

### What a domain backend sees

`expiresAt` in [`Krm-Foyer-Identity`](auth-check.md#identity-for-a-domain-backend) is when the
identity stops being valid: the token's expiry or the session's end, whichever is first. A
backend with long responses of its own ends them then, and the browser's next request is
checked with the new token.

### Dex: one refresh token per person

**Dex keeps one refresh token per user, connector and client.** A new login
[deletes the previous one](https://github.com/dexidp/dex/blob/46fd7efec8a5c8edc4a50be1806f4c509772a817/server/tokens/refresh_store.go#L88).
So a person who signs in on a laptop and then on a phone is signed out on the laptop at its
next refresh, and the other way round. Tabs of one browser share a session and are fine.

krm-foyer cannot repair that, and cannot tell it from a disabled account. So for Dex:

- Decide per deployment. Where people use several devices, leave refresh off and use a longer
  ID token with a matching `sessionAbsoluteTimeout`. Part 1 still ends lost cluster access
  within a minute; only changes at the issuer wait for the token.
- An e2e spec with two browsers records the behaviour, so a Dex that changes it is noticed.
- Ask Dex for a refresh token per login. That is the real fix.

Also set Dex's `expiry.refreshTokens`: `reuseInterval` above zero helps with a lost answer, and
`validIfNotUsedFor` is how long a closed laptop may sleep.

## Proving it

Each with tests that try to get past it, and a build that skips the check must fail them:

- A RoleBinding is removed while a per-user stream, a native watch in every spelling
  [bounds.md](bounds.md#native-watches) lists, and a followed log are open. Each ends within
  the bound, with the audit log as witness.
- A user whose role names one object keeps a watch of that object past several checks.
- A user without access never keeps an answer because a review failed, timed out or was
  refused.
- Two users, and two clusters, never share a review's answer.
- A refresh answer delivered after a sign-out leaves the browser signed out, also after a
  restart. So does one delivered after a new login.
- A refresh with another session's cookie, another subject's token, no CSRF proof or a
  repeated cookie is refused, and nothing is sent to the issuer where that can be known first.
- The refresh token never appears in a request to anything but `/auth/refresh`, a log, a page
  or an answer. The token scan covers it.
- A user is removed at Dex, and the time until their refresh is refused is measured and
  written down.

## Left out

- **More than one replica.** This design adds nothing that stands in its way: the only new
  state in the process is that minute. What is still needed is in the
  [roadmap](roadmap.md#order-of-work).

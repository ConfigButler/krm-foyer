# Access that ends when it should, and sessions that last

A page stays open for hours. In that time a person can lose access to a namespace, leave
a team at the issuer, or simply outlive their token. This document designs what krm-foyer
does about each while the page is open.

**Status (2026-12-24): part 1 is built.** How it behaves, and what it costs, is in
[bounds](bounds.md#the-recheck); this document keeps why. **Part 2, refresh, waits and is not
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

- **A signal to check now**, from a program that knows access changed. It needs a second
  listener with callers to authenticate. **Build it when** someone finds a minute too slow.
- **More than one replica.** This design adds nothing that stands in its way: the only new
  state in the process is that minute. What is still needed is in the
  [roadmap](roadmap.md#order-of-work).

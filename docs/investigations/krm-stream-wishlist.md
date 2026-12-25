# krm-stream wishlist from krm-foyer

Things krm-foyer does today that krm-stream could do better, one bug among them. They came up
while krm-foyer moved to krm-stream 0.11, learned to check open answers again and to serve
several clusters, and got a second example application.

Checked on 2026-12-25 against krm-stream 0.11.0 (`b653c16`), by reading the source, and for asks
14 and 15 by running it. The numbers go on from the
[first](krm-stream-feedback.md) and [shared-watch](krm-stream-shared-watches.md) feedback, whose
asks 1 to 13 are all answered. The API shapes below are suggestions, to make each ask concrete.

| # | Ask | Kind | Priority | What krm-foyer does meanwhile |
| --- | --- | --- | --- | --- |
| [14](#ask-14-a-review-that-failed-is-not-a-denial) | Do not take a review that could not be evaluated for a denial | Bug | High | Has the bug, on shared streams |
| [15](#ask-15-let-a-draft-survive-a-page-load) | Let a draft survive a page load | Browser | High | Loses unsaved edits when a session ends |
| [16](#ask-16-an-authorizer-for-per-user-streams) | An authorizer for per-user streams | Go | Medium | Has its own |
| [17](#ask-17-let-an-authorizer-know-why-it-is-asked) | Let an authorizer know why it is asked | Go | Medium | Tracks whether a watch is open |
| [18](#ask-18-observe-upstream-watches-and-access-decisions) | Observe upstream watches and access decisions | Go | Medium | Wraps `Backend` and `Watcher`, and keeps its own decision cache |
| [19](#ask-19-targets-that-cannot-be-listed) | Allow targets by a rule instead of a list | Go | Medium | Parses the scope first, and builds a policy per request |
| [20](#ask-20-say-who-refused) | Say who refused, in `Diagnostic` | Go | Low | Infers it from the code and the error's type |
| [21](#ask-21-a-field-selector-in-the-native-url) | A field selector in `nativeCollectionURL` | Browser | Low | Builds that URL by hand |
| [22](#ask-22-small-things) | Three small things: the name rule, a cancelled stream, the shared identity's request budget | Both | Low | Copies or works around each |

Asks 14 and 18 together would let krm-foyer drop its decision cache for shared streams and use
`CachedAuthorizer`, and 16 and 17 most of its own authorizer for per-user streams.

## Ask 14: a review that failed is not a denial

**The problem.** When the API server's authorizer fails, for example because an authorization
webhook timed out, a SubjectAccessReview still comes back as a 201. Its status says
`allowed: false`, not `denied`, and has an `evaluationError`. `review` in `gateway/kube/authz.go`
uses the error as the reason, and returns "not allowed". With a clientset that answers
`evaluationError: "webhook timed out"`, two checks by one `CachedAuthorizer` give:

```text
FORBIDDEN, terminal: Kubernetes refused "list" on configmaps for alice: webhook timed out   (reviews sent: 1)
FORBIDDEN, terminal: Kubernetes refused "list" on configmaps for alice: webhook timed out   (reviews sent: 1)
```

Three things are wrong with that:

- **A short outage of a webhook ends every stream it is asked about, for good.** The error is
  terminal, so the browser does not come back. The API server would answer the same request
  with a 500, which krm-stream maps to a retryable `UPSTREAM_UNAVAILABLE`.
- **`CachedAuthorizer` keeps it as a decision** and hands it to every other stream that asks the
  same question within the TTL, though it promises that a failed review is never reused.
- **The text of the evaluation error goes to the browser.** The authorizer wrote it, and it can
  name internal addresses.

**What we suggest.** Not allowed, not denied and with an evaluation error is a failure: return
it as an error that becomes `UPSTREAM_UNAVAILABLE`, not terminal, with the text in `Cause`
only. An explicit `denied` stays a denial whatever else is set, and `allowed` with an evaluation
error stays an allow, as in the API server. It still fails closed: the stream ends either way.

**Meanwhile.** krm-foyer does this for the reviews it sends itself
([`internal/recheck`](https://github.com/ConfigButler/krm-foyer/blob/main/internal/recheck/recheck.go)).
Its shared streams use `SubjectAccessReviewAuthorizer`, and have the problem.

## Ask 15: let a draft survive a page load

**The problem.** A session behind a BFF ends when its token does, and signing in again is a
trip to the issuer and back: a page load. `LiveResourceStore` holds the drafts in memory and
has no way to give them out or take them back, so everything not saved is gone. A page can
read `draft(id)` and put it back with `setValue`, but that loses the one thing the store is
for. The new store's server copy is the version of *now*, so a change someone made during the
sign-in is no longer a conflict: the restored text silently replaces it, with a
`resourceVersion` that Kubernetes accepts. (Tried: an edit made on version 1, with version 2
changed by someone else, is one conflict in the store that was kept, and none in a new one.)

**What we suggest.** Two methods:

- `exportDrafts()` returns, for each dirty object, its uid, the server copy the draft was last
  merged with, the draft, and the conflicts nobody has resolved yet, as plain JSON. The conflicts
  have to go along: by the time one is shown, the server copy already holds the other
  person's value, so a merge from that copy would find nothing wrong.
- `restoreDrafts(saved)` is called after the first `synced`. It merges each draft three ways,
  with the base it was exported with, against the object as it is now. Where both changed, the
  usual conflict appears, and an exported conflict is still one. It reports the drafts it could not place, because the object is gone
  or was made again.

Both should cover editable regions only, and leave out Secret values: what is exported will be
put in `sessionStorage`. Whose draft it is remains the host's to check.

**Meanwhile.** krm-foyer's hello example loses unsaved edits when a session ends. A form for a
*new* object has no base, and an application can keep that by itself.

## Ask 16: an authorizer for per-user streams

**The problem.** With `ReauthorizationInterval`, a per-user stream can be checked again while it
is open, and Kubernetes does not do that by itself: it authorizes a watch when it starts. The
only authorizer krm-stream has sends SubjectAccessReviews, which need a service account that
may ask about others. A host with only the user's own credential, as krm-foyer deliberately is
for these streams, has to write one.

**What we suggest.** `kube.SelfSubjectAccessReviewAuthorizer`, which takes a function from
`Principal` to a client for that user, and asks with SelfSubjectAccessReviews. Everyone signed
in may send those (`system:basic-user`). What we learned from writing it:

- Send the label selector and, for a scope with a name, the `metadata.name` field selector.
  Kubernetes gives both to authorizers that use them, so a review without them can be refused
  where the watch was allowed.
- A 401 for the review means that the credential ended: `UNAUTHENTICATED`, not `FORBIDDEN`.
- A 403 for the *review itself* means that the cluster took `system:basic-user` away. That is a
  misconfiguration, and worth a diagnostic that says so.
- Key any reuse of decisions on the credential, not the username. A new token can have
  other groups.

## Ask 17: let an authorizer know why it is asked

**The problem.** `Authorize` runs when a stream opens, at every new snapshot, on every tick, and
on `Rechecks.Request`. For a shared stream each of these matters. For a per-user stream the
first two do not: the next thing the gateway does is open the watch as the user, and the API
server decides then. Asking first doubles the requests exactly when many streams open at once,
such as after a restart. The authorizer cannot tell these cases apart.

**What we suggest.** Either say in `StreamConfig` that the upstream decides at opening, so that
only timed and requested checks ask the authorizer; or pass the reason along, as a value in the
context (`gateway.CheckReason(ctx)`: opening, snapshot, timed, requested). The first is harder
to get wrong. Its documentation should say, as `AnyResource` does, that it is only for a backend
built from the caller's own credential.

**Meanwhile.** krm-foyer wraps the backend to know whether this stream's watch is open, and
allows everything while it is not. That depends on the order in which the gateway calls things,
which nothing promises.

## Ask 18: observe upstream watches and access decisions

Two numbers tell an operator what streams cost the API server, and krm-stream reports neither.

- **Upstream watches open.** `ObservationCycleStarted` comes before the watch is opened, and
  nothing says that one opened or ended. krm-foyer wraps `Backend` and `Watcher` twice, for user
  and shared watches, to count them. We suggest a pair of observations from
  `kube.Backend`, or a `gateway.ObserveBackend(backend, observer)` that any backend can use.
- **Access decisions.** `CachedAuthorizer` does not say whether it asked or reused an answer,
  what the answer was, or how long it took. Those are what an interval and a TTL are chosen by.
  We suggest an observer option with exactly that, and without the subject in it.

[Proposal 0007](https://github.com/ConfigButler/krm-stream/blob/main/docs/proposals/0007-shared-stream-host-integration.md)
left metric APIs out and pointed to host wrappers. The second is why krm-foyer still has a
decision cache of its own although 0.11 ships one: a wrapper around `CachedAuthorizer` sees how
often it is asked, and only wrapping its Kubernetes client too would show how often it asks.

## Ask 19: targets that cannot be listed

**The problem.** `ScopePolicy.Targets` is a list, fixed when `Handler` is made. krm-foyer serves
clusters by a pattern, `https://api.example.com/clusters/{cluster}`, and does not know their
names: a new one works without a restart. So it parses the scope itself with `ScopeFromQuery`,
decides about the target, and makes a new `Handler` for every request with a list of one. The
gateway then parses the same query again, and the two have to agree.

**What we suggest.** `ScopePolicy.AllowTarget func(target string) bool` as an alternative to
`Targets`, refused when both are set, as `Resources` and `AnyResource` are. `Clients` and
`Authorizer` already receive the target, so nothing else has to change for per-user streams.

For shared streams, `CachedAuthorizer`'s documentation says that a host with several upstreams
keeps one authorizer beside each `SharedBackend` and selects both together, because one server's
answer must never open another server's objects. That pairing is security-critical and left to
every host. A small type that holds both per target would make it hard to get wrong. krm-foyer
does not need that part yet: it refuses shared watches with several clusters.

## Ask 20: say who refused

A log line about a refusal should say whether Kubernetes refused the user, or the gateway
refused the request: the first is about grants, the second about the page. `Diagnostic` has the
code and the error, and krm-foyer infers the rest: `FORBIDDEN` and `UNAUTHENTICATED` are taken
for Kubernetes' answers, and `SCOPE_INVALID` is Kubernetes' only if the error wraps an API status.
That breaks silently when a code gets a new use. We suggest a field on `Diagnostic`, such as
`By`, with the values upstream, authorizer and gateway.

## Ask 21: a field selector in the native URL

`nativeCollectionURL` takes a label selector, and sends a field selector only for a `name`. A
custom resource can declare fields to select by (`selectableFields`, stable since Kubernetes
1.32), which is how a page gets "my requests" out of many without receiving the others.
krm-foyer's second example does that, and has to put the URL together itself. We suggest
`fieldSelector` in the scope of `nativeCollectionURL`, combined with `name` when both are given,
and a helper that escapes a value (`\`, `,` and `=`), since such values are often user names. The
gateway's streams need not take one for this.

## Ask 22: small things

- **Export the name rule.** What a target may look like is `isDNSName`, private in Go and not in
  the browser library. A host that puts a target in a URL needs the same rule on both sides.
  krm-foyer has a copy in each language, which can drift from the gateway's.
  `gateway.ValidName` and its counterpart in the browser library would do.
- **Say how a cancelled stream ends.** When the host cancels the request's context, `Handler`
  returns, and the response ends as a complete one. krm-foyer cuts streams short at logout, and
  panics with `http.ErrAbortHandler` afterwards, so that nothing takes the answer for finished.
  A sentence in the operations guide would save the next host the search.
- **Say that client-go does not limit watches.** Its rate limiter skips them, so `QPS` on the
  shared identity's `rest.Config` bounds the reviews and the lists, and not the opening of
  watches. krm-foyer limits in a transport instead, so that everything the identity sends
  shares one budget. This also belongs in the operations guide.

## What we do not ask for

- **Refreshing credentials.** Sessions and tokens are the host's.
- **A create helper for the browser.** What to do when the answer to a create is lost depends on
  the resource. krm-foyer documents a recipe for it.
- **Anything about a 409 that the stream does not show.** `captureReconciliation` covers it. Our
  hello example reopens its stream instead, and could use it.

# krm-stream wishlist from krm-foyer

Things krm-foyer does today that krm-stream could do better. They came up while krm-foyer moved
to krm-stream 0.11, learned to check open answers again and to serve several clusters, and got a
second example application. The numbers go on from the [first](krm-stream-feedback.md) and
[shared-watch](krm-stream-shared-watches.md) feedback, whose asks 1 to 13 are all answered.

**Status (2026-12-31): krm-stream 0.12 has four of the nine.** krm-stream accepted all nine in
[proposal 0011](https://github.com/ConfigButler/krm-stream/blob/main/docs/proposals/0011-krm-foyer-wishlist.md),
some in a better shape than we suggested. 0.12.0 ships asks 14, 16, 17 and 18, all in the Go
gateway, and the documentation in ask 22; its browser library is the same as 0.11's. Checked by reading 0.12.0 (`5ca80b5`) and by building krm-foyer on it. What krm-foyer does with it
is in [the plan](adopting-krm-stream-0.12.md).

| # | Ask | Status | Priority | What krm-foyer does meanwhile |
| --- | --- | --- | --- | --- |
| [15](#ask-15-let-a-draft-survive-a-page-load) | Let a draft survive a page load | **Open**, accepted | High | Loses unsaved edits when a session ends |
| [19](#ask-19-targets-that-cannot-be-listed) | Allow targets by a rule instead of a list | **Open**, accepted | Medium | Parses the scope first, and builds a policy per request |
| [20](#ask-20-say-who-refused) | Say who refused, in `Diagnostic` | **Open**, accepted | Low | Infers it from the code and the error's type |
| [21](#ask-21-a-field-selector-in-the-native-url) | A field selector in `nativeCollectionURL` | **Open**, accepted | Low | Builds that URL by hand |
| [22](#ask-22-small-things) | Export the name rule | **Open**, accepted; the documentation shipped | Low | Has a copy in each language |
| [23](#ask-23-recognise-a-review-that-could-not-be-evaluated) | Recognise a review that could not be evaluated | **New** | Low | Will log its cause as `other`, once on 0.12 |
| [14](#ask-14-a-review-that-failed-is-not-a-denial) | Do not take a review that could not be evaluated for a denial | Shipped in 0.12 | | |
| [16](#ask-16-an-authorizer-for-per-user-streams) | An authorizer for per-user streams | Shipped in 0.12 | | Keeps its own, which `/k8s` needs too |
| [17](#ask-17-let-an-authorizer-know-why-it-is-asked) | Let an authorizer know why it is asked | Shipped in 0.12, as `WhileOpen` | | |
| [18](#ask-18-observe-upstream-watches-and-access-decisions) | Observe upstream watches and access decisions | Shipped in 0.12 | | |

If only one of the open asks can be next, it is 15: the others tidy krm-foyer's code, and that one
is unsaved work that users lose.

**An answer to krm-stream's question.** Ending a per-user stream when `watch` is lost and `list`
remains is fine for `SelfSubjectAccessReviewAuthorizer`: the browser could not open that stream
again. krm-foyer keeps asking about `list` *or* `watch`, because it asks one question for streams and
`/k8s` alike ([why](../live-access.md#one-rule-for-all-of-them)), so it is not affected.

## Ask 14: a review that failed is not a denial

**Shipped in 0.12.** A SubjectAccessReview that an authorization webhook failed to answer was taken
for a denial: it ended streams for good, was cached, and sent the webhook's error to the browser. It
is now a retryable `UPSTREAM_UNAVAILABLE`, is never cached, and its text goes to `Diagnostics` only.

krm-stream went further than we asked, and was right to. We wanted an explicit `denied` to stay a
denial even with an evaluation error beside it. A webhook with `failurePolicy: Deny` that times out
answers exactly that, and the API server gives a real request a 500 then, not a 403. krm-foyer's own
reviews still have that half of the bug; the plan fixes it.

Two related fixes came along that we had not asked for: a check that runs out of time is retryable,
and a refusal of the *shared* identity is no longer reported as the subscriber's. krm-foyer worked
around both.

## Ask 15: let a draft survive a page load

**The problem.** A session behind a BFF ends when its token does, and signing in again is a
trip to the issuer and back: a page load. `LiveResourceStore` holds the drafts in memory and
has no way to give them out or take them back, so everything not saved is gone. A page can
read `draft(id)` and put it back with `setValue`, but that loses the one thing the store is
for. The new store's server copy is the version of *now*, so a change someone made during the
sign-in is no longer a conflict: the restored text silently replaces it, with a
`resourceVersion` that Kubernetes accepts. (Tried: an edit made on version 1, with version 2
changed by someone else, is one conflict in the store that was kept, and none in a new one.)

**What we need**, in the shape
[proposal 0011](https://github.com/ConfigButler/krm-stream/blob/main/docs/proposals/0011-krm-foyer-wishlist.md#ask-15-drafts-that-survive-a-page-load)
gives it, which is better than the one we suggested:

- `exportDrafts()` returns each object's identity with its edits (path, old value, new value) and its
  unresolved conflicts, instead of two copies of the object. The conflicts have to go along: by the
  time one is shown, the store's server copy already holds the other person's value, so a merge from
  that copy would find nothing wrong.
- `restoreDrafts(saved)`, called after the first `synced`, merges each edit three ways against the
  object as it is now, and returns what it could not place.
- Values of a `Secret` are never exported, and are reported as left out.

Whose draft it is, and where it is kept, remains the host's to check.

**Meanwhile.** krm-foyer's hello example loses unsaved edits when a session ends. A form for a
*new* object has no base, and an application can keep that by itself.

## Ask 16: an authorizer for per-user streams

**Shipped in 0.12** as `kube.SelfSubjectAccessReviewAuthorizer`, with everything on our list: the
selectors are sent, a 401 is `UNAUTHENTICATED`, and a 403 for the review itself names
`system:basic-user`.

krm-foyer will not use it. It checks open `/k8s` answers the same way, so it needs its own checker
regardless, and that one lets a user's streams and native watches share an answer. A host that only
serves streams should use krm-stream's.

## Ask 17: let an authorizer know why it is asked

**Shipped in 0.12** as `StreamConfig.WhileOpen`, a second authorizer that only timed and requested
checks ask. That is safer than the flag or the reason we suggested, since it can only add a check.
krm-foyer can drop its tracking of whether a stream's watch is open.

## Ask 18: observe upstream watches and access decisions

**Shipped in 0.12** as `gateway.ObserveBackend` and `CachedAuthorizerOptions.OnDecision`. Between them
they report everything krm-foyer's metrics need, so it can drop its wrappers and its decision cache
for shared streams.

## Ask 19: targets that cannot be listed

**The problem.** `ScopePolicy.Targets` is a list, fixed when `Handler` is made. krm-foyer serves
clusters by a pattern, `https://api.example.com/clusters/{cluster}`, and does not know their
names: a new one works without a restart. So it parses the scope itself with `ScopeFromQuery`,
decides about the target, and makes a new `Handler` for every request with a list of one. The
gateway then parses the same query again, and the two have to agree.

**What we suggest, and krm-stream accepted.** `ScopePolicy.AllowTarget func(target string) bool`
as an alternative to `Targets`, refused when both are set, as `Resources` and `AnyResource` are.
`Clients` and `Authorizer` already receive the target, so nothing else has to change for per-user
streams.

For shared streams, `CachedAuthorizer`'s documentation says that a host with several upstreams
keeps one authorizer beside each `SharedBackend` and selects both together, because one server's
answer must never open another server's objects. That pairing is security-critical and left to
every host. A small type that holds both per target would make it hard to get wrong. krm-stream
deferred that part, which is fine: krm-foyer refuses shared watches with several clusters.

## Ask 20: say who refused

A log line about a refusal should say whether Kubernetes refused the user, or the gateway
refused the request: the first is about grants, the second about the page. `Diagnostic` has the
code and the error, and krm-foyer infers the rest: `FORBIDDEN` and `UNAUTHENTICATED` are taken
for Kubernetes' answers, and `SCOPE_INVALID` is Kubernetes' only if the error wraps an API status.
That breaks silently when a code gets a new use. krm-stream proposes `Diagnostic.Source`, set from
the callback that returned the error. That is what we need.

## Ask 21: a field selector in the native URL

`nativeCollectionURL` takes a label selector, and sends a field selector only for a `name`. A
custom resource can declare fields to select by (`selectableFields`, stable since Kubernetes
1.32), which is how a page gets "my requests" out of many without receiving the others.
krm-foyer's second example does that, and has to put the URL together itself. We suggest
`fieldSelector` in the scope of `nativeCollectionURL`, combined with `name` when both are given,
and a helper that escapes a value (`\`, `,` and `=`), since such values are often user names. The
gateway's streams need not take one for this.

## Ask 22: small things

- **Export the name rule. Open.** What a target may look like is `isDNSName`, private in Go and not in
  the browser library. A host that puts a target in a URL needs the same rule on both sides.
  krm-foyer has a copy in each language, which can drift from the gateway's. krm-stream proposes
  `gateway.ValidTarget` and `validTarget`, tested against one shared fixture.
- **Say how a cancelled stream ends, and that client-go does not limit watches. Shipped in 0.12**, in
  the [operations guide](https://github.com/ConfigButler/krm-stream/blob/main/docs/operations.md).

## Ask 23: recognise a review that could not be evaluated

New with 0.12. When a review comes back with an evaluation error, the text is in the `Cause` of the
`StreamError`, as a plain formatted error with no type. A host that must not log what an authorizer
wrote, as krm-foyer does not, can only log that something failed: krm-foyer's log will say
`cause=other`. For its own reviews it says `not_evaluated`, which sends an operator straight to their webhook.

**What we suggest.** Wrap an exported error, such as `kube.ErrNotEvaluated`, in that cause, as
`kube.ErrRedirectRefused` already is for a refused redirect. Both review authorizers can share it.

## What we do not ask for

- **Refreshing credentials.** Sessions and tokens are the host's.
- **A create helper for the browser.** What to do when the answer to a create is lost depends on
  the resource. krm-foyer documents a recipe for it.
- **Anything about a 409 that the stream does not show.** `captureReconciliation` covers it. Our
  hello example reopens its stream instead, and could use it.

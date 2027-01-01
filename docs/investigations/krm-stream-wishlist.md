# krm-stream wishlist

What krm-foyer still wants from [krm-stream](https://github.com/ConfigButler/krm-stream), as of
krm-stream 0.12. An ask leaves this page when krm-foyer runs on a release that has it. The numbers
are the ones krm-stream uses in
[its answer](https://github.com/ConfigButler/krm-stream/blob/main/docs/proposals/0011-krm-foyer-wishlist.md),
which accepts all of these except 23, which it has not seen yet.

| Ask | Priority | Meanwhile in krm-foyer |
| --- | --- | --- |
| [15: let a draft survive a page load](#15-let-a-draft-survive-a-page-load) | High | Unsaved edits are lost when a session ends |
| [19: allow targets by a rule](#19-allow-targets-by-a-rule) | Medium | Parses each scope first, and makes a handler for every request |
| [20: say who refused](#20-say-who-refused) | Low | Infers it from the code and the error's type |
| [21: a field selector in the native URL](#21-a-field-selector-in-the-native-url) | Low | The environments example builds that URL by hand |
| [22: export the name rule](#22-export-the-name-rule) | Low | Has a copy in each language |
| [23: recognise a review that could not be evaluated](#23-recognise-a-review-that-could-not-be-evaluated) | Low | Logs a failed webhook as `cause=other` on shared streams |

15 comes first: the others tidy code, and that one is work that users lose.

## 15: let a draft survive a page load

When a session ends, signing in again is a page load. `LiveResourceStore` keeps drafts in memory
only, so unsaved edits are gone. Reading `draft(id)` and putting it back with `setValue` is not
safe: the new store starts from the object as it is *now*, so a change someone else made during the
sign-in is no conflict any more, and the restored text silently replaces it.

What we need, in the shape krm-stream proposes:

- `exportDrafts()` returns each object's identity, its edits (path, old value, new value) and its
  unresolved conflicts.
- `restoreDrafts(saved)`, called after the first `synced`, merges each edit three ways against the
  object as it is now, and returns what it could not place.
- Values of a `Secret` are never exported, and are reported as left out.

Whose draft it is, and where it is kept, stays the host's to check. The
[integration guide](../integration.md) already says how for a form that creates an object.

## 19: allow targets by a rule

`ScopePolicy.Targets` is a fixed list, and krm-foyer serves clusters by a pattern without knowing
their names. So it parses the scope with `ScopeFromQuery`, decides about the target, and makes a
`Handler` for that request with a list of one. The gateway then parses the same query again, and the
two have to agree. We want `ScopePolicy.AllowTarget func(target string) bool` instead.

## 20: say who refused

A log line should say whether Kubernetes refused the user or the gateway refused the request.
krm-foyer infers it: `FORBIDDEN` and `UNAUTHENTICATED` are taken for Kubernetes' answers, and
`SCOPE_INVALID` only if the error wraps an API status. That breaks silently when a code gets a new
use. We want `Diagnostic.Source`, set from the callback that returned the error.

## 21: a field selector in the native URL

A custom resource can declare fields to select by (`selectableFields`), which is how a page gets "my
requests" without receiving everyone's. `nativeCollectionURL` sends a field selector only for a
`name`. We want `fieldSelector` in its scope, combined with `name` when both are given, and a helper
that escapes a value (`\`, `,` and `=`), since such values are often user names.

## 22: export the name rule

What a target may look like is private in Go and absent from the browser library, and a host that
puts a target in a URL needs the same rule on both sides. We want `gateway.ValidTarget` and
`validTarget`, tested against one shared fixture.

## 23: recognise a review that could not be evaluated

When the API server cannot evaluate the access review for a shared stream, because a webhook
authorizer timed out for example, krm-stream's `SubjectAccessReview` authorizers (`gateway/kube`)
return a `StreamError` whose `Cause` is a plain formatted error. krm-foyer does not log what an
authorizer wrote, so there it can only say `cause=other`; for its own reviews it says
`not_evaluated`, which sends an operator straight to their webhook. We want an exported error in that
cause, such as `kube.ErrNotEvaluated`, as `kube.ErrRedirectRefused` is for a refused redirect.

## What krm-foyer keeps on purpose

- **Its own access check for per-user streams** (`internal/recheck`), not
  `kube.SelfSubjectAccessReviewAuthorizer`. Open `/k8s` answers need the same check, and this way a
  user's streams and native watches share an answer.
- **The rate limit in the shared identity's transport.** client-go's own limiter skips watches.
- **Refreshing credentials, and what to do when the answer to a create is lost.** Sessions, tokens
  and what a resource means are the host's.

# Adopting krm-stream 0.12: what krm-foyer can drop

**Plan, 2026-12-31. Both steps are built, together, in
[#64](https://github.com/ConfigButler/krm-foyer/pull/64).** krm-stream 0.12.0 ships four asks from
our [wishlist](krm-stream-wishlist.md). When this was written, krm-foyer was on 0.11.0.

**In short:** two small steps. The first fixes a bug of our own that krm-stream's answer
brought to light. The second moves to 0.12 and deletes about 100 lines net of Go, tests aside. Most
of them are security-sensitive: a decision cache, two backend wrappers and an internal flag. No
route, command-line flag, chart value or metric changes.

This was tried on a throwaway copy of `main` (`b17e294`). The version bump alone passes all unit
tests. With step 2 in place, the remaining ones pass too, with the race detector. The end-to-end
suite, the linters and the fuzz targets were not run.

## What goes, and what replaces it

| krm-foyer has | 0.12 has | Result |
| --- | --- | --- |
| `decisions`, a decision cache for shared streams, with its key, `isDenial` and a timeout special case | `kube.CachedAuthorizer`, with `OnDecision` for our metrics | Deleted. A failed webhook also stops ending shared streams for good |
| `watching`, a flag that depends on the order in which the gateway calls things | `StreamConfig.WhileOpen` | Deleted |
| `backend` and `watcher`, `sharedUpstream` and `sharedWatcher`, which count open watches | `gateway.ObserveBackend` | One small observer for both identities |
| `ownRefusal`, which hides a refusal of the shared identity | `SharedBackend` does it | Deleted |

## What stays, and why

- **`internal/recheck`.** `/k8s` answers are checked by it, and krm-stream does not serve those. We
  therefore do not use the new `SelfSubjectAccessReviewAuthorizer`, although we asked for it: per-user
  streams would lose the answers they share with native watches, and their access-check metrics.
- **The rate limit in the shared identity's transport.** client-go's limiter still skips watches.
- **The per-request target list, the refusal inference in `diagnose`, and the two copies of the name
  rule.** They wait for asks 19, 20 and 22. The field selector the environments example builds by hand
  waits for 21, and drafts that survive signing in again for 15.

## Step 1: a review that failed is no answer, even when it says denied

A `fix:` of its own, independent of 0.12.

`internal/recheck` treats `denied` with an evaluation error as a no. A webhook authorizer with
`failurePolicy: Deny` that times out answers exactly that. For a real request the API server
[checks the error first](https://github.com/kubernetes/kubernetes/blob/v1.36.0/staging/src/k8s.io/apiserver/pkg/endpoints/filters/authorization.go)
and gives a 500, not a 403. So on such a cluster, a webhook that times out ends per-user streams with a
terminal `FORBIDDEN`, and the wrong no is reused for the decision's lifetime.

- Drop `&& !got.Status.Denied` in `review`. It still fails closed: the answer ends either way.
- One test row pins the old behavior ("both denied, with an error beside"). It becomes "no answer".
- The access page has the same case: it says "No." where it should say that Kubernetes could not
  tell (`internal/access/access.go`, and its row "denied, one error").

## Step 2: move to 0.12

A `fix(deps):`, like the moves to 0.10 and 0.11.

1. Bump both Go modules, and the version and integrity in `Taskfile.yml`; run
   `task vendor-krm-stream`. In the browser library only the version number changed.
2. Per-user streams: `Authorizer: gateway.AllowAll{}`, and today's check as `WhileOpen`.
3. Shared streams: `kube.NewCachedAuthorizer` with our decision lifetime, and `OnDecision` feeding
   `krm_foyer_access_checks_total`.
4. `gateway.ObserveBackend` around both Kubernetes backends. `Metrics.UpstreamWatch` becomes an
   opened and a closed method.
5. Remove the two tests of our own cache, `TestDecisionsAreReusedForTheSameQuestionOnly` and
   `FuzzDecisionsAreTransparent`, and its fuzz line in `Taskfile.yml`. krm-stream tests its cache's
   key. Add one test through krm-foyer's own wiring: the same username with other groups never gets
   the first one's answer.
6. Update [design.md](../design.md), [watches.md](../watches.md) and [testing.md](../testing.md).
   `watches.md` also says that a decision's lifetime starts when its review *finishes*. It starts when
   the review is sent, before and after this change.

**Two ways to get step 2 wrong**, both tried, and both caught by a test we have:

- `WhileOpen` with `-recheck-interval=0` makes the gateway panic, because it would never run. Set it
  only when there is an interval. (`TestPerUserStreamsWithRechecksTurnedOff`)
- `WhileOpen` must be cleared for shared streams. Their caller is a resolved subject, not a
  credential, so every recheck would end the stream. (`TestARevokedGrantEndsOnlyThatSharedStream`)

**What changes for users and operators:**

- A shared stream whose user could not be checked, because a webhook failed, comes back by itself
  instead of ending for good. The webhook's error text, which can name internal addresses, no longer
  reaches the browser.
- When the shared identity is refused, the browser gets krm-stream's text, "the server's own access
  to this resource was refused", instead of ours. The code stays a terminal `INTERNAL`.
- For a shared stream, the log names a failed webhook `cause=other`, until
  [ask 23](krm-stream-wishlist.md#ask-23-recognise-a-review-that-could-not-be-evaluated).

**Done when** `task verify` passes, and the rehearsal's access-check counts look as they did
([bounds](../bounds.md#measured-what-rechecking-costs)).

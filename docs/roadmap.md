# Roadmap

What is left to build, and in what order. The [design](design.md) is the contract, and the other
documents say what krm-foyer does today; git has what was done when.

**Where it stands.** A person can use it (`task demo`), and its security model has specs that try to
get past it against a real API server and Dex: the token never reaches the page, Kubernetes alone
decides access, and nothing falls back to krm-foyer's service account. [Testing](testing.md)
describes them. The chart installs one replica unless told otherwise, a session lasts no longer than
its ID token, and a logout ends a copied cookie only with [Valkey](session-store.md). With the
[token webhook](token-webhook.md) it ends the token at the API server as well.

**An item leaves this page when its test exists and passes**, not when its code does. A security
item needs a test that tries to get past the boundary. A design or a pending spec is not evidence.
Every change ends with `task verify` green.

## Order of work

The aim is a service that someone outside this repository can deploy, use and operate.

1. **Two replicas as the recommended way.** With one, losing a pod is an outage, and that keeps
   people from choosing krm-foyer. The chart runs [several](several-replicas.md) when asked, with
   [Valkey](session-store.md). What is left is to measure a rollout and a lost pod under load, and then to
   recommend it.
2. **Finish the deployment path.** The [chart](../charts/krm-foyer) installs krm-foyer, and the e2e
   suite installs through it. [What is left](#deployment) is to state which Kubernetes versions are
   supported, and to run the plain-HTTP model for real.
3. **Capacity and failure behavior beyond one small scope.** Measure large snapshots, many
   distinct scopes, staggered subscriptions, sustained writes, slow readers and reconnect bursts,
   with the API server's load beside krm-foyer's memory. Then decide and test the
   [bounds that are missing](bounds.md#streams): snapshot and cache bytes, which the stream count
   does not limit, and anonymous login traffic. Exercise outages of the API server and the issuer,
   and rotating the shared-watch credential. The [rehearsal](bounds.md#measured-the-rehearsal)
   stays as the regression test for sharing a watch.
4. **An application that is not ours.** Both [examples](../examples) use krm-foyer without a change
   to it, but we wrote them to show that. The [release criteria](design.md#release-criteria) ask for
   reuse by others. Voter's CoffeeConfig editor is the nearest candidate
   ([what it asked for](implementer-feedback.md)).
5. **Refresh**, [designed](live-access.md#part-2-refresh) and waiting. Until it is built, a longer ID
   token with a matching `-session-absolute-timeout` keeps a page signed in, and the
   [recheck](bounds.md#the-recheck) ends lost cluster access within a minute. Without it, a session
   that ends costs a page load, and with that every unsaved edit the page did not store itself. It can
   be built and tested on one replica.
6. **Release and maintenance evidence.** Scan dependencies and the image for known vulnerabilities in
   the CI image, install the published artifacts as an adopter would, and document
   rollback.

## Open items

### Deployment

- [ ] The supported Kubernetes versions, stated and tested. The e2e fixture runs one
- [ ] Plain HTTP behind an ingress, installed by the e2e suite. The chart's tests hold what it renders
      for that model, and every release the suite installs serves TLS
- [ ] An example that shows who krm-foyer suits without a scope: users granted a Role that matches
      the application, and why it is the wrong tool for users with broad grants
      ([application scope](application-scope.md))
- [ ] The [Vite dev-server recipe](integration.md#during-development-a-dev-server-proxy), run by a test, with the
      [lines that leave the helper to krm-foyer](frontend.md#the-helper-in-typescript)

### Access

- [ ] A held-back page that shows the response as escaped text, cut off at a bound
- [ ] An audit that every [interruption](design.md#interruptions) row has a test, with the
      differential specs treating that table as the only exceptions

### Login and sessions

With [refresh](live-access.md#part-2-refresh):

- [ ] One refresh at a time per session, and a bound on how many
- [ ] A refused refresh ends the session at once: 401s, and its streams close
- [ ] A refresh answered after a sign-out, or after a new login, never brings the old session back
      ([the races](live-access.md#the-races)), and a write is not replayed across either
- [ ] Refreshed tokens, and the refresh token, in the scan of every response and log line
- [ ] The time until Dex refuses a removed user's refresh, measured in the fixture and documented.
      For another issuer, the documented bound is the absolute session expiry until someone measures it

With [several replicas](several-replicas.md#the-order-of-work):

- [ ] A rolling upgrade and a lost pod, measured under load: nobody signed out, no request refused or
      left unanswered

With [sessions in Valkey](session-store.md):

- [ ] A failover of a replicated Valkey, measured: how long krm-foyer notices it, and whether a logout
      just before it can be lost

With [the token webhook](token-webhook.md):

- [ ] End a `kubectl get --watch` that was open at a sign-out. The API server does not ask again, so this
      takes something that cuts the connection
- [ ] A kcp that refuses an ended token also while no krm-foyer answers. That is kcp's to offer, as
      Kubernetes does with `failurePolicy: Deny`

With [the list of sessions](design.md#your-own-sessions), to decide on:

- [ ] Whether people can end one other session from the list, and not only all of them
- [ ] Whether an administrator can end somebody else's sessions, and who that is

### Seeing what happened

- [ ] Metrics for finished requests, by route and status. Refusals, bounds, requests in flight and
      streams are [measured](bounds.md#what-is-measured)

### Engineering

- [ ] Scanning dependencies and the image for known vulnerabilities, inside the CI image
- [ ] A multi-arch image
- [ ] Docs lint: markdownlint and link checking
- [ ] A coverage baseline that ratchets upward, secondary to tests of specific failure modes
- [ ] Parse the whole squash message the way release-please does, once a dropped changelog entry makes
      it worth it

## Parked

Each has a reason to wait, and what would bring it back.

| What | Why it waits |
| --- | --- |
| A scope list in krm-foyer | A [browser identity](application-scope.md#a-browser-identity-in-kubernetes) in the cluster's authentication configuration does it. A list is for a cluster whose configuration cannot be changed |
| Proxy subresources, exec and port-forward | Refused as unsupported. Every request through a proxy subresource will need CSRF proof, whatever its method, with a test that a cross-site `GET` navigation never reaches the backend ([why](design.md#api-contract)) |
| The ingress runs the login | For an adopter with an auth proxy they cannot give up ([design B](ingress-decisions.md#b-the-ingress-runs-the-oidc-login-and-passes-the-users-token-to-krm-foyer)) |
| One shared watch behind many native ones | Measure first whether native watches hurt the API server ([investigation](investigations/stream-investigate.md)) |
| Rechecking a shared watch at once when RBAC changes | The [interval](watches.md#revocation) is enough until someone finds a minute too slow |
| Pinia and TanStack DB adapters | An idea for krm-stream, not for this service ([investigation](investigations/frontend-integrations-pinia-tanstack-db.md)) |

## Versions

krm-foyer stays below 1.0: `fix:` is a patch, and `feat:` and `feat!:` are a minor.
1.0 is a deliberate decision, made once other people run krm-foyer and are happy with
it, not a side effect of a commit.

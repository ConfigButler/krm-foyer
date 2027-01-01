# What Voter asked for

[Voter](heritage.md) wants to delete
its own login, sessions, Kubernetes proxy and stream code, and run on krm-foyer. This page
lists what it asked for and where each answer is, what it does not need, and what moving over
leaves for Voter to do. Other documents refer to the asks by number.

## The asks

All four are answered.

| | Voter needs | The answer |
| --- | --- | --- |
| 1 | **Identity for a domain backend on the same origin.** Voting and the coffee storefront have rules that RBAC cannot express, in handlers that must know who is calling | `/auth/check?identity=true`: the ingress asks krm-foyer, and the backend gets the API server's identity for the user, never the token. See [the check](auth-check.md#the-check) |
| 2 | **Room Pass's QR login, shown to work through krm-foyer** | The e2e suite runs it from the QR code to the signed-in page, a write and both logouts. See [the recipe](room-pass.md) and [what runs](room-pass.md#what-the-e2e-suite-runs) |
| 3 | **Routing for one host** that krm-foyer, the pages, a domain backend and Room Pass share, with Traefik and with Vite | [Recipes](auth-check.md#recipes) that the e2e suite runs, and [a dev-server proxy](integration.md#during-development-a-dev-server-proxy) for Vite, which it does not |
| 4 | **An operator who is cluster-admin** can sign in without giving every script on Voter's origin that access | [A browser identity](application-scope.md#a-browser-identity-in-kubernetes): the same person has another username in the browser than on the command line. An e2e spec proves it |

## What Voter does not need

These can rank lower as far as Voter is concerned:

- **Refresh.** Room Pass's `authproxy` connector issues no refresh tokens, and a session that
  ends with its ID token is what Voter does today.
- **More than one replica.** Voter runs one, with `Recreate`.

## What stays Voter's work

None of this is an ask. The first three matter before `/k8s` is open to Voter's users, because
a grant that only a handler used is then a grant each user can use directly:

- **Narrow the grants on votes.** Participants may `create` and `list` quiz submissions, and
  today the vote handler alone decides how. Through `/k8s`, a participant could submit without
  the handler's rules and read everyone's answers. Narrow the grants, or enforce the rules in
  admission.
- **Hold a CoffeeConfig save to `spec`.** The handler refuses anything else. Through `/k8s`, the
  editor's `patch` grant reaches labels and annotations too, so this needs a
  ValidatingAdmissionPolicy.
- **Give the operator a browser identity** (ask 4), with a Role for what the demo needs.
- Save a CoffeeConfig and its CommitRequest as two writes from the browser, and handle the case
  that only the first succeeds.
- Move login links to `/auth/login?return_to=…&oidc.connector_id=…`, and the QR code to an
  endpoint of Voter's own, [which sets the join cookie](room-pass.md#the-join-endpoint-stays-the-applications).
- Move the browser to the krm-stream client of krm-foyer's version, and from `/public/stream` to
  `/stream/v1`.
- Move application settings out of `/auth/session` into a static file.
- Give krm-foyer a client and an audience in Dex on Voter's host.

## An order that works

1. **The operator alone.** Voter's admin pages and CoffeeConfig editor run through `/k8s` and
   `/stream/v1`, with the GitHub login. This needs the second and third points above.
2. **The audience's login**, in one piece, since an origin has one session cookie.
3. **Votes and the storefront**, behind `/auth/check`, or votes straight to `/k8s` with admission
   enforcing the rules ([the choice](bff-choice.md#example-a-quiz-with-one-submission-per-participant)).

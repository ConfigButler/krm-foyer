# Security policy

## Reporting a vulnerability

**Do not open a public issue.** Report privately through GitHub's
[report a vulnerability](https://github.com/ConfigButler/krm-foyer/security/advisories/new)
form, which opens an advisory only the maintainers can see.

Expect an acknowledgement within 3 working days and an assessment within 10. If a fix is
warranted we will agree a disclosure date with you, and credit you in the advisory unless
you would rather we did not.

## Supported versions

Pre-1.0: there is no released version yet. Once there is, the latest released minor
receives security fixes.

## What counts as a vulnerability here

krm-foyer holds users' sessions and forwards their requests to a Kubernetes API server, so
we treat the following as security bugs:

- **A login or shared-watch token reaching the browser.** A token krm-foyer holds in a response body,
  header, readable cookie, log line or error message.
- **A session ID leaking.** The session ID is a bearer credential: one in a log line, a
  URL, an error page, or anywhere outside the cookie is a vulnerability.
- **krm-foyer deciding access.** A request answered differently through krm-foyer than the
  API server answers the same token directly, except the documented
  [interruptions](docs/design.md#interruptions), or a non-canonical path forwarded
  instead of rejected. Shared streams must follow their documented review and
  reauthorization contract.
- **A request made with the wrong credential.** Another user's, or the service's own
  service account standing in for a user.
- **A shared watch read without the API server's say.** A stream served from a shared
  watch to a user the API server did not allow `list` and `watch` on that scope, a
  decision reused for a different subject or scope, or the shared-watch identity used
  for anything but shared watches and their reviews.
- **One cluster's answer given for another**, when krm-foyer serves
  [several](docs/clusters.md): a request, a token or an object crossing to a cluster the
  browser did not name, a name that leads outside the configured path, or an identity or a
  recheck reused from another cluster.
- **An open answer outliving lost access** beyond the [recheck](docs/bounds.md#the-recheck)'s
  bound: a stream, native watch or followed log that goes on after the API server stopped
  allowing it, or because it gave no answer; or a recheck answered from another user's.
- **Session and login flaws.** Session fixation, a missing CSRF check on a mutation or
  logout, an open redirect through the login return path, or a callback accepted without
  state, nonce or PKCE validation.
- **Forwarding what must be stripped.** A browser-supplied `Authorization`, impersonation or
  forwarding header, or the session cookie, reaching the API server. In the other
  direction: an upstream `Set-Cookie` or CORS header reaching the browser, a redirect
  followed without the user's click, or upstream HTML rendered on the origin.
- **A page where code expects JSON.** An interruption page that a script can obtain, or
  one that replaces an answer from Kubernetes.
- **A session outliving its end** beyond the bounds in the
  [design](docs/design.md#session-lifecycle). With [Valkey](docs/session-store.md) that includes a
  copied cookie that a pod accepts after a logout with that session was answered with 204, and a 204
  for a session that Valkey was not told of. A pod that cannot reach Valkey may go on with what it
  last saw open, for [10 minutes](docs/design.md#sessions-in-valkey) and no longer.
- **Valkey trusted too far, or told too much.** A record that somebody made, changed, or copied to
  another name and that lets a cookie in; a connection to a server whose certificate or name does
  not fit; or a token, cookie, session ID, email address or subject in what krm-foyer stores there.

- **The [token webhook](docs/token-webhook.md) saying yes, answering a stranger, or forgetting.** Any
  answer with `allowed: true`; an answer to somebody without a client certificate of the configured CA; or
  "no opinion" about a token from before its person signed out everywhere, while Valkey has its data and the
  clocks differ by less than 5 seconds.

## What does not

- Anything a user can do with permissions Kubernetes RBAC already grants them, including
  through the browser, including reading Secrets or creating tokens where those
  permissions are granted. The server-held-token guarantee is not a filter on
  authorized Kubernetes resource data. krm-foyer has no [application scope](docs/application-scope.md)
  yet, so a session carries the user's full access by design. Enumerating a namespace you
  are allowed to list is not a leak.
- Somebody who can write to krm-foyer's keys in Valkey, kept a session's record from before its
  logout, and has a copy of its cookie. Putting the record back as it was lets that cookie in again
  ([why](docs/design.md#sessions-in-valkey)).
- A copied cookie that goes on after a logout, when krm-foyer runs without Valkey.
- A token that goes on after a logout where the API server does not ask the
  [token webhook](docs/token-webhook.md), or
  [in the cases that its page names](docs/token-webhook.md#what-it-does-not-end): a program that renews
  its token with a refresh token, a watch that was open before, the seconds for which the API server keeps
  an answer, and kcp while no krm-foyer answers.
- What somebody with a client certificate for the webhook learns from it, or puts in a list of programs.
- Denial of service by an already authenticated user within the configured limits.

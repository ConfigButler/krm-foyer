# Which pages krm-foyer serves itself

Decision (2026-09-30): krm-foyer ships a **small set of server-rendered pages**, embedded
in the Go binary. It does not ship a single-page application, a resource browser or a
Node build. Getting started is covered by the start page and by examples that live next
to the service, not inside it.

Amended (2026-10-01): krm-foyer does not host the application's own files either. The
ingress routes `/` to the application and krm-foyer's prefixes to krm-foyer; see
[sharing one domain](ingress.md#sharing-one-domain).

## The problem

krm-foyer is a backend. Its [API contract](design.md#api-contract) answers JSON to
JavaScript: an unauthenticated API request gets a 401, not a redirect. That is right for
applications, but a person who has just deployed the service and opens it in a browser
needs more than a 404 to confirm it works. The login flow also has steps where the
browser is on a krm-foyer URL and no application page exists yet:

- The OIDC provider sends the browser back to `/auth/callback`. When that callback fails,
  something has to explain why.
- After `POST /auth/logout`, the browser needs somewhere to go.
- Before an application is configured, `/` has nothing to serve.

## What ships in the binary

| Path | Page | Why it is ours |
| --- | --- | --- |
| `/` | Start page, for requests that reach krm-foyer itself: a port-forward, or before routing is set up | Confirms the deployment works and shows what to route next. It links to the docs and to the session page. Behind an ingress, `/` belongs to the application and this page is never seen. |
| `/auth/login?return_to=/path` | No page: a redirect to the OIDC provider | The return path is validated as a local path before it is stored in the login transaction. |
| `/auth/callback` | A redirect to the stored return path on success. On failure, an error page with a stable reason and a "try again" link | An application cannot render this: its code is not loaded yet. |
| `/auth/sessions` | [Where you are signed in](design.md#your-own-sessions): a list of your open sessions with the browser, when you signed in, when it was last used and when it ends. If the API server [asks krm-foyer about tokens](token-webhook.md), it has the other programs you are signed in with too, such as `kubectl`. Under it are two buttons, "Sign out here" and "Sign out everywhere", with a sentence each on what they do. Without [Valkey](design.md#sessions-in-valkey) it says that there is no list, and has the first button only. While Valkey cannot be reached it says so, and "Sign out here" still works | Every application needs it, and none has to build it: link to it. The same list as JSON is there for an application's own page. |
| `/auth/logged-out` | Plain confirmation with a "sign in again" link, and a note that the issuer may still have the user signed in | Where logout lands when the application does not supply its own destination. `POST /auth/logout` answers `204`, and the caller navigates here or to its own page. With `?confirmed=false`, which the helper adds when krm-foyer does not confirm it, it says that the sign-out [is not confirmed everywhere](design.md#sessions-in-valkey). Anybody can link to this page, so to a browser that is signed in it says that instead, and to one with a cookie that krm-foyer cannot open, that it cannot say. |
| `/auth/whoami` | Who Kubernetes takes you to be (username, groups and extra, from a SelfSubjectReview), with the session's issuer and expiry, as JSON. With several clusters, on the one `?cluster=` names. Never tokens | A way to investigate a 403, and to see the [attribution](design.md#attribution) extras. `/auth/session` shows the issuer's claims; this shows what Kubernetes made of them. |
| `/_foyer/access` | What you may do in a namespace, from a SelfSubjectRulesReview, and a "can I?" form answered by a SelfSubjectAccessReview | `kubectl auth can-i` for someone with only a browser. Code asks the same reviews natively. See [what may I do](design.md#what-may-i-do). |
| `/k8s/...`, `/stream` when krm-foyer interrupts | For a browser navigation only: sign in, redirect notice, held-back content, store unavailable. Same status code as the JSON form | The proxy is explorable in a tab. These say what krm-foyer decided, as opposed to what Kubernetes answered. See [interruptions](design.md#interruptions). |
| `/healthz`, `/readyz` | Plain text | For probes, not people. |
| `/_foyer/foyer.js`, `/_foyer/config.js` | No page: the browser helper, and the module it imports, which holds the path the API is at | A page never repeats the [configured path](clusters.md#in-the-page). The path is the same for everyone and no secret. |
| `/_foyer/foyer.d.ts` | No page: the helper's [types](#the-helper-in-typescript) | A page in TypeScript gets the types of the very helper it runs with. |
| `/_foyer/...` | The pages' stylesheet and images | The one prefix krm-foyer reserves for its own pages and files that are not part of login, so they never collide with an application on the same origin. |

Rules for these pages:

- **Go `html/template` and `embed`, no JavaScript build.** The pages are static apart from
  a few values, so a Node toolchain would cost more than the pages are worth. It would also
  add an npm dependency tree to a security-sensitive binary.
- **No inline script and a strict Content-Security-Policy.** The service that holds session
  cookies should be the easiest one to audit.
- **A button that changes something is a plain form,** with the session's CSRF token in it. Only
  `/auth/sessions` has such forms, and only there does a token in a body
  [count](design.md#sessions).
- **The application chooses where to go after logout.** The helper's `logout(next)`
  accepts a destination, and resolves to `{confirmed}`: `false` when krm-foyer
  [cannot say](design.md#sessions-in-valkey) that the session has ended for every copy of its cookie.
  This browser is signed out then too. Without a destination, the built-in page says so; a page of your own should too. Callback failures currently use the built-in error page;
  configurable error destinations and page replacement are not implemented.
- **Nothing reveals configuration to anonymous visitors.** The start page says which features
  are switched on, never issuer secrets or cluster addresses.

## What deliberately does not ship

- **A resource browser or dashboard.** Raw API answers are viewable in a tab, as JSON;
  there is no UI on top of them. A dashboard would compete with the applications krm-foyer
  exists to serve, and name.md picked "foyer" partly so the name would not suggest one.
- **A login page with its own form.** Login happens at the OIDC provider. krm-foyer only
  redirects to it.
- **A frontend framework or component library.** Applications choose their own.

## Getting started quickly

The pages above make a deployment verifiable. What makes it easy to *build on* is
separate:

1. **Routing recipes, not hosting.** A Gateway API `HTTPRoute`, an nginx server block and
   a Vite dev-server proxy that put the application and krm-foyer on one origin. These are
   documentation and examples, not code in krm-foyer.
2. **A tiny browser helper** at `/_foyer/foyer.js`, served by krm-foyer as a plain ES
   module ([source](../internal/pages/assets/foyer.js)). Its calls are `session()`,
   `sessions()`, `login(returnTo, params)`, `loginURL(returnTo, params)`,
   `logout(next)`, `logoutEverywhere(next)`, `requireSession()`, `apiURL(path, options)`, `k8s(path, options)`,
   `change(url, init)` and `fetchAsMe(url, init)`. `params` are
   [login parameters](design.md#login-parameters) for the issuer, sent as `oidc.<name>`;
   `loginURL` is the same link for an `<a>` or a QR code, which works without the
   helper. `k8s`
   puts the CSRF header on every change and reports each answer as an outcome
   (`ok`, `signed-out`, `not-known-here`, `refused`, `missing`, `conflict`, `invalid`, `error`) with the
   `Status` message, without retrying anything Kubernetes answered. Its `auditID` option
   sends an [`Audit-ID`](design.md#audit-id). Its `accept` option asks for another form of the
   answer: `application/json;as=Table;g=meta.k8s.io;v=v1` gives a Table, with the columns that
   `kubectl get` prints. An answer that is not JSON has `object: null`. Its one resend is of
   a change krm-foyer refused for a stale CSRF token, which never reached Kubernetes. It
   knows that refusal by the `Krm-Foyer-Interruption` header, never by the body, which an
   aggregated API could copy (see [interruptions](design.md#interruptions)).

   **A page is for one person:** the one that `session()` names first. When the same person has
   signed in again in another tab, the resend makes the change go through. When somebody else
   has, nothing is sent again: what one person asked for is not done as another. The page then
   gets krm-foyer's refusal, a 403 with the reason `CSRFProofRequired`, for every change until it is
   loaded again, also if it stays after a sign-out. Say so to the user. This is about changes. A read needs no proof, and is answered as
   whoever is signed in. So is a live view that opens itself again, as it does when a session ends: give
   it `fetchAsMe`. Only `logout()` is sent again for whoever is signed in now, as it
   is about this browser.

   **`change(url, init)`** is `fetch` for a change to [your own backend](integration.md#your-own-backend),
   behind krm-foyer's [check](auth-check.md). It adds the same proof, and sends once more by the same rule. The
   proof never leaves the origin: a URL elsewhere is an error before anything is sent, and a redirect to
   elsewhere fails. It takes a string or a `URL`, and no `Request`. Nor does it take a stream as the body: that can be read only
   once, and the change may have to be sent again.

   **`fetchAsMe(url, init)`** is `fetch` for a [live view](integration.md#following-along), or for any read that must
   be of the page's person. It asks who is signed in, before and after, and hands the answer over only if
   the same session of that person was there both times. With nobody or somebody else signed in, the
   answer is a 401 without a body. When it cannot know, it throws, and a live view tries again. It closes
   every answer that it does not hand over.

   `sessions()` gives the [list of sessions](design.md#your-own-sessions) as `{sessions, more}`, with
   `clients` too, the other programs, where the API server [asks about tokens](token-webhook.md). And
   `logoutEverywhere(next)` ends them all. Both work where `session()` says
   `sessionsRecorded: true`. When krm-foyer cannot say that every session has ended,
   `logoutEverywhere` is an error and the page stays, so that the user can try again. If this browser
   turns out to have no session, it goes to `next`, with `{confirmed: false}`. While krm-foyer cannot
   say who is signed in, `logout` goes to `/auth/sessions`, where signing out works.
   `requireSession()` sends a signed-out page to login, for deployments whose ingress
   cannot run the [login gate](auth-check.md).
   Every application needs these, and they are easy to get subtly wrong. Its tests run
   under `node --test` ([foyer.test.js](../internal/pages/foyer.test.js)), with no npm
   packages. There is no npm package until someone needs one outside a krm-foyer origin.
3. **[`examples/hello/`](../examples/hello)** (exists): one HTML file, one script and a
   stylesheet, with no bundler and no backend of its own. It signs in, lists, creates and
   edits Notes (a small custom resource) through `/k8s`, follows them live through
   `/stream` with krm-stream's browser library (one file, vendored), and shows
   Kubernetes' 403 and 409 answers as they are. A Gateway API front door (Envoy Gateway) routes `/` to a file server
   for it and krm-foyer's prefixes to krm-foyer, on one origin, and `kubectl
   port-forward` brings it to the browser. `task demo` starts it in a disposable cluster,
   and the e2e suite's browser specs drive it in Chromium.
4. **[`examples/environments/`](../examples/environments)** (exists): the same, for work that
   takes time. A request, an operator that answers it, and a page that follows it with a
   native watch. The [integration guide](integration.md) explains what both examples do.

The start page and the auth pages came first, because the OIDC work needed them anyway.
The routing recipes come with the ingress work.

## The helper in TypeScript

krm-foyer serves the helper's types beside it, at `/_foyer/foyer.d.ts`
([source](../internal/pages/assets/foyer.d.ts)). They are of the same version as the helper, and a
[test](../internal/pages/foyer.types.test.js) fails when the two differ. Put a copy in your
repository, and take a new one when you upgrade krm-foyer:

```bash
curl -fsS https://app.example.com/_foyer/foyer.d.ts -o src/foyer.d.ts
```

Without a krm-foyer at hand, the same file is in this repository, at the tag of the release. Then tell
TypeScript, in `tsconfig.json`, that it describes what the page imports:

```json
{
  "compilerOptions": {
    "paths": { "/_foyer/foyer.js": ["./src/foyer.d.ts"] }
  },
  "include": ["src"]
}
```

The page imports the helper from krm-foyer, and never has a copy of its own: `import { k8s } from
'/_foyer/foyer.js'`. A bundler must leave that import alone. In Vite it takes a few lines in
`vite.config.ts`, which hold for the dev server and for the build:

```ts
plugins: [{
  name: 'krm-foyer',
  enforce: 'pre',
  resolveId: (id) => (id.startsWith('/_foyer/') ? { id, external: true } : null),
}],
```

The dev server also has to [pass `/_foyer/` on](integration.md#during-development-a-dev-server-proxy) to
a krm-foyer.

- **`outcome` is a union of its exact values.** A `switch` in a function with a return type does not
  compile when it misses one. So a new copy of the types shows where your page does not handle a new outcome.
- **`k8s<NoteList>(path)` says what you expect.** Nothing checks that it is what came. `object` has that
  type only with the outcome `ok`, and can be `null` even then, for an answer that is not JSON.
- **What the helper throws** after an answer is a `FoyerError`, with the `status` and krm-foyer's `reason`.

## Revisit when

- Two adopters write the same page themselves. That is a sign it belongs in the service.
- The helper grows past the session and the proof every request needs. Then it belongs
  in its own package, or in krm-stream.

Looked at (2026-10-02): no published Kubernetes client fits as the helper's transport, so
the helper stays its own, small and without dependencies. The libraries checked, and
what each is good for, are in [alternatives](alternatives.md#instead-of-the-browser-helper).

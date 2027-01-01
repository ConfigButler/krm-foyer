# Building a page on krm-foyer

For frontend developers: the answers you will get, what each means, and what to do with it.
It assumes a page on krm-foyer's origin that uses the [browser helper](frontend.md#getting-started-quickly)
and [krm-stream](https://github.com/ConfigButler/krm-stream)'s browser library. Two small
examples put all of it to work, and are made to be copied:

| Example | Shows |
| --- | --- |
| [hello](../examples/hello) | Editing: drafts, conflicts and conditional saves, live through `/stream` |
| [environments](../examples/environments) | Asking: work that takes time, a create whose answer was lost, a form kept across signing in, live through a native watch |

## What a request can answer

`k8s(path, options)` sends one request to the Kubernetes API and tells you what came back.
Kubernetes' answers reach you as they are, and nothing Kubernetes answered is retried.

| `outcome` | Status | It means | Do |
| --- | --- | --- | --- |
| `ok` | 2xx | Kubernetes did it. For a create, that the object is stored, and [no more](#work-that-takes-time) | Go on |
| `signed-out` | 401, from krm-foyer | The session ended | Keep [what was typed](#signing-out-with-something-typed), offer to sign in |
| `not-known-here` | 401, from the cluster | The session goes on, but this cluster does not accept its token | Say so. Do not send the user to the login: most likely they come back to the same 401 |
| `refused` | 403 | This user may not do this. Asking again changes nothing | Show `message`; it names the user, the verb and the resource |
| `missing` | 404 | No such object, or no such resource in this cluster | |
| `conflict` | 409 | The object is not what you thought: it changed since you read it, or the name is taken | [Look, then let the user decide](#saving-an-edit) |
| `invalid` | 422 | The object breaks the resource's own rules | Show `message`; it names the field |
| `error` | Any other | See `status`. 429 is a limit, krm-foyer's or Kubernetes': wait. A 503 is never a sign-out: keep the page, and try again in a moment. For a change, a 5xx [does not say whether it happened](#when-no-answer-comes) | |
| It throws | None | The connection failed. For a change, [nobody told you whether it happened](#when-no-answer-comes) | |

**403 and 409 are opposites.** A 403 is about the user and will be the same in a minute. A 409
is about the object, and the same user can succeed as soon as they have seen what changed.
Never show one as the other, and never answer either by sending the same thing again.

**A 403 can come from krm-foyer too**, when a change has no CSRF proof. The helper sends the
proof, so you will meet this only with a `fetch` of your own. Such answers carry a
`Krm-Foyer-Interruption` header ([interruptions](design.md#interruptions)).

**Whose 401 it was is in the same header.** krm-foyer's own 401 has it and the cluster's never
does, which is how the helper tells `signed-out` from `not-known-here`. With [several
clusters](clusters.md) the second is ordinary: one of them does not trust this login, and the
others go on working. An ingress that answers `/k8s` with a 401 of its own, without the header,
reads as `not-known-here`. None of the [recipes](auth-check.md#recipes) does that.

**An empty list means that there is nothing.** Kubernetes does not leave out what a user may
not see: it lists everything asked for, or refuses the whole list with a 403. So "no notes
yet" is safe to say after an empty 200, and "you have no access" never is. A list
narrowed by a selector is empty when nothing matches.

To find out why a user is refused, send them to `/_foyer/access`, or link to a namespace's
answer with `/_foyer/access?namespace=shop` ([what may I do](design.md#what-may-i-do)).
`/auth/whoami` shows the name Kubernetes has for them, which is often not their email. To
hide a button that would only produce a 403, ask Kubernetes with a SelfSubjectAccessReview
through `k8s()`. That is a courtesy to the user; the refusal itself is still Kubernetes'.

## Saving an edit

Send only what the user changed, on the version they were looking at:

```js
const { uid, resourceVersion, patch } = store.captureSave(id);
const saved = await k8s(path, { method: 'PATCH', contentType: 'application/merge-patch+json',
  body: { ...patch, metadata: { ...patch.metadata, uid, resourceVersion } } });
```

- The `resourceVersion` makes the save conditional: if anyone changed the object in the
  meantime, the answer is a 409 and nothing is overwritten. Without it, the last writer wins
  and nobody is told.
- The `uid` does the same for an object that was deleted and made again under its name.
- After a 409, catch up, show what is there now beside what the user typed, and let them
  save again. **Do not fetch the newest version and resend on your own**: that is how a
  change somebody else made disappears.
- Adopt nothing from the answer to a save. The saved object arrives through the live view
  like any other change, in order.

## When no answer comes

A connection can break after the request arrived and before the answer came back. A 502, 503 or
504 from anything on the way can hide the same. The change was made, or it was not, and the
page cannot tell. So it must not say "failed", and must not quietly send it again.

- **A create under a name you chose** can be looked up, and sent again safely: Kubernetes
  stores one object of a name. A 404 says that it is not there now, not that it never will
  be: the first request can still be on its way. A 409 on the second try means that something of that name is
  there, so read it, and compare it with what was asked. The environments example does this.
- **Never use `generateName` for something that must not happen twice.** Every attempt makes a
  new object, and you have no name to look up.
- **A conditional save** can be sent again as it is. If the first one arrived, the second is
  a 409, and the live view shows the text already saved.
- **A delete** can be sent again with the `uid` as its precondition. A 404 then means
  that it is gone, and a 409 that another object has the name now.
- When the lookup gets no answer either, say that you do not know, and keep what was typed.

## Work that takes time

A 201 says that the request is stored. Whatever is to be done about it is done later, by a
controller, which reports in the object's `status`. Show each of these as what it is:

| Seen in the object | Say |
| --- | --- |
| Nothing about it in `status` yet | Received. Nobody has decided; perhaps nobody is running |
| A condition that it was accepted, none about the outcome | Under way |
| A condition that it was not accepted | Rejected, with the condition's `message` |
| A condition that the work failed | Failed, which is not the same as rejected: another try may work |
| A condition that it is ready | Ready, and where to go |

What the conditions are called is the resource's to define. Three rules hold for all of them:

- **Decide by `status` and `reason`, show `message`.** The `reason` is a word meant for
  programs and stays the same; the `message` is a sentence meant for people and may change.
- **An absent condition, or one that is `Unknown`, is "not known yet"**, never "no".
- **For an object whose `spec` can change, check that the status is about this `spec`.**
  `metadata.generation` goes up when the `spec` changes, and a controller copies the one it
  looked at into `observedGeneration`. While that is lower, the status is about an older
  `spec`: show "being updated", not "ready".

`generation` is not `resourceVersion`. The first counts changes to what is wanted. The second
changes on every write, the controller's own to `status` included. Use `resourceVersion` for
saves, `generation` to judge a status, and never compare one with the other.

## Following along

[Watches](watches.md) helps to choose between a stream (`connectResourceStream`) and a native
watch (`connectNativeWatch`). To a page they look the same: the events go into the same store,
and the connection has the same states.

| `state.status` | Say |
| --- | --- |
| `connecting`, `syncing` | Loading. Before the first snapshot is complete, an empty list does not mean anything yet |
| `live` | Live |
| `retrying` | Reconnecting. What is shown may be old; the state has `retryInMs` |
| `exhausted` | Disconnected: it gave up after a number of tries. Offer to try again |
| `terminal` | Stopped: trying again would get the same answer. `onError` said why |
| `closed` | Nothing: the page closed it itself |

`onError(code, message, terminal)` reports what went wrong. When `terminal` is false, the
connection recovers on its own and there is nothing to do. When it is true:

| `code` | It means |
| --- | --- |
| `UNAUTHENTICATED` | The session ended, or the cluster does not accept its token. The code is the same for both, so ask the helper's `session()`: `signed-out` when it says so, and otherwise `not-known-here` |
| `FORBIDDEN` | The user may not follow this, or no longer. Access is [checked again](bounds.md#the-recheck) while the view is open, so this can come at any moment |
| `SCOPE_INVALID` | A stream only: the page asked for something that is not there, by a mistake in the page or because the resource is not installed |
| `INTERNAL` | From a stream: something is wrong on the server; its log says what. From a native watch: any other refusal by Kubernetes, a resource that is not there (404) included, so show the `message` first |

**A broken connection says nothing about the work.** The controller goes on without the page.
Show that progress is unknown for the moment, not that it failed. Also attach
`connection.closed.catch(...)`: an exception in your own rendering stops the connection, and
is reported there.

## Which krm-stream library fits

The page's half of krm-stream is yours to pick, and krm-foyer's half comes with its release.
They need not be the same version.

| krm-stream in this krm-foyer | The oldest `@configbutler/krm-stream` it is tested with |
| --- | --- |
| 0.12.0 | 0.8.0 |

The release notes name both for each release. The e2e suite runs the hello example on the oldest
one: a snapshot, changes, a conflict, a save, a native watch, and the end of the session. Versions in
between are expected to work and are not run. 0.8.0 is the first with `connectNativeWatch`. When
the oldest version moves up, the release says so.

A page stays open while krm-foyer is upgraded, so an old library meets a new krm-foyer whatever
you pin. The stream's path has the protocol's version in it, and the library ignores what it does not know.

## Signing out with something typed

Sessions end on their own: a session lasts no longer than its ID token, and it is
[not renewed](live-access.md#part-2-refresh) today. Signing in is a page load, which clears
everything the page held in memory. So:

- Do not send the user to the issuer the moment a request says `signed-out`. Say so, keep the
  page as it is, and let them press the button.
- Before that, put what was typed in `sessionStorage`, with the Kubernetes name of the user it
  belongs to. After signing in, restore it only for that same user, and otherwise throw it away:
  the next person at this browser may be somebody else.
- Remove it once it is sent, and when the user signs out on purpose. Leave what was typed
  while the request was on its way.
- A browser can refuse storage, and what is in it can be broken. Catch both: that costs the
  draft, and must not stop the page.
- Restoring an **edit** needs the `resourceVersion` it was made on too, so that a save after
  the break is as conditional as one before it. krm-stream's store cannot take a draft back
  yet, so the hello example loses unsaved edits here.
- Never store what should not be read from the page: anything in `sessionStorage` is
  readable by every script on the origin.

`/auth/session` has the end of the session in `expiresAt`, for a page that wants to warn first.

## Signing out

`logout()` of the helper ends the session in this browser. Where `session()` says
`sessionsRecorded: true`, people can also sign out everywhere. There are two ways to offer that:

- **Link to `/auth/sessions`,** krm-foyer's own page. It lists where the user is signed in, and
  has both buttons. The hello example does this.
- **Build it into your page** with `sessions()` and `logoutEverywhere()`. The environments example
  does this. Catch the error. With the `reason` `CSRFProofRequired` nothing was ended: somebody else
  has signed in in this browser since. Any other means that it is not confirmed: say that, and neither
  that it is done nor that it is not. A krm-foyer from before this call does not export it, and a page
  that imports it does not start there. So upgrade krm-foyer first.

`session()` is an error with the `status` 503 while krm-foyer cannot say who is signed in. Show a link
to `/auth/sessions` then: people can sign out there all the same. Both examples do this.

## During development: a dev-server proxy

A frontend's development loop is its dev server, with hot reload. The dev server takes the
ingress's place: it serves the application's files, and proxies krm-foyer's four prefixes
to a krm-foyer on a local cluster, `task demo`'s for example. The browser still sees one
origin, so cookies and CSRF work as they do in production, with nothing mocked.

The one rule: **the browser's origin is krm-foyer's public URL.** The session cookie is
`__Host-` and `Secure`, the login comes back to `<public URL>/auth/callback`, and a write
needs an `Origin` equal to the public URL. A dev server on another origin breaks all
three, and rewriting `Origin` in the proxy to make writes pass would hide exactly the
bugs the loop should show. So the dev server takes the front door's address:
`https://foyer.localhost:8443`, `task demo`'s public URL, with the fixture's certificate
for that name (import `.e2e/ca.crt` into the browser, as for `task demo`).

```ts
// vite.config.ts: the application's files from Vite, krm-foyer's prefixes from the
// task demo cluster, all on https://foyer.localhost:8443.
import { readFileSync } from 'node:fs'
import { Agent } from 'node:https'
import { defineConfig } from 'vite'

const e2e = '../krm-foyer/.e2e' // a krm-foyer checkout after `task demo`
// FOYER_ADDR is krm-foyer's NodePort on the k3d node, reachable from where task demo
// ran; the front door is not used.
const addr = /^FOYER_ADDR=(.*)$/m.exec(readFileSync(`${e2e}/foyer-env`, 'utf8'))![1]
const foyer = {
  target: `https://${addr}`,
  // Verify krm-foyer by the name its certificate holds, against the fixture CA.
  agent: new Agent({ ca: readFileSync(`${e2e}/ca.crt`), servername: 'foyer.localhost' }),
  secure: true,
  // The browser's own Host, Origin and Cookie go through unchanged.
  changeOrigin: false,
}

export default defineConfig({
  server: {
    host: 'foyer.localhost',
    port: 8443,
    strictPort: true,
    https: { cert: readFileSync(`${e2e}/foyer/tls.crt`), key: readFileSync(`${e2e}/foyer/tls.key`) },
    proxy: { '/auth/': foyer, '/k8s/': foyer, '/stream/': foyer, '/_foyer/': foyer },
  },
})
```

Before starting Vite, stop the port-forward that puts the front door on that port:
`pkill -f 'kubectl port-forward .*svc/front-door '` (`test/e2e/cluster/port-forward.sh`
brings it back). Dex stays on its own forward at `https://dex.localhost:5556`.

What this leaves the application to decide is whether its own backend mock goes. Under
krm-foyer, `/k8s` and `/stream` are the real API server, so a mock of Kubernetes is no
longer needed for the loop. What remains to mock is the application's domain backend, if
it has one, and it sees the same `Krm-Foyer-Identity` only when something asks
`/auth/check` for it, which a dev server does not. Proxy it with a fixed identity
header in development, or run it behind a [gateway that asks the check](auth-check.md#recipes).

This recipe is written from the fixture's facts (its public URL, certificate and
NodePort), but the e2e suite does not run Vite.

## Text from the cluster

Other people write what you show. Put it in `textContent` or `value`, never into HTML: a script
that runs on this origin acts as the signed-in user, for everything that user may do in
Kubernetes. Serve the page with a Content-Security-Policy that allows scripts from your own
origin only, as both examples are.

Check names before you put them into a path. `k8s()` and `apiURL()` refuse a path whose
segments a browser would rewrite (`..`), and `encodeURIComponent` takes care of the rest.

## Browsers

The end-to-end tests drive Chromium, and only Chromium. The helper and krm-stream's library
use `fetch`, readable streams and ES modules, which current Firefox and Safari have too, but
nothing here tests them.

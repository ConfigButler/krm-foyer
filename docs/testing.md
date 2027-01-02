# How krm-foyer is tested

krm-foyer sits between browsers and a cluster, and its main promise is a negative one:
**it does not invent authentication or authorization.** Dex, or whichever issuer is
configured, says who the user is. The API server says what that user may do. krm-foyer
carries the user's credential for API calls and per-user watches. Shared watches
use an explicit service identity, with API-server reviews for every subscriber. This document
describes how the tests prove that.

## What has to be proved

| Claim | What would break it | How the suite catches it |
| --- | --- | --- |
| Identity comes from the issuer | krm-foyer asserting a user name, impersonating, or accepting a token issued to another client | The audit log names the user and shows no impersonation; tokens for other clients are rejected |
| Permission comes from Kubernetes | krm-foyer granting access itself or reusing a decision beyond its subject, scope or lifetime | Proxied requests match direct answers and see RoleBinding changes on the next request; shared streams test exact decision keys and bounded rechecks |
| No service-account fallback | A request without a usable user credential being sent with krm-foyer's own identity | The e2e deployment gives krm-foyer's service account cluster-admin, so a fallback turns a 403 into a 200 |
| One parse of each path | A path krm-foyer reads one way and Kubernetes another | Non-canonical paths are rejected; fuzzing shows the path forwarded is byte-for-byte the path received |
| The credential stays on the server | A token or session ID in a response body, header, page or log line | Every response and log line is scanned for every token involved, with refreshed credentials to be added when refresh exists |

## Four techniques

**Differential answers.** The suite logs in to Dex as a user and keeps that user's own
token. For any request, it asks the API server directly with that token and then asks
krm-foyer with that user's session. Status code, content type and body must be the same,
for successes as much as for refusals: transparent answers are the promise, and an empty
or altered object would break it as surely as a wrong status. Only what the API server
generates afresh for each request is set aside, and named: a list's `resourceVersion`,
and on a write the new object's `uid`, `creationTimestamp`, `resourceVersion`,
`managedFields` times and generated name. A SelfSubjectReview also names the token it was
asked with (the `credential-id` extra, from the token's `jti`, and when it was issued), and the suite's
token and the session's come from two logins. So each answer must name its own token first, and then
those two are set aside. The ID must also equal the one in the audit event of the same request. If krm-foyer made
any decision of its own, or changed what it passed on, the two would differ. This one
technique covers most of "does not invent authorization", and it needs no list of expected
answers to maintain: the API server supplies the expected answer.

**The audit log as witness.** The fixture's API server writes an audit log. krm-foyer can
influence what it sends, but not what the API server writes down, so the log settles
whose credential a request used. Each request the suite makes carries a unique
User-Agent, which finds its audit event.

**A bait service account.** In the e2e deployment, krm-foyer's own service account is
cluster-admin. This makes the most dangerous bug the loudest one: a fallback would turn
a refusal into success.

**Token scan.** No response the suite received from krm-foyer, and no line krm-foyer
logged, may contain a token, a client secret or a session ID. The scan runs as a spec and
again after the whole suite. It looks for every token the suite obtained, exactly, and for
anything shaped like a JWT. The second covers the tokens krm-foyer holds and never showed
the suite: the ID tokens it got by redeeming codes, and its own service-account token.
krm-foyer holds no refresh token yet, since it asks for no `offline_access`. When refresh
arrives, the scan must also inspect stored credentials for opaque refresh tokens no
pattern can find. The session cookie holds the ID token sealed, so it is scanned as well,
as set and as decoded: no Set-Cookie is exempt.

A session ID has exactly one place it belongs: the `Set-Cookie` header that issues it,
on the login callback and wherever the ID is rotated. The scan allows the ID there, and
only as the value of krm-foyer's own session cookie. A session ID anywhere else in that
response, in any other response, or in a log line still fails the run.

## The layers

| Layer | Runs with | What it covers |
| --- | --- | --- |
| Unit | `task test` (`go test -race ./...`) | Path checking, header handling, upstream response rules, session and cookie rules, page rendering. Fast and exhaustive |
| e2e | `task test-e2e` | A real API server trusting a real Dex, and krm-foyer deployed in the cluster in front of it. The fixture's own specs validate the fixture; the `foyer` specs prove the claims above |
| Sessions | `task test-e2e-sessions` (label `sessions`) | krm-foyer on two pods with its [sessions in Valkey](session-store.md): a logout at one pod ends the session at every pod, for a copied cookie too, and a Valkey that is stopped, restarted, emptied, damaged or takes no writes |
| kcp | `task test-e2e-kcp` (label `kcp`) | krm-foyer in front of a real kcp: many customers' workspaces at one address, and nothing from the ones a person may not enter. [Its scenarios](kcp.md#the-scenarios) |
| Webhook | `task test-e2e-webhook` (label `webhook`) | Signing out ends the token [at the API server too](token-webhook.md), on Kubernetes and on kcp, with either asking krm-foyer. krm-foyer and Valkey stopped, hanging and emptied |
| Recheck | `task test-e2e-recheck` (label `recheck`) | [A call to check what is open now](live-access.md#a-call-to-check-now), on two pods, with Kubernetes and with kcp: lost access ends what is open at the other pod within two seconds |
| Rehearsal | `task test-e2e-rehearsal` (label `rehearsal`) | 1800 streams of 200 people on one krm-foyer, and what they [measured](bounds.md#measured-the-rehearsal) |
| Browser | `task test-e2e` (label `browser`) | The [examples](../examples) in Chromium, through the front door: Dex's own login form, a 409, a 403, logout, a create whose answer is lost, and no credential within the page's reach. Only for what a Go HTTP client cannot show |

All of them run in `task verify` and in CI. The sessions, kcp and webhook specs and the rehearsal are each a CI job
of their own, on a cluster of its own. The recheck specs follow the kcp ones, in the same job and cluster.

### Unit tests

These use the standard library `testing` package, with table tests. Most boundary
bugs are here, where they are cheap to find:

- **Path checking** ([internal/proxy](../internal/proxy)) is a pure function: a path in, the upstream path or a refusal out.
  The table covers [path hygiene](design.md#access): encoded slashes, `..`, repeated
  slashes and needless percent-encoding are all rejected. The fuzz property: for any path
  accepted, the path sent upstream is byte-for-byte the path received, minus `/k8s`.
  With an API server at a path, two more: no accepted request leaves that path, and the
  proxy and client-go write it as the same bytes.
  That is the
  [one-parser rule](ingress-decisions.md#why-routing-by-path-is-safe-when-forward-auth-is-not)
  in test form.
- **The proxy** runs against an `httptest` server standing in for the API server,
  which records what reached it. That shows what e2e cannot see directly: the browser's
  `Authorization`, `Impersonate-*` and cookie headers never arrive, and the user's token
  always does. Each test that matters runs over HTTP/1.1 and HTTP/2 to the API server.
- **The upstream response check** is fuzzed from the browser's side: whatever the
  upstream sends, an approved response has only allowlisted headers, no encoding, and a
  single content type that a browser cannot read as anything but an allowed one. The
  property is written independently of the check, so it can catch the check's own
  blind spots, such as a repeated `Content-Type` field.
- **Interruption pages**: table-driven tests exercise proxy interruptions as
  code and as browser navigations, checking that the status is the same. Rate,
  concurrency, size and stream-method refusals also have tests in their own suites;
  the roadmap retains a full contract-to-test audit as unfinished work. A
  `fetch`, an iframe, another method, a capitalized or repeated `Sec-Fetch-Dest` and
  `Accept: text/html` alone all get JSON, and the API server's own 401, 403, 404, 409,
  422, 429, 500 and 503 reach a navigation unchanged.
- **Sessions** ([internal/session](../internal/session)): a new session at every login (a
  planted cookie is never adopted), absolute and token expiry decided by krm-foyer's
  clock, before and after a restart, and a lower timeout applying to cookies already
  issued. Every bit of a cookie is flipped, and each is no session; so is every way of
  presenting other than exactly one cookie that opens: another version, key, name or
  spelling, a short or a long one, and a payload sealed with the right key that is not a
  whole session. A restart with the same keys keeps the session, its CSRF token and its
  end; rotation keeps it in every step and ends it when its key goes. Logout and a
  new login end the open responses of that session, and of no other, while a copy of
  the cookie stays a session: the tests record that limit rather than hide it. A session
  too large for its cookie is refused before a cookie is set.
- **Sessions in Valkey** ([internal/sessionstore](../internal/sessionstore),
  [internal/session](../internal/session/records_test.go)), against
  [miniredis](https://github.com/alicebob/miniredis), a stand-in written in Go, on a clock the test
  moves. Two processes share it, each through a proxy that the test breaks, holds or repairs. A
  logout, or a new login, at either ends the cookie and its copies at both, at once. A request never
  takes an answer that was asked for before it, so it cannot miss a logout that is complete; the open
  responses of one session do share one. Every row of [the table for a Valkey that is
  down](design.md#sessions-in-valkey) is a test, and so are a Valkey that hangs, one whose answer is lost
  after it did the work, one that lost its data, a process that alone is cut off, and a logout that
  waits while the process stops. One that answers and refuses writes, with Valkey's own errors,
  takes nothing from anybody who is signed in, and nor do more requests than there are connections.
  Connections that were idle and lead nowhere, as when Valkey's node is lost, cost nobody their login
  or logout. Only a login whose connection goes silent while it is written fails, and is to be repeated.
  That the two attempts come from ports far apart is a test; what a node does with such ports after an
  outage was measured by hand. A
  Valkey that is slow has all the time it may take, and one lost answer does not pass for a Valkey that
  is down; one that stops answering does within about a second, however many go on asking.
  What a logout confirms is a table: a session, a copy, an expired one, a cookie sealed with
  another key, none at all, hundreds. Of
  the records: one that was changed at any byte, sealed by another key, moved to another session,
  person or prefix, or replaced by another type or by megabytes does not open, and a session needs
  both its record and its place in the index. An index of another type keeps nobody from signing out
  or in. Nothing stored holds the token, the cookie, the session's ID, the CSRF token,
  the email address, the subject or the `User-Agent`. miniredis knows no users, no persistence, and
  not how Valkey treats a command it may not run; the e2e suite covers those on the real one.
- **Login parameters and identity** ([internal/auth](../internal/auth),
  [internal/stream](../internal/stream)): the same code forwards two issuers'
  differently named parameters, defaults and values with spaces, `&`, `=`, `%` and
  non-ASCII intact; every way past the configuration, krm-foyer's own parameters among
  them, is the same 400 before any login starts, with the value neither shown nor logged;
  a retry link repeats a listed choice and never a free hint. Session claims come from
  the verified token in a fixed shape, and a requested connector never becomes the
  session's. `/auth/whoami` sends one SelfSubjectReview with the user's token alone,
  passes the API server's refusals on, fails closed on errors, empty answers and
  redirects, and never forwards a browser's identity headers. End to end, Dex receives a
  link's approved options, and the attribution extras appear in `/auth/whoami`, the audit
  event and the admission request of an accepted write, whatever the browser claims.
- **The access page** ([internal/access](../internal/access)): each question reaches the API
  server exactly as the form has it, with the user's token alone. Only its yes is a yes: a
  denial wins, an authorizer that failed is no answer, and a refusal, a failure or a redirect
  is never an empty list. A value that is no name, or given twice, asks nothing, and nothing
  from the query or the API server becomes markup. End to end, what the page says is what ten
  requests get, for a user with grants and one without, before and after a RoleBinding goes.
  With two clusters, the one that is named is asked, and a grant on the other is worth nothing. An
  answer stands when the list of rules beside it is refused or fails.
- **Open responses end with their session** ([internal/proxy](../internal/proxy)), over
  every pair of HTTP/1.1 and HTTP/2 towards the browser and towards the API server: when
  the session ends, the browser's response is aborted, never ended cleanly, and the
  request to the API server is cancelled. So is a response whose session ends before
  the API server answers, one whose session check hangs, and one whose browser has
  stopped reading; a live session's response is never touched. The same holds for a
  response open longer than its duration.
- **Concurrency bounds** ([internal/proxy](../internal/proxy)): a request past a
  session's or the replica's limit gets a 429 naming the bound and never reaches the
  API server, and every way a request can end (complete, the browser leaving, the
  session ending, its duration up, an answer held back, a dropped connection) gives its
  slot back.
- **The request rate** ([internal/proxy](../internal/proxy)), against a clock the test
  moves: past a session's burst, a 429 with `Retry-After` (the wait rounded up to whole
  seconds, in both forms) that never reaches the API server. Its property
  ([internal/gate](../internal/gate)) is stated from outside the bucket and checked over
  random request times: in any stretch of time a
  session gets at most its burst plus the rate times the stretch let through, and a
  session that never sends faster than the rate is never refused.
- **The response-byte bound** ([internal/proxy](../internal/proxy)) counts decoded bytes,
  exactly: *L* − 1 and *L* bytes pass whole, *L* + 1 gets a 502 when its length is
  known and is cut short after exactly *L* bytes when it is gzip-encoded, over HTTP/1.1
  and HTTP/2. A gzip stream of zeros that would expand without end is stopped at the
  bound and cancelled at the API server. The property is checked from the browser's
  side over random sizes, chunkings and encodings: a response that ends cleanly is
  complete and within the bound, and none ever delivers more.
- **Streams** ([internal/stream](../internal/stream)) run krm-stream's gateway against an
  `httptest` API server that answers a streaming list. A stream opens its watch with
  its own session's token and nothing the browser sent but its `User-Agent`, twenty
  streams of two sessions open at once included; without a session it is krm-foyer's
  401 and reaches nothing; a method other than `GET` is krm-foyer's 405. The upstream is
  pinned and verified. Scopes the gateway will not serve (an API-server address, a
  token, another target, a malformed name) end with a terminal refusal before anything
  is sent. Kubernetes' 403, 401 and 404 keep their meaning, with no address inside the
  cluster in what the browser reads. A stream whose session ends is aborted and its watch
  cancelled, even where no write deadline can be set. A redirect from the API server is
  not followed, to another https server or to plain http, so the token goes nowhere
  else. A 401 or 403 on an open watch ends the stream as it does at opening. A failure
  that may pass (a 503 or 429 at opening, a 500 or 429 on an open watch) ends the stream
  with a non-terminal `UPSTREAM_UNAVAILABLE` and the API server's hint, after one
  attempt in these fixtures: they put the hint in the `Status`, not a `Retry-After`
  header that client-go would retry internally. The browser's client retries through
  the gate. A watch that ends before its
  snapshot or hardly after it, or with a 410 right after it, is opened once more and
  then ends the stream the same way, after two attempts and never more. What the API server wrote when it failed,
  the token it echoed among it, reaches neither the browser nor the log, and an ended
  stream leaves no goroutine behind while the API server is still sending. Streams count against limits of
  their own, not the request limits, but draw on the same request rate; the streams
  open and the watches they hold at the API server are counted, and counted out again
  when a stream ends. A watch the API server ends, or ends with 410 Gone, is opened
  again on the same stream, as the user, with a fresh snapshot of what changed in
  between, and without the wait or the warning of a failure. Each was seen to fail against a
  build broken on purpose.
- **The recheck** ([internal/recheck](../internal/recheck), and the tests named
  `recheck_test.go` in [internal/proxy](../internal/proxy/recheck_test.go) and
  [internal/stream](../internal/stream/recheck_test.go)), against an `httptest` API server
  that answers SelfSubjectAccessReviews. A native watch, a followed log, a slow list and a
  per-user stream each end once the API server says no, and once it gives no answer: an
  error, a timeout, a refused review, a redirect. Each question carries that user's own
  token, and names what the API server was asked for at opening
  ([question_test.go](../internal/proxy/question_test.go) lists the paths and selectors).
  An answer is never reused for another token, API server, verb, resource, name or
  selector. Nothing is asked before the first interval, nor about writes and discovery.
  Thirty builds broken on purpose, one for each part of the key and each fail-closed branch
  among them, each failed. Reading a path as the API server does was also compared with
  Kubernetes' own `RequestInfoFactory`, once and by hand (2026-12-24): 2.5 million fuzzed
  requests, no difference.
- **The call to check now** ([internal/checknow](../internal/checknow), and the tests of it beside those of
  the recheck). What is no call is refused: a field that is empty, `null`, unknown, there twice, or not what Go reads in it. So is half a
  call that never comes to its end.
  A name matches exactly one person, and an answer whose user nobody knows yet is checked at every call. An
  answer that is being opened, or that is being asked about already, is asked about once more, and nothing
  from before the call is reused. Calls every 20 milliseconds, about nobody or about everybody, end no shared stream and keep to their share
  of its identity's requests, while others are opened. Somebody who loses access with nothing open, and then
  opens a shared stream on an answer from before the call, loses that in time. If the API server's answer was not passed on yet, the browser gets a 403, or a 401 if it is the token that is refused, and not a
  connection that breaks, over HTTP/1.1 and HTTP/2. Crowds of calls and of open answers stay within their rates, and who is named does not wait for
  the others. Between pods: messages that are made up, changed, sent again, old, or taken from another deployment
  are refused, a Valkey that is down or hangs gives the 503 in time, and a pod that
  listens again checks everything. krm-foyer itself is started with real certificates, and lets in nobody without one of the callers' CA.
- **Shared watches** ([internal/stream](../internal/stream/shared_test.go)), against an
  `httptest` API server that also answers SelfSubjectReviews and SubjectAccessReviews.
  Six streams of two users on one scope are one watch, opened with the shared token, two
  reviews per user rather than per stream, and one change reaches all six; the last
  stream out closes the watch. A user RBAC refuses gets a terminal `FORBIDDEN` and none
  of the notes, though another user's stream holds the watch open, and the reviews ask
  about that user as the API server resolved them: username, UID, groups and extras. A
  grant taken away ends that user's stream at the next recheck, and the other stream
  carries on with the next change. A user's token goes with their SelfSubjectReview and
  their own watches alone, the shared token with the reviews and the shared watch alone,
  and the shared identity's name reaches no browser and no log. A token the API server
  does not take, reviews failing or answered without a decision, and the shared identity
  refused each end the stream without serving it. An authorizer that failed, even one that
  says denied because of it, ends the stream as one that may come back; its text reaches
  neither the browser nor the log, and the next stream asks again. A session ending closes its own
  streams and leaves the watch to the others. A browser that stops reading, with the
  buffers between full, cannot hold off the recheck of a revoked grant: the write
  timeout ends its stream within the bound. A shared watch stuck opening, before even
  its headers, holds up no other scope, and is cancelled at the API server once the
  stream that asked for it leaves, freeing its slot. Both failed before their fixes,
  as a review found them. Someone with the username of a user just allowed, but another
  UID, other groups or other extras, is asked about anew and refused, while the first one's
  next stream asks nothing. The reviews ask about no label selector, and a test fails if
  they start to. A rate-budget regression spends the shared identity's burst
  on two reviews and checks that opening its watch waits for the same budget to refill;
  client-go's built-in limiter alone does not throttle watch openings.
- **Upstream text in the log** ([internal/proxy](../internal/proxy),
  [internal/upstream](../internal/upstream)): an API server that echoes the token in a
  malformed response, a `Content-Type` or a `Location` never gets it into krm-foyer's
  log, which names failures by kind from a fixed set.
- **Login** ([internal/auth](../internal/auth)) runs against a fake issuer in the test
  that behaves like a strict one (PKCE enforced, codes single use) unless told to
  misbehave: a token for another audience or issuer, expired, signed by a stranger, with
  another nonce or none. A browser with a cookie jar walks each flow, including login
  CSRF (the attacker's callback in the victim's browser), replayed and malformed
  callbacks and an expired login. Every response that browser received, and every line
  krm-foyer logged, is then scanned for ID and access tokens, the client secret,
  authorization codes, PKCE verifiers and the session keys with those derived from them, and
  for session and login cookies outside the `Set-Cookie` that issues them. The fake issuer can also refuse a token request by echoing it, in
  each place an OAuth error has room for text, so the scan proves those refusals are
  logged by status and error code only. The proxy runs behind login as the binary wires it, so a
  refused request is shown never to reach the API server, and each session error,
  however wrapped, becomes one answer that is never RBAC's `Forbidden`. Dex is the e2e suite's issuer, for what a real login
  does; the fake issuer is for refusals Dex never causes.
- **Logins over several pods** ([transactions_test.go](../internal/auth/transactions_test.go))
  run as several krm-foyers behind one address, which share only their keys, and each request
  is sent to a chosen one. A login started on one finishes on another. Users sign in and work
  through a [key rotation](design.md#rotating-the-session-keys) while pods of two steps run
  side by side: no 401 and no failed login, with a session timeout longer than the ten minutes
  of a login and with a shorter one. On another pod than the login started on, none of these
  redeems a code: a session cookie under a login's name, a login sealed for another purpose,
  another name or with another deployment's key, an expired one, and one with any byte
  changed. A login cookie is no session either. A used callback with its cookie put back is
  refused by the issuer. Cookies of an unknown key are counted once on every route that reads
  them, and nothing else is counted. Builds broken on purpose each failed: a random key, the
  session's key, a name not sealed in, an expiry not checked, a counter that misses or counts
  twice.
- **People's own sessions** ([sessions_test.go](../internal/auth/sessions_test.go)): each person
  gets a list of their own sessions and of nobody else's, without anything that names a session.
  Signing out here ends one, and everywhere ends all of that person's at two krm-foyers that
  share a store. Attacks end nothing and show nothing: a form from another site, from a page
  without an origin or from nowhere; one without the token, with a wrong one, with that of another
  session, or with it in the query or a header; a token in the body of any other request; the cookie
  of an ended session; parameters that name somebody else; issuers and subjects that read the same
  once they are joined; and a `User-Agent` with markup or of 100 kB. With 1700 sessions the page
  shows 100 and says that there may be more, and everywhere ends them all. While the store is down, or
  without one, nothing is called done that is not, nor "not done" when that is not known. At a process
  that never saw the session, signing out here works then too, and the page tells whoever has the cookie
  nothing else. The [helper's tests](../internal/pages/foyer.test.js) sign somebody else in under an open
  page: nothing that the page asks for is done as that person, except signing out of this browser.
  They do so while a live view opens again too, in every order that matters: only an answer to the page's own person is used, and no other stays open.
  The [examples' test](../examples/examples.test.js) does so while the sign-out dialog counts.
- **The CSRF proof and other origins.** The helper's `change` takes a URL from the page. Its tests give it other
  sites in every spelling that a browser resolves to one (backslashes, tabs, `//`, a user name that looks like the
  host, another port or scheme, a `<base>`), a `Request`, and an object that names another URL the second time. Each is an error, with nothing sent.
  A change that an address without the check redirected to one with it, over real HTTP, is done once.
  In Chromium (labels `foyer` and `browser`) a redirect on the origin leads to another site that allows everything: a plain `fetch` takes the proof there, and `change` does not.
- **A page's change to its own backend** (labels `foyer` and `browser`), in Chromium, behind the nginx, Traefik and
  Envoy Gateway recipes: it goes through with the helper's proof, also after alice signed in again in another tab. It is never done
  as bob. A backend that answers in krm-foyer's words is asked once, and the page does not take it for krm-foyer.
  Without a browser, every location of the nginx recipes and every route of the Envoy Gateway ones is asked for the header, and two of
  Traefik's: krm-foyer's own arrives, and a backend's does not.
- **The helper's types** are compared with the helper by the TypeScript compiler, both ways: its exports, the number of
  parameters, the names of the options, the outcomes, and what `k8s` answers. A Go test compares the session and the list of sessions with what krm-foyer
  answers: each field, its type, and whether it can be missing. A page in TypeScript compiles under `strict` with the `tsconfig.json` that
  [the document](frontend.md#the-helper-in-typescript) gives, and uses each function. The types of the parameters, and of what
  the other functions return, are only what that page and the test write out: nothing derives them from the helper.
- **Return paths** are fuzzed against a model of how a browser resolves a `Location`
  (the WHATWG URL standard's leniencies: backslashes, stripped tabs, any number of
  leading slashes), not against the check itself: whatever is accepted stays on the
  origin.
- **The API path and its cluster names** are fuzzed in both directions: whatever is accepted is
  sent under the server's own path, with exactly the name the browser gave, and a URL built
  from the template is read back as the same name and path.
- **The token webhook** ([internal/tokenwebhook](../internal/tokenwebhook)) is fuzzed with whatever an API
  server, or somebody with its certificate, could send: every answer is a review that an API server can
  read, and none of them allows.
- **CSRF and same origin** are fuzzed with the rule stated from outside: a request is let
  through exactly when it is a `GET` or `HEAD`, or carries one proof field equal to the
  session's token and one `Origin` equal to the configured origin (or, with no `Origin`,
  one `Sec-Fetch-Site: same-origin`). Repeated fields, which `Header.Get` would read only
  the first of, are part of the input.

### e2e tests

The suite lives in [test/e2e](../test/e2e) behind the `e2e` build tag. It uses Ginkgo
and Gomega, like gitops-reverser's suite. It has two parts:

- **The fixture's API server** (label `fixture`) involves no krm-foyer code. It shows that
  the fixture tells the truth: a Dex user is identified by their email, and only when the
  issuer says that email is verified (`email_verified` absent, `false` or a string is
  refused); RBAC alone decides and follows grant changes; tokens for another client, or
  with claims rewritten after signing, are rejected; and the audit log names the user.
  Every refusal has a matching acceptance next to it, so a 401 cannot pass for the wrong
  reason. If these fail, nothing else in the suite means anything.
- **krm-foyer** (label `foyer`) is the list of claims. The suite signs in the way a
  person does: a cookie jar opens `/auth/login`, walks Dex's login form and comes back
  through the callback. Claims not built yet are pending specs, each made real in the
  change that implements it; `task test-e2e -- -v -ginkgo.v` lists them.
- **Mutation checks against the cluster.** A boundary spec is trusted once a build of
  krm-foyer that breaks the boundary on purpose, deployed into the fixture, makes it
  fail: a service-account fallback, a forwarded `Authorization` or `Impersonate-User`,
  the service account's token sent instead of the user's, an unchecked `state`. The
  impersonation spec first passed for the wrong reason (alice could not impersonate
  anyone, so a forwarded header was refused anyway); it now grants alice the right to
  impersonate bob, so a forwarded header would turn its 403 into a 200.
- **A replaced pod** (in the `foyer` label): a session and a login in progress both outlast an
  orderly restart and then a pod killed without warning. Each leaves a new pod, so the login
  finishes on another than it started on. A build whose login key was the process's own
  failed it.
- **Bounds and the session lifecycle** (in the `foyer` label) read krm-foyer's metrics
  from every pod, through the API server's pod proxy, as admin, and add them up. A native watch through `/k8s` is
  aborted when its session logs out and when it expires, and the audit log shows the API
  server completed it within a minute although it asked for `timeoutSeconds=600`: the
  cancellation reached the API server. The same is shown for a watch open longer than
  its duration, early in the session that then expires. Each was seen to fail against a build that did not cut the response. A
  session's third request while two watches are open gets krm-foyer's own 429 and never
  reaches the API server, which a build without the per-session check failed. So does a
  session sending faster than its rate, with `Retry-After`, which a build whose rate
  never refuses failed. A list the API server compresses to a few hundred bytes, but
  that decodes to 200 KiB, never passes the brief instance's 128 KiB bound as a complete
  answer, which a build without the byte bound failed.
- **The certificate** (in the `foyer` label) is renewed as a certificate manager does it: a
  new pair from the fixture's CA replaces the Secret, and a new connection is given it by every
  pod, the same pods with the same restart counts, while a stream and a native watch opened
  before go on to deliver a change. The metric names the new certificate's end. A build that
  read the files only at start failed it. The fixture's own pair is put back afterwards. Unit
  tests hold what must not be served (missing, cut off, swapped and mismatched pairs) against
  a directory laid out as the kubelet mounts a Secret, and look for the key in the log.
- **Every ingress** (in the `foyer` label) gets the same two specs: nothing in front,
  Traefik, nginx and Envoy Gateway. In the first, each request claims another address, in
  `Forwarded` and the `X-Forwarded-*` and `X-Original-*` headers. The login still names the
  configured redirect URI, a write from the configured origin is accepted, and one from the
  claimed address is refused and never reaches the API server. With another `Host` as well, the
  answers are the same, or the ingress has no route for it. In the second, a
  watch and a stream are given one change at a time, and each has to arrive within 5 seconds,
  before the next is made: an ingress that buffers would hold a small event back until more
  followed it. A krm-foyer that believed `X-Forwarded-Host` failed the first behind every ingress
  that passes the header on, and nginx with `proxy_buffering on` failed the second.
- **The guide to an existing Gateway** (in the `foyer` label) is
  [gateway-api.md](gateway-api.md), followed by
  [gateway-guide.sh](../test/e2e/cluster/gateway-guide.sh) with the document's own manifests and
  commands. A person signs in there, and a stream stays open past Envoy's 15 seconds. A route from
  another namespace for the same host is refused by the listener, and a pod other than the
  Gateway's gets no connection to krm-foyer, by the chart's own network policy.
- **The check behind Envoy** (in the `foyer` label) runs the two recipes of
  [auth-check.md](auth-check.md#recipes) as the document has them, on a real Envoy Gateway. A
  signed-out visitor returns from the login to the exact page, with the queries the nginx recipe
  is held to and with parameters named like the check's own options. A write reaches the backend
  with the session's CSRF proof, and is refused without it, from another origin, and when the
  browser claims in a header that it is a `GET`. A domain backend is given exactly whom
  `/auth/whoami` names, once, whatever identities the browser forges, and a page's backend, or a
  route that asks no check, is given none. With krm-foyer stopped, nothing gets through. Neither
  backend is sent the session cookie, and a control route without the recipe's filter shows that
  the browser did send it. A policy that expects another name on krm-foyer's certificate, or
  another CA, makes Envoy answer 503, and the API server never sees the request, while the same
  pod answers through a correct policy. Another pod that calls the domain backend directly, with
  an identity of its choosing, gets no answer, and did get one once the policy was removed; the
  same call to the file server, which no network policy guards, arrives and is believed. A unit test compares the form with the
  page appended with the query form, over hostile pages, methods and options: every answer is
  the same.
- **Streams** (in the `foyer` label), of ConfigMaps, which are not shared: bob streams
  the ConfigMaps RBAC lets him read, gets the
  snapshot and then a change made while he watches, and the audit log names bob, and
  nobody else, for every request of that stream. alice, with no grant, gets a terminal
  `FORBIDDEN` with Kubernetes' own message, and the audit log shows the API server
  refused alice herself. Without a session there is a 401 and no request at all. A
  build that opened watches with its service account, cluster-admin in the fixture,
  failed the first two. A stream open when its session logs out, or expires on the brief
  instance, is aborted within the session-check interval, and the audit log shows the
  API server completed its watch within a minute, though the gateway names no
  `timeoutSeconds`; opened again, it gets the 401. A build whose gateway ran on a
  context the gate could not cancel failed both. On the brief instance, a session with
  two streams open, its limit, may still open two native watches, and its third stream
  is krm-foyer's 429 and never reaches the API server; the build before stream limits
  failed it.
- **The recheck** (in the `foyer` label), on the brief instance, which asks every 2
  seconds. bob has native watches open in every spelling [bounds](bounds.md#native-watches)
  lists, a followed log and a per-user stream; the RoleBindings are removed, and each ends
  within 8 seconds, the stream with `FORBIDDEN`. The audit log shows the questions asked as
  bob. A role that names one object keeps its watch and its stream of that object past
  several checks.
- **Shared watches** (in the `foyer` label; notes are shared in the fixture, with an
  identity of their own beside the cluster-admin bait): three streams each for alice
  and bob at a pod are one watch at the API server, six subscriptions, every user resolved once a
  stream and asked about less often, and one change reaches all six; the audit log shows
  every request on the namespace's notes made by the shared identity, never the bait or
  a user, and exactly one watch. Bob, without a grant, gets `FORBIDDEN` and none of the
  notes alice's stream holds open, and his token went with his SelfSubjectReview alone.
  Bob logging out ends his stream and leaves the watch to alice. On the brief instance,
  which rechecks every 2 seconds, taking bob's grant away ends his stream within 10
  seconds while alice's carries on.
- **Several clusters** (in the `foyer` label), against the two API servers. Alice has a stream
  and a native watch open on each; one takes her access away, and everything of hers there
  ends within 8 seconds while both on the other carry on. Each audit log has only the
  requests for its own cluster, under its own name for her. A grant on the second cluster to
  the name the first one uses lets her into nothing. Cluster names that are not served, in
  every disguise, never reach an API server. nginx and Traefik, as
  [auth-check.md](auth-check.md#recipes-for-several-clusters) has them, tell a backend who she is on
  the cluster its route names.
- **Sessions in Valkey** (label `sessions`, with a [task of their own](#the-layers);
  [foyer_sessions_test.go](../test/e2e/foyer_sessions_test.go) reads as a list of promises), on the two
  pods of the main krm-foyer and a real Valkey, by the official chart. Alice signs out at one pod, or
  signs in again in the same browser. The very next request with a copy of the old cookie is refused at
  both, never reaches the API server, and stays refused after every pod was replaced. What the session
  had open at both pods, through the copy too, ends within 10 seconds, and the audit log shows the API
  server completed each watch; bob's, and alice's in another browser, go on. Valkey is stopped: who is
  signed in goes on with their streams, a login is refused with a page that says why, a logout holds at
  its pod and says that it is not confirmed, and a third pod does not become ready; with Valkey back,
  the logout holds everywhere and nobody had to do anything. Valkey is restarted, replaced, and taken
  away without warning under ten requests a second, and every one is a 200; the first who sign in and
  out at each pod afterwards can. Valkey is emptied, and everyone signs in again. It is made
  to refuse writes, as a primary without its replicas does, and everyone who is signed in goes on, at a
  pod that never saw them too.
  The attacks: as Valkey's administrator, alice's open record, bob's record, made-up ones and the index
  entry are written under the name of a session that ended, and none lets the copied cookie in; and
  an index that was made something else keeps nobody from signing out. The
  known limit is a spec too: the same record put back does, at a pod that has not heard of the end. Pods other
  than krm-foyer's get no connection to Valkey; krm-foyer's user there is refused what it does not need, and every
  key but its own; and krm-foyer with a wrong password, user, CA, name or prefix, or in front of a
  Valkey without TLS, never becomes ready and lets nobody in. Last, everything in Valkey, in the logs
  and in the metrics is searched for tokens, cookies, CSRF tokens and passwords, and Valkey and the
  metrics for email addresses and subjects too. A log line about a refusal does
  [name the user](design.md#interruptions).
- **Several replicas** (in the `foyer` label), on the same two pods, each reached
  through a Service of its own. A login started at one pod is finished at the other. Neither pod's
  log or metrics hold a token, a cookie or a session ID. The session keys are rotated in their three
  steps, a rollout each, and a signed-in user's requests get no 401 throughout.
- **People's own sessions** (label `sessions`; in Chromium `browser`, with the examples' pages), on the two pods of the main
  krm-foyer. Two browsers of alice and one of bob each see exactly their own person's. Signing out
  here, and everywhere by the page's form and by code, end what they should at both pods: new
  requests at once, for copied cookies too, and streams and watches within 10 seconds, while bob's go
  on. The attacks of the unit tests that need no second issuer run here too, and the audit log shows
  that none reached the API server. Alice signs in 110 times and ends all of it at once. With
  Valkey stopped she signs out at a pod that never saw her. In Chromium,
  she uses both buttons, another tab's live view stops, and a page from before she signed in again
  does nothing and says so.
- **Ended tokens at the API server** (label `webhook`, with a [task of its own](#the-layers);
  [foyer_webhook_test.go](../test/e2e/foyer_webhook_test.go)), with the main krm-foyer in front of the API
  server, and another in front of kcp, each asked by the one behind it. The suite has copies of the tokens,
  those in the browsers' cookies too, and sends them straight to the API server. Alice signs out of one
  browser, and then everywhere: what has ended is refused within 15 seconds, also where the API server kept
  an answer, and everything else goes on, a new login and bob's tokens included. Her list shows `kubectl`.
  krm-foyer is stopped: on Kubernetes an administrator restarts a deployment, and on kcp administrators
  notice nothing, while, as a known limit, an ended token is good again. Every pod is killed right after a
  sign-out, and Valkey hangs, goes down and loses its data.
  The attacks: questions without a certificate, with one of another CA, and from another pod; ended
  tokens with another `jti`, client or time beside them, several values for one key, and keys in other
  letters; and made-up fields by impersonation, which help nobody once their own token has ended.
  The unit tests have the rest: a fuzz test that no question gets a yes, the two clocks in both directions, and
  each answer of a Valkey that is slow, hangs or was emptied.
- **The call to check now** (label `recheck`, with a [task of its own](#the-layers);
  [foyer_checknow_test.go](../test/e2e/foyer_checknow_test.go)), on two pods in front of the API server and two
  in front of kcp, with a timer of ten minutes, so that it does nothing within a spec. Bob's grants are removed, and nothing ends, also after calls about
  people with almost his name. Then one pod is called, and his stream, native watch, followed log and shared
  stream at the **other** pod end within two seconds; alice's go on. On kcp the call is about a workspace, and what bob has open in another goes on.
  Watches are opened in the moment that the grant goes and the call comes, and each is refused with a 403, by Kubernetes or
  by krm-foyer, or ends in time.
  The attacks: calls with no certificate, with one of another CA, with one of the CA that krm-foyer's own is from, and
  through the browsers' address; and messages in Valkey that are copied, changed, made up, or another krm-foyer's. With the
  channel taken away, and with Valkey stopped, the pod that was called does its part and says that the other was not told, and
  the other makes up for it when it listens again, without another call.
- **Another site** (labels `foyer` and `browser`) sends krm-foyer's routes for signing out a form from
  Chromium: from a page, from one that gives no referrer, from a sandboxed frame and from a `data:`
  URL. Alice is still signed in after each. Only a real browser shows this, because it keeps the
  session cookie back from such a form, and obeys an answer that clears it.
- **The rehearsal** (labels `foyer` and `rehearsal`) holds 1800 streams of 200 signed-in
  identities on one pod, twice: streams of ConfigMaps, each a watch of its user's
  own, and streams of shared notes, one watch for all of them. It fails unless one
  change reaches all of them, every stream is aborted within the session-check interval
  of its logout, and streams, watches at the API server and goroutines all return to
  where they were. Both runs also hold
  every stream past a recheck interval and
  count the access checks, and per-user streams cost none while opening. What it
  measured is in [bounds](bounds.md#measured-the-rehearsal). Dex has its 200 users from
  `start-cluster.sh`, which `task demo` uses too.
- **The hello example** (label `browser`) is the claim that krm-foyer is usable, not
  only correct. Chromium ([chromedp/headless-shell](https://hub.docker.com/r/chromedp/headless-shell),
  pinned by digest, driven from Go with chromedp) runs in the network namespace of the
  container the suite runs in, so `*.localhost` reaches the same port-forwards a
  person's browser reaches through VS Code. It trusts
  exactly the front door's and Dex's certificates, by their public keys. The example
  follows its notes through `/stream`: a change made with `kubectl` appears in the page
  without a reload; one made to a note alice is typing in is shown as a conflict, with
  her text kept; and a change the stream does not show (the last-applied-configuration
  annotation, which every projection removes) gets a 409 on save, after which the page
  catches up and saves only when asked again. When the connection drops (the spec kills
  the front door's port-forward, so every connection through it breaks, and the session
  lives on), the page shows it is reconnecting; once the way is back it has a change
  made meanwhile, and alice's unsaved text is still hers. Signing out in another tab
  ends the live view with the page saying so. When bob signs in under alice's open page, her pages end
  their live view and say so, show nothing that he makes, and save nothing as him, though he may do all
  that she may. Its specs were each seen to fail against a broken build:
  the browser not trusting Dex, the example not reconnecting after a dropped connection,
  the example saving again on its own after a 409 or
  saving without its `resourceVersion`, a change from elsewhere replacing what alice
  typed, the page ignoring the end of its stream, the helper leaving out the CSRF header,
  the helper not reading a new CSRF token after the user signed in again in another
  tab, the helper sending alice's save as bob, and her live view going on as him.
- **The oldest krm-stream library supported** (label `browser`) is the hello example once more, on
  the [oldest version](integration.md#which-krm-stream-library-fits) of krm-stream's browser
  library that a page may use with this krm-foyer: a snapshot, changes, a conflict, a save, a
  native watch, and the end of the session.
- **The environments example** (labels `foyer` and `browser`) is the claim that a second
  domain needs nothing from krm-foyer. Through krm-foyer, a request in another's name is
  refused, whatever headers go along; a requester can neither send a status nor write one; the
  environment is its requester's alone; and an operator stopped between its decision and the
  work finishes after a restart, while a second request for the same name gets no part of the
  first one's environment. In Chromium, the page shows each stage as the operator reports it. A
  create whose answer is lost on the way back is found and not repeated; one that never
  arrived says so and keeps the form; and a form typed before the session ended is there for
  the same user after signing in again, and gone for another. The operator has unit tests that
  stop it after each of its writes.

## The e2e fixture

```mermaid
flowchart LR
    subgraph C[This container: devcontainer or CI job]
      T[Test runner]
      B[Chromium, or your browser<br/>through VS Code]
      PF[kubectl port-forward<br/>127.0.0.1:8443, :5556]
    end
    subgraph K3S[k3d cluster]
      K[k3s API server]
      D[Dex<br/>dex.localhost:5556]
      I[Test issuer<br/>issuer.krm-foyer.test:8443]
      FD[Front door<br/>Envoy Gateway: Gateway, HTTPRoutes]
      W[hello-web<br/>nginx, files only, TLS]
      F[krm-foyer<br/>foyer.localhost:8443]
      A[(audit.log)]
    end
    B --> PF
    T -->|password grant, login form| PF
    PF --> D
    PF --> FD
    T -->|DevTools| B
    T -->|bearer token, directly| K
    T -->|session cookie, NodePort| F
    FD -->|/| W
    FD -->|/auth, /k8s, /stream, /_foyer, TLS verified| F
    F -->|user's token| K
    F -->|discovery and code exchange| D
    K -->|discovery and keys| D
    K -->|discovery and keys| I
    K --> A
    T -->|docker exec| A
```

Everything runs in the cluster, as in gitops-reverser's e2e; what a browser needs comes
out through `kubectl port-forward`.

[start-cluster.sh](../test/e2e/cluster/start-cluster.sh) creates a Docker network and a
single-node k3d cluster on it, then deploys the two issuers into the cluster
([issuers.yaml](../test/e2e/cluster/issuers.yaml)). The API server trusts both through an
[AuthenticationConfiguration](../test/e2e/cluster/authentication-config.yaml), under the
same rules, and records requests with an [audit policy](../test/e2e/cluster/audit-policy.yaml).
The API server is not a pod and cannot use cluster DNS: the script puts each issuer's
name in the node's `/etc/hosts`, pointing at its Service's fixed ClusterIP, and in a
CoreDNS server block for pods (the `coredns-custom` ConfigMap, which k3s's Corefile
imports), so every caller uses the same issuer URL. It writes `/etc/hosts` on every run,
because Docker rewrites it when the node restarts, which a changed authentication
configuration causes. Dex keeps its state in
custom resources, its signing keys included: with memory storage, a restarted Dex signs
with new keys, and the API server refused every token for 221 seconds before it fetched
them. The devcontainer joins the network, and a CI runner is the Docker host, so both reach
the API server the same way. k3d always publishes the API server's port; it is bound to
loopback, and the script fails if anything is published on another interface.

[deploy-foyer.sh](../test/e2e/cluster/deploy-foyer.sh) installs krm-foyer with the
[Helm chart](../charts/krm-foyer) and [foyer-values.yaml](../test/e2e/cluster/foyer-values.yaml),
so every spec also tests the chart a user installs. The image `task image` built is
imported with `k3d image import` under a tag derived from its ID, so the Deployment rolls
exactly when the binary changes. krm-foyer serves TLS for `foyer.localhost` with a
certificate from the fixture CA, trusts Dex through the same CA, and reaches the API
server at `kubernetes.default.svc`. The suite reaches it through a NodePort on the node's
address on the Docker network: the `foyer` specs test krm-foyer, not the front door. Its
service account is cluster-admin ([foyer-bait.yaml](../test/e2e/cluster/foyer-bait.yaml),
kept out of the chart) and its token is mounted, as bait; the suite checks both before it
starts. `task demo` deploys this one release alone, and without the bait.

For the specs labelled `webhook`, [webhook.sh](../test/e2e/cluster/webhook.sh) has the API server and kcp
ask krm-foyer about tokens, which they do for no other spec: it changes the API server's
[authorization configuration](../test/e2e/cluster/webhook-authorization-config.yaml), and the next
start-cluster.sh puts it back.

For those labelled `recheck`, [recheck.sh](../test/e2e/cluster/recheck.sh) has this release, and the one in
front of every kcp workspace, take calls, with two pods and a timer of ten minutes. It also gives krm-foyer's
user in Valkey the channels for it. deploy-foyer.sh and kcp.sh take all of that away again.

This release runs two pods, and the NodePort sends each connection to either, with no sticky
sessions: every claim the suite makes holds wherever a request lands. A spec that is about one pod
makes a Service for that pod (`fixture.doorTo`). The other releases run one pod, which is the chart's
default. What they add is a setting, not a pod, and the brief one's specs count exactly to limits
that each pod keeps for itself.

Beside it runs a second, brief krm-foyer, a second release of the chart with
[foyer-brief-values.yaml](../test/e2e/cluster/foyer-brief-values.yaml) on top: the same image, certificate, public URL and Dex client, but sessions that end 45
seconds after login, a session check every second, responses cut short after 20
seconds, and per session two requests in flight and ten at once, then one a second. The specs that wait for a session to expire or a bound to be reached use it, on
a NodePort of its own, so no other spec has to race its session.

A third, with [foyer-path-values.yaml](../test/e2e/cluster/foyer-path-values.yaml) on top,
has its API server at a path: the same API server, behind an nginx that serves it at
`/clusters/e2e` ([api-path-nginx.conf](../test/e2e/cluster/api-path-nginx.conf)) and
answers everything else with a success of its own, so a request that left the path would be
loud.

A fourth, with [foyer-clusters-values.yaml](../test/e2e/cluster/foyer-clusters-values.yaml)
on top, serves [several clusters](clusters.md) at a path of its own,
`/workspaces/{cluster}/data`: that same API server as `e2e`, and a second one as `other`,
behind the same nginx. The second ([other-api.yaml](../test/e2e/cluster/other-api.yaml)) is
the k3s of the first without a node, in an ordinary pod with no privileges, ready in a few
seconds. It trusts the same issuers and calls the same token `other:<email>` where the first
says `oidc:<email>`, and it has an audit log of its own. So an answer, an object or a
decision from the wrong cluster always shows. `fx.other` is its administrator and its witness,
as `fx` is the first one's; `.e2e/other-kubeconfig` is for looking around.

The front door, what `task demo` shows and the browser specs go through, is Gateway API on Envoy
Gateway, which [install-envoy-gateway.sh](../test/e2e/cluster/install-envoy-gateway.sh) installs
with Helm. The Gateway API CRDs are the ones k3s brings. k3s's own Traefik is disabled;
[install-traefik.sh](../test/e2e/cluster/install-traefik.sh) installs one for the specs of its
recipes and for Room Pass.

[environments.sh](../test/e2e/cluster/environments.sh) applies the environments example's
[resources](../examples/environments/manifests.yaml) and its pages, and deploys its operator, an
image that `task environments-image` builds and nothing publishes.
[front-door.sh](../test/e2e/cluster/front-door.sh) applies the hello example's
[resources](../examples/hello/manifests.yaml), deploys a file server for the pages
([hello-web.yaml](../test/e2e/cluster/hello-web.yaml): nginx, files only, over TLS), and
applies [gateway.yaml](../test/e2e/cluster/gateway.yaml): a Gateway for `foyer.localhost`,
an `HTTPRoute` sending `/` to the file server without the `Cookie` header, one sending
`/auth`, `/k8s`, `/stream` and `/_foyer` to krm-foyer, and a `BackendTLSPolicy` for each
backend under which the gateway verifies its certificate. The file server answers 400 to any
request that still carries a cookie,
so every signed-in browser spec fails if the route stops removing it.

[traefik-door.sh](../test/e2e/cluster/traefik-door.sh) puts Traefik in front of the same backends,
with the same routes ([traefik-gateway.yaml](../test/e2e/cluster/traefik-gateway.yaml)) and
[traefik-routes.yaml](../test/e2e/cluster/traefik-routes.yaml), the Traefik recipe of
[the check](auth-check.md#the-check): an `IngressRoute` on the same host with ForwardAuth
middlewares to `/auth/check`, which Traefik reaches at krm-foyer's Service name (its
certificate holds both names). `/public/whoami` stands in for a domain backend and
echoes the `Krm-Foyer-Identity` it received, and `/members/` is a page behind the login
gate. Specs reach them with `fx.traefikBrowser()`, on a NodePort. The nginx
recipe of the check runs too, as the document has it:
[nginx-door.sh](../test/e2e/cluster/nginx-door.sh) copies its blocks
out of [auth-check.md](auth-check.md#recipes) into
[nginx-door.conf](../test/e2e/cluster/nginx-door.conf), an nginx in front of krm-foyer
on a NodePort of its own, under the same public name, whose two backends echo what they
receive. Specs reach it with `fx.nginxBrowser()`. One user, `long-token@example.com`, has a
token about as large as a session cookie can hold, for the limit every ingress has on headers.

[envoy-door.sh](../test/e2e/cluster/envoy-door.sh) does the same on Envoy Gateway, for the Gateway
API recipe and for the `SecurityPolicy` one of `/auth/check`: it copies both out of the document, and
applies them with a Gateway ([envoy-door.yaml](../test/e2e/cluster/envoy-door.yaml)) and the two
backends they name, the application's API and its files
([envoy-backend.yaml](../test/e2e/cluster/envoy-backend.yaml), once for each). Both serve TLS, and
echo the page, method and identity they were given and whether a cookie came along. The fixture
adds control routes that are in neither recipe, chosen by a header of the suite's own: one without
`timeouts`, where Envoy does cut a stream; one that leaves the cookie in; and three to krm-foyer
under a correct `BackendTLSPolicy`, one with a wrong name and one with a wrong CA. The script ends
with the document's own signed-out check of each route. Specs reach it with `fx.envoyBrowser()`.

At the end of front-door.sh,
[port-forward.sh](../test/e2e/cluster/port-forward.sh) forwards the front door to
`127.0.0.1:8443` and Dex to `127.0.0.1:5556` in this container, detached, and checks both
by their public names. Browsers resolve `foyer.localhost` and `dex.localhost` to loopback,
and VS Code forwards both ports to the machine the browser runs on, keeping their numbers
(`devcontainer.json`), so `https://foyer.localhost:8443` works with no hosts-file entry,
wherever Docker runs. A port-forward follows one pod: when Dex or Envoy rolls,
run `test/e2e/cluster/port-forward.sh` (or `task e2e-deploy`) again.

[room-pass.sh](../test/e2e/cluster/room-pass.sh) adds Room Pass's QR login
([room-pass.md](room-pass.md)) on two more hosts through Traefik:
`room.localhost`, which krm-foyer-room (another release of the chart, signing in at Room
Pass's Dex), Room Pass's `/join`, `/bind` and `/logout`, and a test application with the
QR entry point `/join-room` share; and `room-pass.localhost`, Room Pass's issuer. Room
Pass 2.2.0 and its own Dex, with the `authproxy` connector, a NetworkPolicy that only
Room Pass passes, SQLite on a volume, Room Pass's CRDs and a Room, all in
[room-pass/](../test/e2e/cluster/room-pass/). The API server trusts that Dex as a third
JWT issuer, which it and krm-foyer-room reach at `room-pass.localhost:8443`: a Service
with a fixed address in front of Traefik. Everything Room Pass's lives in the fixture;
krm-foyer-room has only the chart's generic login settings. The suite's Chromium is told to find
both hosts at Traefik's NodePort. For a person, `task demo-room-pass` forwards Traefik on 8443 in
the front door's place.

The test issuer is nginx serving a discovery document and a JWKS. The suite holds its
signing key (`.e2e/issuer-signing.key`), so it can mint tokens with claims Dex never
issues. Use it for claims; use Dex for anything a real login would do.

Dex has two demo users, `alice@example.com` and `bob@example.com` (password
`password`), which Kubernetes sees as `oidc:alice@example.com` and
`oidc:bob@example.com`, plus 200 generated rehearsal users. There are three clients:
`krm-foyer`, whose tokens the cluster accepts; `kubectl`, the operator's command line,
whose tokens it accepts under another name, `kubectl:alice@example.com`, as a
[browser identity](application-scope.md#a-browser-identity-in-kubernetes) needs; and
`other-app`, whose tokens it must reject. `kubectl` trusts `krm-foyer` as a peer, so
krm-foyer can ask for its audience with Dex's cross-client scope, and the suite checks
that such a token is still the browser's.

```bash
task e2e-up     # start or reuse the fixture, with its gateways
task e2e-deploy # build the images, and deploy everything the suite uses
task demo       # only what the hello example needs, then how to sign in from your browser
task test-e2e   # run the suite; brings the fixture up and deploys krm-foyer first
task test-e2e-sessions  # sessions in Valkey, on the same fixture
task test-e2e-rehearsal # the load rehearsal, on the same fixture
task test-e2e-kcp       # krm-foyer in front of kcp, which it adds to the fixture
task test-e2e-recheck   # the call to check what is open now, on Kubernetes and on kcp
task test-e2e-webhook   # ended tokens at the API server, and at kcp
task e2e-down   # remove the cluster, Dex, the network and the certificates
```

After the suite replaces krm-foyer's pods, it removes the node's connection tracking that
still leads to the gone pod (`fixture.forgetGonePods`). Otherwise the suite, one client
making thousands of connections a minute, reuses client ports whose stale entries send
its SYNs to an address nobody answers, and the rehearsal's 1,800 connections at once
time out. [rollout-connections.md](investigations/rollout-connections.md) has the
measurements.

**`ErrImagePull` for an image that was imported** means that the node no longer has it. The
images are in no registry, and the kubelet by itself removes what no container uses once the
machine's disk is over 85% full, such as while a spec has scaled something to 0.
[start-cluster.sh](../test/e2e/cluster/start-cluster.sh) turns that off, for a cluster it makes
anew. An older one needs `task e2e-down` once.

When something fails, the API server's view is usually the answer:
`docker logs k3d-krm-foyer-e2e-server-0` shows authenticator errors, and
`docker exec k3d-krm-foyer-e2e-server-0 cat /etc/krm-foyer-e2e/audit.log` shows who it
thought was asking. `KUBECONFIG=.e2e/kubeconfig kubectl ...` gives admin access for
looking around.

## What remains to prove

Two e2e specs are pending. Ginkgo lists them and they do not fail the suite, so a passing run
says nothing about them:

- **A refused refresh.** krm-foyer does not refresh yet
  ([roadmap](roadmap.md#login-and-sessions)). The spec becomes real with refresh, and so does
  the scan for refresh tokens.
- **A zero-loss rollout**, which is parked
  ([rollout-connections.md](investigations/rollout-connections.md)).

Only the [chart's tests](../cmd/krm-foyer/chart_test.go) reach krm-foyer over plain HTTP behind
an ingress, as rendered manifests and not on a cluster.

OIDC uses `coreos/go-oidc` and `golang.org/x/oauth2`; `/k8s` uses `net/http/httputil`.
Streams and Kubernetes subject/access reviews use `client-go`, directly and through
krm-stream. The Go modules and the vendored browser bundles are checked separately by
`task tidy-check` and `task vendor-check`, both included in `task verify` and CI.

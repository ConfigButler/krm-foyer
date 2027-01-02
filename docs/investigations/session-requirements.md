# What sessions need, and who can provide it

**Status (2027-01-01): decided on two points.** Sessions are recorded in Valkey, and krm-foyer gets a webhook
that lets the API server ask whether a token's session has ended. The rest is advice. This page lists what krm-foyer wants from sessions, and compares
who could provide it: krm-foyer itself, an existing Go project, another issuer than Dex, or the Kubernetes
API server. The design it leads to is in [sessions in Valkey](logout-across-pods.md).

What is said about other projects comes from their source and documents in December 2026. None was run,
so test a project before you rely on it.

## In short

- **No single project does all of this.** Three things can leak or go on for too long, and each has a
  different owner (see below).
- **Chosen: krm-foyer keeps its own records in Valkey, and answers the API server's questions about tokens.**
  It is the only one of the [five options](#the-options) that can meet every *Must*, with any issuer.
- **oauth2-proxy** has a good store and safe refresh. It has no list of a person's sessions, no "sign out
  everywhere", and it does not know which streams are open.
- **Authelia** gives every login its own refresh token, which Dex does not. But it has no logout for other
  applications yet: signing out at Authelia tells nobody. That is planned, without a date.
- **Dex** learned a lot in October 2026: real sessions, a session ID in the token, messages on logout. All of
  it is experimental, and a second device still breaks the refresh of the first. Good enough for our tests.
- **Keycloak** is the strongest issuer for this, and the heaviest.

## Three things that have to end

"Signed out" sounds like one thing. It is three:

| What | Who can end it | If a copy leaks today |
| --- | --- | --- |
| **The krm-foyer session** (our cookie) | krm-foyer, with something all pods share | It works until the session ends, 8 hours at most, even after signing out |
| **An ID token** the API server accepts: krm-foyer's, or the one `kubectl` keeps on someone's disk | Nobody today. It runs out | It works at the API server until it runs out. With Dex's default that is a day |
| **The session at the issuer** | The issuer | Signing in again may need no password |

So a better issuer does not fix our cookie, and Valkey alone does not fix a leaked ID token.

## Requirements

**Must** is needed before we call sign-out done. **Next** is the step after that. **Later** is good to have.
The last column says how a test shows it. What an attacker tries has a list of its own. Times that are not in
the [design](logout-across-pods.md), such as in K1 and K10, are proposals until they are measured.

### Signing out

| | Requirement | When | Shown by |
| --- | --- | --- | --- |
| S1 | Once a sign-out is confirmed, every pod refuses new requests with that cookie, and with any copy of it | Must | Copy the cookie, sign out at pod A, try the copy at A and B |
| S2 | Open streams and watches of that session end within 10 seconds, on every pod | Must | Streams open on both pods, sign out at one |
| S3 | A person chooses: this session, or all of their sessions. All includes `kubectl` | Must | Two browsers and a `kubectl`; end one, then all |
| S4 | A sign-out that could not be completed says so. krm-foyer never claims more than is true | Must | Stop Valkey, sign out, read the answer |
| S5 | Nobody can end or see another person's sessions, and no other website can trigger a sign-out | Must | The attacks below |
| S6 | Ending the session at the issuer, or by an administrator there, also ends it here | Later | End it at the issuer, wait for the 401 here |
| S7 | Signing out here can also end the session at the issuer, so that the next person at a shared computer has to sign in | Later | Sign out, sign in: the password is asked |
| S8 | Signing in again in the same browser ends the session it replaces | Must | Keep the old cookie, sign in again, try the old one |
| S9 | Signing out works when the ID token has just run out | Must | Let it run out, sign out, look in the store |
| S10 | An operator can end every session of one person, and all sessions of everyone | Next | One command each, then the tests of S1 and S2 |
| S11 | A session ends at a fixed time at the latest, whatever anybody does | Must | Short limit, busy session, still ends |
| S12 | A session that nobody uses for a while ends earlier, if the operator sets that | Later | Short limit, idle session. An open tab counts as use, or not: to decide |

### Seeing your sessions

| | Requirement | When | Shown by |
| --- | --- | --- | --- |
| L1 | A person sees their open sessions: browser and system, when it began, when it was last used, when it ends. This one is marked | Must | Two browsers, compare both lists |
| L2 | The list shows no identifier that could be used for anything | Must | Send everything on the page back as a cookie |
| L3 | One session in the list can be ended from another one, without ending all | Later | End the laptop's from the phone |
| L4 | The page works without JavaScript, and an application can build its own from the same data | Must | Browser test without scripts, and one with `foyer.js` |
| L5 | No IP addresses are kept: they are personal data | Must | Read the store |
| L6 | A new sign-in that looks unusual can be reported to the person | Later | |

### Tokens outside the browser

An application on krm-foyer's origin may offer people a kubeconfig, as gitops-api does. That file holds no
secret: it starts a login plugin, which gets a token from the issuer and keeps it on the person's disk.
krm-foyer never sees that login. So far, nothing can end it.

| | Requirement | When | Shown by |
| --- | --- | --- | --- |
| K1 | After signing out everywhere, the API server refuses every token issued to that person before, `kubectl`'s too, within 15 seconds | Must | Send the token straight to the API server, past krm-foyer |
| K2 | After signing out of one browser session, it refuses the token of that session, and no other | Must | Two sessions of one person, and one of someone else |
| K3 | Signing in again works at once. `kubectl` first has to forget the token it kept: it does not do that by itself after a 403 | Must | Sign out everywhere, sign in, first request succeeds |
| K4 | The person's list shows that `kubectl` is signed in, since when, and when it was last used | Must | Use `kubectl`, read the list |
| K5 | krm-foyer can only take access away. It never gives access, and never says who somebody is | Must | No input makes the webhook answer *yes* |
| K6 | It works for Kubernetes and for kcp | Must | The same tests on both |
| K7 | If krm-foyer is down or slow, administrators and the cluster's own parts still work. On kcp that means it must never be slow | Must | Stop krm-foyer, restart a deployment as administrator |
| K8 | Only the API servers can ask the webhook | Must | Ask it from another pod |
| K9 | An open `kubectl get -w` ends within a time the operator sets | Next | Kubernetes has a setting for it. For kcp, the proxy in front has to do it |
| K10 | The added time per API request is measured, and stays below 5 ms for 95 of 100 requests | Must | Load test, with and without the webhook |

### Long sessions with short tokens

| | Requirement | When | Shown by |
| --- | --- | --- | --- |
| T1 | ID tokens can be short, such as 10 minutes, and the API server refuses longer ones itself | Next | Send it one that lasts an hour |
| T2 | A session still lasts a working day, because krm-foyer refreshes the token | Next | Tokens of one minute, a session of ten |
| T3 | Signing in on a phone does not end the session on the laptop | Next | Two logins, refresh both, twice |
| T4 | Someone who is disabled at the issuer loses access within one token life. New groups arrive in the same time | Next | Disable, wait one token life |
| T5 | Refresh tokens never reach the browser. Signing out makes the one of that session useless | Next | Search cookies and answers; try the token after signing out |
| T6 | Many requests at once, on several pods, refresh one time | Next | 50 requests at the moment of expiry, count at the issuer |
| T7 | An issuer that is down for a short time signs nobody out | Next | Stop it for half a token life |
| T8 | An open stream survives a refresh without a gap | Next | Stream over three token lives |

### Attacks it has to withstand

| | Attack | Must end as |
| --- | --- | --- |
| A1 | Use a copied cookie after signing out, at every pod, also while Valkey is down | Refused. Only the limit in S4 remains, and the answer said so |
| A2 | Put an old record back in the store, or copy one person's record to another name | Refused: a record gives nothing without its cookie, and a cookie nothing without a record |
| A3 | Write a record of your own making | Refused: the cookie needs the session keys |
| A4 | Send another person's identifier to "end this session" | Nothing ends, and the answer does not say whether it exists |
| A5 | Have another website post the sign-out form | Refused by the origin check and the CSRF token |
| A6 | Give someone your own cookie, so that they work in your session | A login always starts a new session |
| A7 | Sign in at the very moment of "sign out everywhere" | The new session is either ended or listed, never hidden |
| A8 | Fill the store with sessions | A full store refuses new logins, and signs nobody out |
| A9 | Send the API server made-up `extra` fields, to look like a token that was not ended | Only people who may impersonate can send them, and the API server first asks about the token they come with |
| A10 | Read the logs, metrics and store for anything that signs in | Nothing there does |

### Running it

| | Requirement | When | Shown by |
| --- | --- | --- | --- |
| R1 | A lost pod or a rollout signs nobody out | Must | Both, under load |
| R2 | The shared store may be away for 10 minutes without people who are signed in noticing | Must | Stop it under load |
| R3 | If the store loses its data, people sign in again. An ended session never comes back | Must | Sign out, empty the store, start it again |
| R4 | Whoever reads the store cannot sign in with it. Whoever writes to it cannot make a session | Must | A2 and A3 |
| R5 | It works with any OpenID Connect issuer, with no code for one of them | Must | A second issuer in the tests, later |
| R6 | One replica runs without a store, with fewer promises, and the documents say which | Must | The present tests, without Valkey |
| R7 | krm-foyer's service account keeps having no permissions | Must | A test of the chart, as now |
| R8 | The connection to the store is encrypted, and its user can reach only krm-foyer's keys | Must | Try other keys and commands with that user |
| R9 | An operator sees in the metrics: the store is down, sessions refused, sign-outs not confirmed | Must | Cause each, read the metric |
| R10 | Session keys can be changed without signing people out | Must | Change them under load |
| R11 | A short, fixed amount of work in the store per request | Must | Count the commands |
| R12 | Few parts: one container for krm-foyer, and one well-known store beside it | Must | |

## What we would like from an issuer

krm-foyer works with any issuer. These make it better, and explain the comparisons below.

| | | Needed for |
| --- | --- | --- |
| I1 | The life of an ID token can be set, best per application | T1 |
| I2 | **Every login has its own refresh token** | T3 |
| I3 | A refresh token can be revoked by krm-foyer, or ends with the issuer's session | T5 |
| I4 | A session ID (`sid`) in the token, which stays the same after a refresh | S6 |
| I5 | It tells applications when a session ends (*back-channel logout*) | S6 |
| I6 | Applications can send the browser there to sign out (*RP-initiated logout*) | S7 |
| I7 | At a refresh it checks whether the person may still sign in | T4 |
| I8 | It can pass the login on to what a company has: GitHub, LDAP, SAML, another issuer | Everyday use |

## The options

| | What it is |
| --- | --- |
| **A. krm-foyer with Valkey and the webhook** (chosen) | krm-foyer does the login, as now. Any issuer |
| **B. oauth2-proxy in front** | It does the login and keeps the session. krm-foyer gets the token in a header |
| **C. Authelia** | As the issuer behind A or, with *forward-auth*, as a gate at the ingress |
| **D. Dex with its new sessions, no store** | krm-foyer listens to Dex's logout messages |
| **E. Keycloak, no store** | The same, with Keycloak |

| | A | B | C, as a gate | D | E |
| --- | --- | --- | --- | --- | --- |
| S1, a copied cookie stops everywhere | **Yes** | **Yes**, with Redis | **Yes**, with Redis | No: the message reaches one pod | No: the same |
| S2, open streams end | **Yes** | No: it does not follow them | No | Only on that pod | Only on that pod |
| S3, one or all | **Yes** | One | One | One. All only by an administrator's API | One or all, on Keycloak's page, for Keycloak's sessions |
| L1, the list | **Yes** | No | No, planned | No | The same page |
| K1, K2, `kubectl`'s token | **Yes** | No | No | No | No |
| T2, T6, refresh | To build | **Yes** | No: it hands out no ID token here | To build | To build |
| T3, each device its own | Depends on the issuer | Depends on the issuer | Does not apply | **No** | **Yes** |
| R5, any issuer | **Yes** | **Yes** | No | No | No |
| R12, what runs beside krm-foyer | Valkey | oauth2-proxy and Redis | Authelia, Redis and a database | Nothing more than today | Keycloak and a database |
| What is left for us to build | The records, the list, the webhook | The list, "all", the streams, the webhook, and a mode that trusts a header | As in B, and where the token comes from | Something the pods share, and then it is A | The same as D |

A is the design, and is being built. The others are as their releases are today.

**Why A.** B to E each solve the part that we would find easy, or already have. What is left is the same every
time: something all pods share, which knows our streams and can answer the API server. Once that is there, it
is A. The choice of an issuer then stays what it is now: up to whoever installs krm-foyer.

**What we take from the others.** From oauth2-proxy the way it refreshes, and a key per session that only the
cookie has. From go-oidc, which we use already, the check of logout messages.

## Who can provide what

| | krm-foyer with Valkey | The issuer | The API server |
| --- | --- | --- | --- |
| S1 to S5, S8 to S12, signing out | **Yes** | Not alone: see below | No |
| S6, S7, the issuer's session | Has to listen and to send | **Yes**, if it supports it | No |
| L1 to L6, the list | **Yes** | Some have a page for it | No |
| T1, short tokens | No | Sets the time | **Refuses longer ones** |
| T2 to T8, refresh | Does the refresh | **Decides** if each device has its own | No |
| K1 to K10, ending a token | **Answers the question** | No | **Asks it** |

**Why the issuer alone is not enough.** Issuers that support *back-channel logout* send a message when a
session ends. It arrives at one pod. The others still have to hear of it, and a copied cookie still has to
be refused. That takes something the pods share, whichever issuer it is.

## Dex: what is new

Read in 2.46.1, which our tests run already. Everything here is **off by default and called experimental**: it
takes `DEX_SESSIONS_ENABLED=true` and a `sessions` block in the configuration. Our fixture has it off.

**What it does now**

- **A real session per browser,** 24 hours at most and one hour without use, by default. Before, Dex forgot
  people right after the login.
- **`sid` in the ID token** (I4). It stays the same after a refresh. Signing in again in the same browser keeps
  it as well.
- **Logout from an application** (I6), and **messages to applications** (I5) at their `backchannelLogoutURI`. Each
  is sent once, with 5 seconds to answer, and **never again if that fails**.
- **Refresh tokens that end with the session** (I3), with `refreshTokenLifetime: session` per application. This is
  the only way: Dex has no address where an application can revoke its token.
- **Single sign-on** between applications that allow it, and second factors (TOTP and WebAuthn).
- **An API for administrators** to list and end a person's sessions, behind a second switch. People themselves
  only see the session they are in.

**What to watch out for**

- **One refresh token per person and application** (I2). Signing in on the phone deletes the laptop's. Sessions
  did not change it. The [issue](https://github.com/dexidp/dex/issues/981) is from 2017, and in December
  2026 a maintainer was not sure yet that they want it, and asked not to send a change for now.
- **Signing out on the laptop can also delete the phone's refresh token** in this release. That is
  [fixed](https://github.com/dexidp/dex/pull/5363), but not released.
- **With sessions on, a refresh no longer asks the company's own login** (I7). Dex uses what it remembered. So
  someone who is disabled there keeps access until their session or refresh token at Dex ends. For T4 that is a step back.
- **It stores the IP address and browser** of each session.
- **The life of an ID token is one setting for everyone,** a day by default (I1).

**What this means for us.** Nothing for signing out: that does not need Dex. Listening to its messages (S6) can be
tried in our tests once we build that. For refresh, Dex suits people with one device, and we say so.

## Authelia

Read in 4.39.28. Written in Go, Apache 2 licence, and known as the login in front of a home or company network.
It can play two parts.

**As an issuer.** It is OpenID certified, calls this part beta, and
[documents `kubectl`](https://www.authelia.com/integration/openid-connect/clients/kubelogin/) with it.

- **Each login has its own refresh token** (I2), and there is an address to revoke one (I3). This is where it beats
  Dex.
- **The life of tokens can be set per application** (I1).
- **Signing out at Authelia tells nobody and revokes nothing** (I5, I6). There is no `sid` in the token (I4). The
  [roadmap](https://www.authelia.com/roadmap/active/openid-connect-1.0-provider/) has all kinds of logout in
  "beta 9", without a version or a date. Beta 8 is being made now, for 4.40. Revoking tokens at a logout is a
  "potential" feature of both.
- **Users come from LDAP or a file** (I8). It cannot pass the login on to GitHub, SAML or another issuer. For many
  teams that decides it.
- **No page with your sessions.** Planned, without a date.
- **It wants a database,** and Redis as well for more than one replica.
- **Not checked:** whether a refresh notices that a person was disabled or changed groups (I7).

**As a gate at the ingress** (*forward-auth*). The ingress asks Authelia about each request, and passes on the
person's name and groups in headers. **That does not fit krm-foyer:** the API server needs the person's own token.
With only a name, krm-foyer would have to act for people with permissions of its own. That is exactly what it
[never does](../design.md). Passing a token on to what is behind it is a "potential" feature on the roadmap.
The ingress also asks once per request, so an open stream goes on after a logout.

**What this means for us.** A fine issuer for people who have it already, with LDAP. For logout it gives us less
than Dex does today. Look again when 4.40 is out, and at beta 9.

## oauth2-proxy

Read in 7.15.6. Written in Go, MIT licence, widely used. It signs people in, keeps the session, and sends the ID
token on to what is behind it.

**What it does well**

- **The store.** With Redis, the cookie holds a random name and a key of its own. The session is stored
  encrypted with that key, so reading Redis gives nothing (R4).
- **Refresh with a lock** (T6). One request refreshes while the others wait, and then read the new token. If the
  issuer says the session is over, it ends. If the issuer does not answer, the session goes on (T7).
- **Signing out** removes the session from Redis, so a copied cookie stops everywhere (S1). It can also call the
  issuer (S7). With its default, where the cookie holds everything, a copy goes on working.

**What is missing for us**

- **No list, no "everywhere"** (S3, L1). Its store can save, load and remove one session, and has no idea whose
  it is.
- **No logout messages from the issuer** (S6). [A change](https://github.com/oauth2-proxy/oauth2-proxy/pull/3445)
  that adds them is open since 2026, without a review so far. It adds a second key from `sid` to the session, which
  is a good example.
- **Streams go on** after signing out (S2). It looks at a request when it starts. krm-foyer would then not know that
  the person left.
- **Signing out is a plain link,** so another website can trigger it (S5).
- **It answers an API call with a login page,** unless the call asks for JSON or its path is configured.
- **krm-foyer would have to trust a header** with a token, which it now throws away on purpose.
  [More about that](../ingress-decisions.md#b-the-ingress-runs-the-oidc-login-and-passes-the-users-token-to-krm-foyer).

**What this means for us.** Not in front of krm-foyer. Its refresh is the example to follow, with one difference:
its lock lasts 2 seconds, so an issuer that takes longer can still be asked twice.

## Other Go projects

| Project | What fits | What is missing |
| --- | --- | --- |
| [nais/wonderwall](https://github.com/nais/wonderwall), a proxy | **Closer than oauth2-proxy:** Redis, encrypted, refresh with locking, and back-channel logout | No list and no "everywhere". It knows nothing of our streams |
| [alexedwards/scs](https://github.com/alexedwards/scs), a library | Simple, Redis store, ends a session at once | No sessions per person: it has to scan them all. Nothing is encrypted in the store |
| [Pomerium](https://github.com/pomerium/pomerium), a proxy | Ends sessions at once | Replaces the whole front door. No Redis, no back-channel logout found |
| [Ory Kratos](https://github.com/ory/kratos), [SuperTokens](https://github.com/supertokens/supertokens-golang), services | Have the list, and end one or all | Another service with a database, which wants to own the login |
| [coreos/go-oidc](https://github.com/coreos/go-oidc), a library we already use | Checks back-channel logout messages since 3.19 | It is no session store, and does not claim to be |

What we need on top of Valkey is: write a record, ask for it, remove one, remove all of a person, list them. A
library would save the simplest of those.

## All issuers side by side

| Issuer | Tells us about a logout (I5) | Each login its own refresh token (I2) | A person's own page with sessions | What it takes |
| --- | --- | --- | --- | --- |
| **Dex** 2.46 | Yes, experimental, sent once | **No** | No, administrators only | One container, no database |
| **Authelia** 4.39 | No, planned | Yes | No, planned | Go, a database, and Redis for more than one replica. LDAP or a file |
| **Keycloak** 26.8 | Yes | Yes | **Yes, one or all** | Java, and a database |
| **Pocket ID** 3.6 | Yes, with retries | Yes | Yes | One small Go container. Passkeys only, and no GitHub, SAML or OIDC behind it |
| **authentik** 2026.11 | Yes, in preview | Yes | Yes | Python and PostgreSQL |
| **Casdoor** 4.39 | Yes | Yes | Yes | Go, and a database |
| **ZITADEL** 4.23 | Yes | Yes | An API, no page found | Go and PostgreSQL. AGPL since version 3 |
| **Rauthy** 0.38 | Yes, with retries | Yes | Administrators only | One Rust container |
| **Pinniped** 0.48 | No | Yes | No | No database. Made for Kubernetes |
| **Ory Hydra and Kratos** 26.2 | Yes | Not verified | An API | Three or more containers, and your own login page |

**At several of these, ending the session leaves its refresh tokens working**: ZITADEL, authentik and Hydra
do so, and Pocket ID does for long-lived access. So for T5 krm-foyer has to revoke its own token.

### Does Dex have to go?

**Not for signing out,** which does not depend on the issuer. **For refresh it is the weak spot.**

- **Keep Dex** in our tests and demo: it is small, and has no database.
- **Say it in the documents:** with Dex, refresh suits people who use one device.
- **Test a second issuer when we build refresh.** Keycloak is the best candidate: many companies have it
  already, and by its source it does all of the above. It is too heavy to become our default.

krm-foyer does not install an issuer. People bring their own, so this is about advice and tests. How the
issuers compare in general is in [choosing an issuer](choosing-an-issuer.md).

## What the Kubernetes API server can do

Kubernetes [says it itself](https://kubernetes.io/docs/reference/access-authn-authz/authentication/#openid-connect-tokens):
an ID token "can't be revoked, it's like a certificate so it should be short-lived (only a few minutes)".
The API server does not ask the issuer about a token and cannot receive a logout message. It also cannot
check that a token is used by the one it was made for (DPoP, or a token bound to a certificate), and we found
no proposal to add that.

What it does have, from weak to strong:

| | How | Limits |
| --- | --- | --- |
| **Only tokens for known clients** | `audiences` in the authentication configuration. Our fixture does this | A leaked token of such a client still works |
| **Only short tokens** (T1) | One rule: `claims.exp - claims.iat <= 600` | It works for those 10 minutes, and `kubectl` then needs refresh |
| **Block one person** | A rule in the same file, which the API servers reload by themselves | By hand, on every API server. For emergencies |
| **Ask a service on every request** (K1 to K10) | An [authorization webhook](https://kubernetes.io/docs/reference/access-authn-authz/webhook/) before RBAC, which can say no | It has to be fast and up. See below |

### The webhook

**Tried on 2027-01-01, and it works.** On Kubernetes 1.37.4 and on kcp 0.34.1, a token that was ended got a
403 within 4.8 seconds, also from someone whom RBAC allows everything. A stand-in answered in krm-foyer's
place, without Valkey. Its code and output are on the branch
[spike/webhook-trial](https://github.com/ConfigButler/krm-foyer/tree/spike/webhook-trial/test/e2e/webhook-trial).

1. The API server checks the token itself, as now. Its configuration copies some claims to the user's `extra`
   fields: the issuer, the subject, the client, and when the token was issued.
2. Before RBAC, it sends those to krm-foyer, which looks in Valkey.
3. krm-foyer answers *no* if that session ended, or if the person signed out everywhere after the token was
   issued. Otherwise it answers *no opinion*, and RBAC decides as always. It never answers *yes*.

**Which token is it?** Person, client and time of issue, with any issuer. Two logins in the same second look
the same that way. Where the issuer gives its tokens an ID (`jti`), the API server passes that on by itself,
and it names exactly one. Dex does.

**An authorization webhook, not an authentication webhook.** The second would have to replace the API server's
own check of the token, so krm-foyer would decide who people are. This one leaves that where it is (K5). Note
that whoever takes over krm-foyer could make it answer *yes*, and the API server would believe it. So the
webhook is a listener of its own, which only the API servers can reach.

| | Kubernetes 1.37 | kcp 0.34 |
| --- | --- | --- |
| Turned on by | A file, `--authorization-config`. A change is picked up without a restart | Flags: `--authorization-webhook-config-file` |
| Asked before RBAC | By its place in the file | **Only with `--authorization-order=Webhook,RBAC`.** By default an ended token that RBAC allows gets through |
| Which requests are sent | Only those that match a rule: people's own, and nothing of the cluster's | Everybody's, kcp's administrator included, and kcp's own while a workspace is made |
| krm-foyer is down | With *Deny*, people get an error, and administrators and the cluster's parts notice nothing | **An ended token works again.** There is no setting for it |
| krm-foyer is slow | The same, after a time limit that is ours to set | Everybody waits up to 30 seconds, the administrator too, and no workspace gets ready |
| Time added when it is asked, median | 0.3 to 0.4 ms | 0.5 ms |
| How long an answer is kept | 30 seconds for *no opinion*, unless set shorter | The same, with a flag |

Valkey's time comes on top of the time added. An answer that is kept adds nothing.

**What follows for krm-foyer**

- **It always answers, and well within a second.** When it cannot find out, it says *no* to people's tokens,
  and nothing to anyone else. An error would let an ended token through on kcp, and so would an empty answer
  on both.
- **Set the time an answer is kept to 5 seconds** (`unauthorizedTTL`). That bounds the delay after a sign-out
  and the number of questions. One case takes longer: Kubernetes keeps its own decision about
  [impersonation](https://kubernetes.io/docs/reference/access-authn-authz/user-impersonation/) for 10 seconds.
- **The clocks matter.** "Issued before the sign-out" compares the issuer's clock with krm-foyer's. So signing
  out everywhere also ends every token by name that krm-foyer knows of.

**What a person notices**

- **`kubectl` does not sign in again by itself.** It asks its login plugin for a new token after a 401, and a
  webhook can only give a 403. It shows `Forbidden`, mostly without the reason. So after signing out everywhere,
  people have to remove the token that the plugin kept, or wait until it runs out. The page that offers the
  sign-out has to say so, and so does whoever hands out the kubeconfig.
- **An open `kubectl get -w` goes on.** On Kubernetes, `--min-request-timeout` decides for how long: set to 60,
  watches ended after 62 to 118 seconds. kcp does not have that flag, so there the proxy in front has to do it
  (K9). krm-foyer [checks those it serves itself](../bounds.md#the-recheck).

**Clients that refresh are not solved.** A `kubectl` that holds a refresh token gets a new, later token after the
sign-out, and that one works. Ending the issuer's session ID (`sid`) stops it, but too much: with Dex, signing
in again in the same browser gets the same `sid`, and is refused as well, even with the password typed again. The
time the person last typed it (`auth_time`) may fit better, and is not tried. gitops-api's kubeconfig asks for no
refresh token, so it is not affected. Until then: do not give `kubectl`'s client refresh tokens.

**Who this is for.** Managed clusters mostly do not allow these settings. That is accepted: krm-foyer is for
people who run their own API server or kcp. Without the webhook it still works, and says what signing out
then does not end. Members of `system:masters` are never asked about on Kubernetes.

## The order

1. **Sessions in Valkey, and the list** (S1 to S5, S8, S9, S11, L1, L2, L4, L5, R1 to R12), as [designed](logout-across-pods.md).
2. **The webhook** (K1 to K8, K10), on the same Valkey, as tried above.
3. **Listen to the issuer's logout** (S6), for issuers that send it, and sign out there too (S7).
4. **Short tokens with refresh** (T1 to T8), for noticing disabled accounts. Valkey makes this simpler than the
   [present design](../live-access.md#part-2-refresh): the refresh token can stay on the server, encrypted
   with a key that only the browser's cookie has. The two extra cookies of that design go away, and so do most
   of their races.

## Still open

1. **kcp goes on when the webhook is down, and waits when it is slow.** Is that acceptable, with several krm-foyer
   pods, or do we ask kcp for the configuration file that Kubernetes has? Recommended: accept it, write it down,
   and ask kcp.
2. **A second issuer in our tests,** Keycloak, once we build refresh. Not before.
3. **Should a session end when nobody uses it** (S12)? And does an open tab count as use? Recommended: leave it
   out until someone asks. The fixed end (S11) is there.

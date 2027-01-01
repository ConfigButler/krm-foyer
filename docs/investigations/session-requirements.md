# What sessions need, and who can provide it

**Status (2027-01-01): for a decision.** This page lists what krm-foyer wants from sessions, and compares
who could provide it: krm-foyer itself, an existing Go project, another issuer than Dex, or the Kubernetes
API server. The design it leads to is in [sessions in Valkey](logout-across-pods.md).

What is said about other projects comes from their source and documents in December 2026. Nothing was run,
so test a project before you rely on it.

## In short

- **No single project does all of this.** Three things can leak or go on for too long, and each has a
  different owner (see below).
- **Keep our own session records in Valkey.** No Go library or proxy we found has a list of a person's
  sessions, "sign out everywhere" and open streams that end. What we need on top of Valkey is small.
- **Use short ID tokens, with refresh, as the next step.** The API server cannot take a token back. Only a
  short life limits a leaked one. Ten minutes is a good value.
- **Dex can stay for tests and the demo.** It learned most of this in October 2026, except one thing: a
  second device breaks the refresh of the first. For people who need that, Keycloak fits best.

## Three things that have to end

"Signed out" sounds like one thing. It is three:

| What | Who can end it | If a copy leaks today |
| --- | --- | --- |
| **The krm-foyer session** (our cookie) | krm-foyer, with something all pods share | It works until the session ends, 8 hours at most, even after signing out |
| **The ID token** that krm-foyer sends to the API server | Nobody. It runs out | It works at the API server until it runs out. krm-foyer never gives it to the browser in a readable form |
| **The session at the issuer** | The issuer | Signing in again may need no password |

So a better issuer does not fix our cookie, Valkey does not fix a leaked ID token, and neither replaces
the other.

## Requirements

**Must** is needed before we call several replicas and sign-out done. **Next** is the step after that.
**Later** is good to have.

### Signing out

| | Requirement | When |
| --- | --- | --- |
| S1 | Once a sign-out is confirmed, every pod refuses new requests with that cookie, and with any copy of it | Must |
| S2 | Open streams and watches of that session end within 10 seconds, on every pod | Must |
| S3 | A person chooses: this session, or all of their sessions | Must |
| S4 | A sign-out that could not be completed says so. krm-foyer never claims more than is true | Must |
| S5 | Nobody can end or see another person's sessions, and no other website can trigger a sign-out | Must |
| S6 | Ending the session at the issuer, or by an administrator there, also ends it here | Later |
| S7 | Signing out here can also end the session at the issuer, so that the next person at a shared computer has to sign in | Later |

### Seeing your sessions

| | Requirement | When |
| --- | --- | --- |
| L1 | A person sees their open sessions: browser and system, when it began, when it was last used, when it ends. This one is marked | Must |
| L2 | The list shows no identifier that could be used for anything | Must |

### Long sessions with short tokens

| | Requirement | When |
| --- | --- | --- |
| T1 | An ID token lives 10 minutes at most, and the API server refuses longer ones itself | Next |
| T2 | A session still lasts a working day, because krm-foyer refreshes the token | Next |
| T3 | Signing in on a phone does not end the session on the laptop | Next |
| T4 | Someone who is disabled at the issuer loses access within one token life | Next |
| T5 | Refresh tokens never reach the browser. Signing out revokes the one of that session | Next |
| T6 | The API server refuses the token of a session that was signed out | Later, optional |

### Running it

| | Requirement | When |
| --- | --- | --- |
| R1 | A lost pod or a rollout signs nobody out | Must |
| R2 | The shared store may be away for 10 minutes without people who are signed in noticing | Must |
| R3 | If the store loses its data, people sign in again. An ended session never comes back | Must |
| R4 | Whoever reads the store cannot sign in with it. Whoever writes to it cannot make a session | Must |
| R5 | It works with any OpenID Connect issuer, with no code for one of them | Must |
| R6 | One replica runs without a store, with fewer promises, and the documents say which | Must |

## Who can provide what

| | krm-foyer with Valkey | The issuer | The API server |
| --- | --- | --- | --- |
| S1 to S5, signing out | **Yes** | Not alone: see below | No |
| S6, S7, the issuer's session | Has to listen and to send | **Yes**, if it supports it | No |
| L1, L2, the list | **Yes** | Some have a page for it | No |
| T1, short tokens | No | Sets the time | **Refuses longer ones** |
| T2 to T5, refresh | Does the refresh | **Decides** if each device has its own | No |
| T6, refusing an ended session's token | Answers the question | No | **Asks it**, if configured |

**Why the issuer alone is not enough.** Issuers that support *back-channel logout* send a message when a
session ends. It arrives at one pod. The others still have to hear of it, and a copied cookie still has to
be refused. That takes something the pods share, whichever issuer it is.

## Go projects for the session itself

| Project | What fits | What is missing |
| --- | --- | --- |
| [alexedwards/scs](https://github.com/alexedwards/scs), a library | Simple, Redis store, ends a session at once | No sessions per person: it has to scan them all. Nothing is encrypted in the store |
| [oauth2-proxy](https://github.com/oauth2-proxy/oauth2-proxy), a proxy | Redis store, a key per session, refresh | No list, no "everywhere", and no back-channel logout: [a pull request](https://github.com/oauth2-proxy/oauth2-proxy/pull/3445) is open |
| [nais/wonderwall](https://github.com/nais/wonderwall), a proxy | **The closest one:** Redis, encrypted, refresh with locking, back-channel logout | No list and no "everywhere". It is another proxy in front, and it knows nothing of our streams |
| [Pomerium](https://github.com/pomerium/pomerium), a proxy | Ends sessions at once | Replaces the whole front door. No Redis, no back-channel logout found |
| [Ory Kratos](https://github.com/ory/kratos), [SuperTokens](https://github.com/supertokens/supertokens-golang), services | Have the list, and end one or all | Another service with a database, which wants to own the login |
| [coreos/go-oidc](https://github.com/coreos/go-oidc), a library we already use | Checks back-channel logout messages since 3.19 | It is no session store, and does not claim to be |

**Conclusion: build the small part, and take the hard part from go-oidc.** What we need on top of Valkey is:
write a record, ask for it, remove one, remove all of a person, list them. A library would save the
simplest of those. A proxy would take over the login, and still leave the list, "everywhere" and the streams
to us. Wonderwall is worth reading before we build refresh.

## Issuers

| Issuer | Tells us about a logout | Each device its own refresh token | A person's own page with sessions | What it takes |
| --- | --- | --- | --- | --- |
| **Dex** 2.46 | Yes, experimental, sent once | **No** | No, administrators only | One container, no database |
| **Keycloak** 26.8 | Yes | Yes | **Yes, one or all** | Java, and a database |
| **Pocket ID** 3.6 | Yes, with retries | Yes | Yes | One small Go container. Passkeys only, and no GitHub, SAML or OIDC behind it |
| **authentik** 2026.11 | Yes, in preview | Yes | Yes | Python and PostgreSQL |
| **Casdoor** 4.39 | Yes | Yes | Yes | Go, and a database |
| **ZITADEL** 4.23 | Yes | Yes | An API, no page found | Go and PostgreSQL. AGPL since version 3 |
| **Rauthy** 0.38 | Yes, with retries | Yes | Administrators only | One Rust container |
| **Pinniped** 0.48 | No | Yes | No | No database. Made for Kubernetes |
| **Authelia** 4.39 | No, planned | Not verified | No, planned | Go, and a database |
| **Ory Hydra and Kratos** 26.2 | Yes | Not verified | An API | Three or more containers, and your own login page |

**At several of these, ending the session leaves its refresh tokens working**: ZITADEL, authentik and Hydra
do so, and Pocket ID does for long-lived access. So T5 has krm-foyer revoke its own token.

### Does Dex have to go?

**Not for signing out.** S1 to S5 and the list do not depend on the issuer at all.

**For refresh it is the weak spot.** Dex keeps one refresh token for each person and application. A login on
the phone deletes the laptop's. Dex's sessions did not change that in 2.46, and a maintainer
[was not sure in December 2026](https://github.com/dexidp/dex/issues/981) that they want to.

- **Keep Dex** in our tests and demo: it is small, and has no database.
- **Say it in the documents:** with Dex, refresh suits people who use one device.
- **Test a second issuer when we build refresh.** Keycloak is the best candidate: many companies have it
  already, and by its source it does all of the above. It is too heavy to become our default.

krm-foyer does not install an issuer. People bring their own, so this is about advice and tests, not about
replacing a part of krm-foyer.

## What the Kubernetes API server can do

Kubernetes [says it itself](https://kubernetes.io/docs/reference/access-authn-authz/authentication/#openid-connect-tokens):
an ID token "can't be revoked, it's like a certificate so it should be short-lived (only a few minutes)".
The API server does not ask the issuer about a token and cannot receive a logout message. It also cannot
check that a token is used by the one it was made for (DPoP, or a token bound to a certificate), and we found
no proposal to add that.

What it does have, from weak to strong:

| | How | Limits |
| --- | --- | --- |
| **Only tokens for krm-foyer** | `audiences` in the authentication configuration. Our fixture does this | A leaked krm-foyer token still works |
| **Only short tokens** (T1) | One rule: `claims.exp - claims.iat <= 600` | It works for those 10 minutes |
| **Block one person or session** | A rule in the same file, which the API servers reload by themselves | By hand, on every API server. For emergencies |
| **Ask a service on every request** (T6) | An [authorization webhook](https://kubernetes.io/docs/reference/access-authn-authz/webhook/) before RBAC, which can say no | See below |

**The webhook is the callback.** Issuers with sessions put a session ID (`sid`) in the token. The API
server can copy it to the user's `extra` fields and pass it to a webhook, which refuses a session that was
signed out. krm-foyer's records could answer that. It is the only way to stop a leaked ID token at once.

It costs something:

- It needs control over the API server's settings, which many managed clusters do not give.
- Our service would be in the path of every matching request. If it is down, those fail, or the check is skipped.
- Answers are kept for 5 minutes unless that is turned off, and then each request costs a question.
- Members of `system:masters` are never asked about.
- It sees new requests only. Watches that are open go on; krm-foyer [checks those it serves](../bounds.md#the-recheck).

An *authentication* webhook cannot do this beside the built-in check: a token that one of them accepts is
accepted. Changing the issuer's signing keys is no quick way out either: an API server keeps the keys it has
until it meets a token with a key it does not know.

**So: T1 for everyone. T6 is an extra for people who run their own API server and need it.**

## Recommended order

1. **Sessions in Valkey** (S1 to S5, L1, L2, R1 to R6), as [designed](logout-across-pods.md). It is needed with
   every issuer, and waits for nothing else on this page.
2. **Short tokens with refresh** (T1 to T5). Valkey makes this simpler than the
   [present design](../live-access.md#part-2-refresh): the refresh token can stay on the server, encrypted
   with a key that only the browser's cookie has. The two extra cookies of that
   design go away, and so do most of their races. Two tabs that refresh at once still need a lock.
3. **Listen to the issuer's logout** (S6), for issuers that send it, and sign out there too (S7).
4. **The API server's webhook** (T6), if someone asks for it.

## To decide

1. **Go on with step 1 as designed?** Recommended: yes. Nothing found here changes it, apart from the
   details added to the design.
2. **Is refresh the step after that?** Recommended: yes, with 10-minute tokens and Keycloak as a second issuer
   in the tests.
3. **Is the webhook worth building?** Recommended: not now. Document the 10-minute rule first.

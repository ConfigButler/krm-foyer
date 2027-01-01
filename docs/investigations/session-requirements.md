# What sessions need, and who can provide it

**Status (2027-01-01): decided on two points.** Sessions are recorded in Valkey, and krm-foyer gets a webhook
that lets the API server ask whether a token's session has ended. The rest is advice. This page lists what krm-foyer wants from sessions, and compares
who could provide it: krm-foyer itself, an existing Go project, another issuer than Dex, or the Kubernetes
API server. The design it leads to is in [sessions in Valkey](logout-across-pods.md).

What is said about other projects comes from their source and documents in December 2026. Nothing was run,
so test a project before you rely on it.

## In short

- **No single project does all of this.** Three things can leak or go on for too long, and each has a
  different owner (see below).
- **Keep our own session records in Valkey.** No Go library or proxy we found has a list of a person's
  sessions, "sign out everywhere" and open streams that end. What we need on top of Valkey is small.
- **Let the API server ask krm-foyer about each token.** By itself it cannot take a token back. People also use
  `kubectl`, with a token on their own disk that lasts a day. With this webhook, signing out ends that one too.
- **Short tokens with refresh come later,** and are no longer needed for signing out.
- **Dex can stay for tests and the demo.** It learned most of this in October 2026, except one thing: a
  second device breaks the refresh of the first. For people who need that, Keycloak fits best.

## Three things that have to end

"Signed out" sounds like one thing. It is three:

| What | Who can end it | If a copy leaks today |
| --- | --- | --- |
| **The krm-foyer session** (our cookie) | krm-foyer, with something all pods share | It works until the session ends, 8 hours at most, even after signing out |
| **An ID token** the API server accepts: krm-foyer's, or the one `kubectl` keeps on someone's disk | Nobody today. It runs out | It works at the API server until it runs out. With Dex's default that is a day |
| **The session at the issuer** | The issuer | Signing in again may need no password |

So a better issuer does not fix our cookie, and Valkey alone does not fix a leaked ID token.

## Requirements

**Must** is needed before we call sign-out done. **Next** is the step after that.
**Later** is good to have.

### Signing out

| | Requirement | When |
| --- | --- | --- |
| S1 | Once a sign-out is confirmed, every pod refuses new requests with that cookie, and with any copy of it | Must |
| S2 | Open streams and watches of that session end within 10 seconds, on every pod | Must |
| S3 | A person chooses: this session, or all of their sessions. All includes `kubectl` | Must |
| S4 | A sign-out that could not be completed says so. krm-foyer never claims more than is true | Must |
| S5 | Nobody can end or see another person's sessions, and no other website can trigger a sign-out | Must |
| S6 | Ending the session at the issuer, or by an administrator there, also ends it here | Later |
| S7 | Signing out here can also end the session at the issuer, so that the next person at a shared computer has to sign in | Later |

### Seeing your sessions

| | Requirement | When |
| --- | --- | --- |
| L1 | A person sees their open sessions: browser and system, when it began, when it was last used, when it ends. This one is marked | Must |
| L2 | The list shows no identifier that could be used for anything | Must |

### Tokens outside the browser

An application on krm-foyer's origin may offer people a kubeconfig, as gitops-api does. That file holds no
secret: it starts a login plugin, which gets a token from the issuer and keeps it on the person's disk.
krm-foyer never sees that login. So far, nothing can end it.

| | Requirement | When |
| --- | --- | --- |
| K1 | After signing out everywhere, the API server refuses every token issued to that person before, `kubectl`'s too, within 15 seconds | Must |
| K2 | After signing out of one browser session, it refuses the token of that session, and no other | Must |
| K3 | Signing in again works at once | Must |
| K4 | The person's list shows that `kubectl` is signed in, since when, and when it was last used | Must |
| K5 | krm-foyer can only take access away. It never gives access, and never says who somebody is | Must |
| K6 | It works for Kubernetes and for kcp | Must |
| K7 | If krm-foyer is down, administrators and the cluster's own parts still work | Must |

### Long sessions with short tokens

| | Requirement | When |
| --- | --- | --- |
| T1 | ID tokens can be short, such as 10 minutes, and the API server refuses longer ones itself | Next |
| T2 | A session still lasts a working day, because krm-foyer refreshes the token | Next |
| T3 | Signing in on a phone does not end the session on the laptop | Next |
| T4 | Someone who is disabled at the issuer loses access within one token life | Next |
| T5 | Refresh tokens never reach the browser. Signing out revokes the one of that session | Next |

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
| K1 to K7, ending a token | **Answers the question** | No | **Asks it** |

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
| **Only tokens for known clients** | `audiences` in the authentication configuration. Our fixture does this | A leaked token of such a client still works |
| **Only short tokens** (T1) | One rule: `claims.exp - claims.iat <= 600` | It works for those 10 minutes, and `kubectl` then needs refresh |
| **Block one person** | A rule in the same file, which the API servers reload by themselves | By hand, on every API server. For emergencies |
| **Ask a service on every request** (K1 to K7) | An [authorization webhook](https://kubernetes.io/docs/reference/access-authn-authz/webhook/) before RBAC, which can say no | It has to be fast and up. See below |

### The webhook

**How it would work.** This is a design from reading the source. It has not been run yet.

1. The API server checks the token itself, as now. Its configuration copies four claims to the user's `extra`
   fields: the issuer, the subject, the client, and when the token was issued.
2. Before RBAC, it sends those to krm-foyer, which looks in Valkey.
3. krm-foyer answers *no* if that session ended, or if the person signed out everywhere after the token was
   issued. Otherwise it answers *no opinion*, and RBAC decides as always. It never answers *yes*.

**Person, client and time of issue name a token,** with any issuer and without its help. So this works with
Dex as it is today. Signing in again gives a later time, and works at once.

**Refresh is the exception.** A `kubectl` that holds a refresh token gets a new, later token after the
sign-out. For those, krm-foyer also has to remember the issuer's session ID (`sid`), which stays the same. Dex
has that only with its experimental sessions. gitops-api's kubeconfig asks for no refresh token, so it is not
affected.

**An authorization webhook, not an authentication webhook.** The second would have to replace the API server's
own check of the token, so krm-foyer would decide who people are. This one leaves that where it is (K5). Note
that whoever takes over krm-foyer could make it answer *yes*, and the API server would believe it. So the
webhook is a listener of its own, which only the API servers can reach.

| | Kubernetes 1.37 | kcp 0.34 |
| --- | --- | --- |
| Turned on by | A file, `--authorization-config` | Flags: `--authorization-webhook-config-file` |
| Asked before RBAC | By its place in the file | **Only with `--authorization-order=Webhook,RBAC`.** By default RBAC goes first, and the webhook is not asked about what RBAC allows |
| Which requests are sent | Only those that match a rule, so only people's own | All of them, kcp's internal ones too |
| If krm-foyer does not answer | Our choice. *Deny* fits, since only people's own requests are sent (K7) | **The request goes on to RBAC.** An ended token then works again, and there is no setting for it |
| How long an answer is kept | 30 seconds for *no opinion*, unless set shorter | The same, with a flag |

- **Set the time an answer is kept to 5 seconds** (`unauthorizedTTL`). That bounds both the delay after a
  sign-out and the number of questions.
- **Members of `system:masters` are never asked about,** on either.
- **New requests only.** A `kubectl get -w` that is open goes on until the API server ends it, after 30 to 60
  minutes by default. krm-foyer [checks those it serves itself](../bounds.md#the-recheck).
- **Managed clusters mostly do not allow these settings.** That is accepted: krm-foyer is for people who run
  their own API server or kcp. Without the webhook it still works, and says what signing out then does not end.

## The order

1. **Sessions in Valkey, and the list** (S1 to S5, L1, L2, R1 to R6), as [designed](logout-across-pods.md).
2. **The webhook** (K1 to K7), on the same Valkey. It starts with a trial on Kubernetes and on kcp, because the
   section above is read and not tried.
3. **Listen to the issuer's logout** (S6), for issuers that send it, and sign out there too (S7).
4. **Short tokens with refresh** (T1 to T5), for noticing disabled accounts. Valkey makes this simpler than the
   [present design](../live-access.md#part-2-refresh): the refresh token can stay on the server, encrypted
   with a key that only the browser's cookie has. The two extra cookies of that design go away, and so do most
   of their races.

## Still open

1. **kcp goes on when the webhook is down.** Is that acceptable, with several krm-foyer pods, or do we ask kcp
   for the configuration file that Kubernetes has? Recommended: accept it, write it down, and ask kcp.
2. **A second issuer in our tests,** Keycloak, once we build refresh. Not before.

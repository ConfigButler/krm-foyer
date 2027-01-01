# Sessions in Valkey

**Status (2027-01-01): decided, and being built.** krm-foyer keeps a record of every open session in
Valkey. Signing out removes the record, and a session without a record is refused, on every pod. People
can see where they are signed in, and choose between signing out here and signing out everywhere.

Before this, signing out at one pod did nothing at the others, and a copied cookie went on working. The
notices between pods from [#85](https://github.com/ConfigButler/krm-foyer/pull/85) solved only the first
of those, and go away again. The rest of this page is the design, and then the options it was chosen from.
What it has to do, and why no existing project does it for us, is in [the requirements](session-requirements.md).

## A list of open sessions, not of ended ones

The first idea was a list of sessions that ended. Showing people their sessions needs a list of the open
ones, and that list is also the safer one:

| | List of ended sessions | List of open sessions (chosen) |
| --- | --- | --- |
| The store loses its data | Signed-out sessions work again | Everyone signs in again |
| "Where am I signed in?" | Cannot be answered | Is the list |
| "Sign out everywhere" | Needs a second kind of entry | Removes that person's records |

## What is stored

One record per session, which removes itself when the session ends:

- **Its name** is made of two hashes: one of the person (issuer and subject) and one of the session's ID.
- **Its content** is when the session began and ends, when it was last used, and the browser and system,
  such as "Firefox on Linux". It is sealed with a key derived from the session keys, for this use alone.
- **Never in it:** a token, a cookie, a session ID, a CSRF token, a name or an email address.

The cookie still holds the session itself. So whoever can read the store cannot sign in with what is
there, and whoever can write to it cannot make a session: that takes the session keys. What a reader can
see is how many sessions a person has, if they already know that person's issuer and subject.

## The rules

1. **Signing in** writes the record before the cookie is set. If that fails, the login fails.
2. **Every request** asks Valkey whether its session is still there. So once a logout is answered, no pod
   accepts a new request with that cookie, or with a copy of it. Requests never share one question, since
   the answer could then be from before the logout. Only the checks of open streams may.
3. **Open streams** ask again at each session check, and end within 5 seconds, 10 at worst.
4. **Signing out here** removes one record. **Signing out everywhere** removes all records of that person
   in one step. A login that comes after it is a new session, and stays.
5. **Signing in again in the same browser** removes the record of the session it replaces.

## When Valkey is down

| | What happens |
| --- | --- |
| A session this pod saw in Valkey less than 10 minutes ago | Goes on, streams too |
| Any other session | 503, "try again later". The cookie stays, so it works again once Valkey is back |
| Signing in | Refused, with a page that says why |
| Signing out here | The browser's cookie is cleared, this pod refuses the session at once, and keeps trying to remove the record |
| Signing out everywhere | Answered with "not confirmed, try again". It never says "done" when it is not |
| A pod that starts | Is not ready until it has reached Valkey once, so a rollout waits and the old pods go on serving |

**One case stays open:** Valkey is down when someone signs out, and that pod stops before Valkey is back.
Then the record stays, and a copy of the cookie works again until the session ends. So while Valkey is
down, the answer to a sign-out says that it holds in this browser, and is not yet confirmed everywhere.

The 10 minutes are a trade. Shorter turns a restart of Valkey into an outage of krm-foyer. Longer leaves a
session usable for longer, if it was ended on another pod just before Valkey went down.

## Valkey itself

- **Installed as gitops-reverser does it:** the official `valkey` chart, with a password from a Secret
  that exists already. krm-foyer's chart takes an address and that Secret; it does not install Valkey.
- **Stricter in three ways,** because sign-outs depend on it: TLS unless it is turned off by name, a Valkey
  user that can reach only krm-foyer's own keys and only the commands it needs, and data on disk.
- **Full memory must be an error** (`maxmemory-policy noeviction`, Valkey's default). A Valkey that throws out
  keys to make room would sign people out at random.
- **For production,** the same chart runs a primary with replicas, Sentinel and a proxy in front, still
  behind one address. A failover can lose the last moment of writes, and a logout may be one of them.

## With one replica, Valkey is optional

Without it, krm-foyer is what it is today: small, with nothing to run beside it. A logout then clears the
cookie and ends the open streams, but a copied cookie works until the session ends, and there is no list
of sessions. **More than one replica needs Valkey**: the chart refuses to install without it.

## What it costs

- One short question to Valkey for each request.
- Valkey is one more thing to run, secure and update.
- The first rollout that turns it on signs everyone out once, since their sessions have no record. Until
  the last old pod is gone, someone who signs in at an old pod may have to do it again.
- The ID token itself is not taken back. If it leaks, the API server accepts it until it runs out, which
  only [short tokens](session-requirements.md#what-the-kubernetes-api-server-can-do) limit.

## How it was chosen

### Two problems, not one

| | What goes wrong | How long today |
| --- | --- | --- |
| **1. Open streams** | Someone signs out. Another tab, whose stream is on another pod, goes on showing live data | Up to `-max-response-duration`: 30 minutes |
| **2. Copied cookies** | Someone signs out. A copy of their cookie, taken earlier, still signs in | Until the session ends: 8 hours, or the ID token's expiry if that is sooner |

Problem 1 comes with several pods. Problem 2 is there with one pod too, and is a
[documented limit](../design.md#sessions): the session is in the cookie, so no pod knows that it ended.

Problem 1 is small. After a logout the browser has no cookie, so a stream that is cut cannot come back.
Problem 2 is the serious one for security, and only a shared list solves it.

### The options compared

| | 1. Streams on other pods end | 2. A copied cookie stops working | New things to run |
| --- | --- | --- | --- |
| **A. Pods tell each other** (#85) | Within 10 seconds | No | None, but a port, a Service and a NetworkPolicy rule |
| **B. A shorter limit, and tabs that tell each other** | At once in tabs that use the helper; otherwise within 10 minutes | No | None |
| **C. A shared list of ended sessions** | Within seconds | **Yes, within seconds** | Redis or Valkey |
| **D. Short tokens with refresh** | Within one token lifetime | Partly | None |

#### A. Pods tell each other

The pod that handles the logout sends a sealed notice to every other pod, at once and again after 30
seconds.

- It is built and tested. It is also about 550 lines of code for problem 1 alone, without its tests.
- It allows at most 8 replicas, and going from one replica to several is a special case.
- A pod that misses both notices goes on for up to 30 minutes.

#### B. A shorter limit, and tabs that tell each other

- **`-max-response-duration` becomes 10 minutes.** The setting exists. A stream that is cut opens again
  by itself, with a fresh snapshot.
- **On logout, `foyer.js` tells the other tabs of that browser** to close their streams
  (`BroadcastChannel`). That covers the likely case: a second tab on a shared computer.

What it leaves: a page that does not use the helper shows data for up to 10 minutes more. Each stream also
reconnects three times as often: 1800 streams make about 3 reconnects a second, if they are spread out.
Streams that were opened together are also cut together, so the limit should vary a little per stream.

#### C. A shared list of ended sessions

On logout, krm-foyer writes the session to a list that every pod reads, and each pod refuses a session
that is on it. It was the only option that solves both problems, and the one chosen. It then became the
list of open sessions above, which answers more with the same store.

It would also help later. [Refresh](../live-access.md#part-2-refresh) has to share a refreshed token
between pods for a minute, and limits per session could count over all pods.

#### D. Short tokens with refresh

With 10-minute tokens, a stream ends when its token does. But B gives the same limit without refresh. With
Dex, signing in on a phone also signs out the laptop at its next refresh. A copied session cookie dies
after 10 minutes, but a copied refresh cookie can live on.

Refresh is worth building for longer sessions and for noticing disabled accounts. It is no reason to
hurry for logout.

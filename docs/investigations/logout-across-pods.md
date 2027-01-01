# What a logout has to reach

**Status (2027-01-01): a decision to make. Nothing here is built except option A, which waits
unmerged in [#85](https://github.com/ConfigButler/krm-foyer/pull/85).**

With several pods, signing out at one pod does nothing at the others. This page compares four ways to
deal with that, from almost nothing to a store that every pod shares.

**The recommendation:** do not merge A. Build B now, which is small. Add C, a shared list of ended
sessions, once a stolen cookie has to stop working at logout. B is no detour on the way to C.

## Two problems, not one

| | What goes wrong | How long today |
| --- | --- | --- |
| **1. Open streams** | Someone signs out. Another tab, whose stream is on another pod, goes on showing live data | Up to `-max-response-duration`: 30 minutes |
| **2. Copied cookies** | Someone signs out. A copy of their cookie, taken earlier, still signs in | Until the session ends: 8 hours, or the ID token's expiry if that is sooner |

Problem 1 comes with several pods. Problem 2 is there with one pod too, and is a
[documented limit](../design.md#sessions): the session is in the cookie, so no pod knows that it ended.

Problem 1 is small. After a logout the browser has no cookie, so a stream that is cut cannot come back.
Problem 2 is the serious one for security, and only a shared list solves it.

## The options

| | 1. Streams on other pods end | 2. A copied cookie stops working | New things to run |
| --- | --- | --- | --- |
| **A. Pods tell each other** (#85) | Within 10 seconds | No | None, but a port, a Service and a NetworkPolicy rule |
| **B. A shorter limit, and tabs that tell each other** | At once in tabs that use the helper; otherwise within 10 minutes | No | None |
| **C. A shared list of ended sessions** | Within seconds | **Yes, within seconds** | Redis or Valkey |
| **D. Short tokens with refresh** | Within one token lifetime | Partly | None |

### A. Pods tell each other

The pod that handles the logout sends a sealed notice to every other pod, at once and again after 30
seconds.

- It is built and tested. It is also about 550 lines of code for problem 1 alone, without its tests.
- It allows at most 8 replicas, and going from one replica to several is a special case.
- A pod that misses both notices goes on for up to 30 minutes.

### B. A shorter limit, and tabs that tell each other

- **`-max-response-duration` becomes 10 minutes.** The setting exists. A stream that is cut opens again
  by itself, with a fresh snapshot.
- **On logout, `foyer.js` tells the other tabs of that browser** to close their streams
  (`BroadcastChannel`). That covers the likely case: a second tab on a shared computer.

What it leaves: a page that does not use the helper shows data for up to 10 minutes more. Each stream also
reconnects three times as often: 1800 streams make about 3 reconnects a second, if they are spread out.
Streams that were opened together are also cut together, so the limit should vary a little per stream.

### C. A shared list of ended sessions

On logout, krm-foyer writes the session's handle to the store, until the time the session would have
ended anyway. Every pod refuses a session that is on the list, for new requests and for open streams.

**One rule, and easy to explain: a session on the list is over.** It solves both problems.

- **Requests need not wait for the store.** Each pod keeps a copy of the list in memory and reads what
  was added every few seconds. Open streams already ask every 5 seconds whether their session goes on,
  and would ask this copy.
- **The list is small.** It holds only sessions that ended early, and each entry removes itself. Ten
  thousand logouts in 8 hours are about 1 MB (an estimate).
- **No secret is in it.** The handle is a hash of the session's ID, and nobody can sign in with it.
- **It needs no Redis cluster.** One small instance that writes to disk is enough, if krm-foyer carries on
  without it (see below).

What it costs is mostly not code. Somebody has to run the store, give krm-foyer a password for it,
protect it on the network, and keep it updated. Today krm-foyer needs no storage at all, which makes
it easy to install.

It would also help later. [Refresh](../live-access.md#part-2-refresh) has to share a refreshed token
between pods for a minute, and limits per session could count over all pods.

### D. Short tokens with refresh

With 10-minute tokens, a stream ends when its token does. But B gives the same limit without refresh. With
Dex, signing in on a phone also signs out the laptop at its next refresh. A copied session cookie dies
after 10 minutes, but a copied refresh cookie can live on.

Refresh is worth building for longer sessions and for noticing disabled accounts. It is no reason to
hurry for logout.

## If it is C: three choices

**1. Sessions or persons?** A list of *sessions*: signing out on the laptop leaves the phone signed in, as
people expect. A list of *persons*, with the time they signed out, ends every older session of theirs.
That suits "sign out everywhere" or an administrator's button, and can be added to the same store later.

**2. What if the store is down?** Recommended: carry on with the last copy, and raise a metric. A logout
then reaches the other pods late, and B's limit still holds. The other choice is to refuse everyone,
which turns a small outage of the store into a full outage of krm-foyer.

**3. Required or optional?** Recommended: optional. Without a store, krm-foyer works as in B. It does mean
testing both ways, and saying clearly which one revokes a session.

One limit stays: if the store loses its data, signed-out sessions that have not yet expired work again.
That is why it has to write to disk.

## Why B first

- It closes most of problem 1 at once, for a small change.
- C needs it anyway, as what holds when the store is down or not installed.
- It makes the chart's work in [#86](https://github.com/ConfigButler/krm-foyer/pull/86) simpler: no port
  between pods, no extra Service, and no limit of 8 replicas because of notices.

**Go straight to C** if krm-foyer will soon be used where a stolen cookie is a real risk, or where "signed
out" has to mean that the session is dead. Then A is not needed either.

## What happens to the open pull requests

| | With B, or B and then C | If A stays |
| --- | --- | --- |
| [#84](https://github.com/ConfigButler/krm-foyer/pull/84), logins on any pod | Unchanged | Unchanged |
| [#85](https://github.com/ConfigButler/krm-foyer/pull/85), notices | Closed, replaced by B | Merged |
| [#86](https://github.com/ConfigButler/krm-foyer/pull/86), the chart | Reworked, and smaller | Unchanged |
| The measurements with two pods | Rollouts and a lost pod stay useful; the logout part is repeated | Unchanged |

## To decide

1. Does a copied cookie have to stop working at logout? If yes, C. If not yet, B.
2. If C: is the store optional, and does krm-foyer carry on without it? Recommended: yes to both.

# Sessions in Valkey

Without a store, a logout clears the browser's cookie, and a copy of that cookie works until the
session ends: up to 8 hours by default. With [Valkey](https://valkey.io), krm-foyer records which
sessions are open. A logout removes the record, and from that moment **no pod accepts the cookie, or any
copy of it**. Only a pod that cannot reach Valkey does not hear of it, and that lasts 10 minutes at most.
Signing out [everywhere](design.md#your-own-sessions) has the same limit. To have a logout end the token
at the API server as well, add [the token webhook](token-webhook.md).

This page is for whoever runs it. [The design](design.md#sessions-in-valkey) is the contract: what is
stored, when krm-foyer asks, and what each answer means. krm-foyer uses standard commands only, and is
tested with Valkey 9.2.

## What it costs

- **One more thing to keep running.** With Valkey down, nobody can sign in. Who is signed in goes on at a pod
  until 10 minutes after that pod last asked about their session, which it does at every request and every 5
  seconds for an open stream. After that, and at a pod that does not know the session, they wait until Valkey
  is back. Nobody is signed out by it.
- **One question for every request.** Valkey answers in well under a millisecond; the way there and back
  is most of it. Keep it in the same cluster.
- **Little memory:** less than a kilobyte for each open session.

## What krm-foyer needs of Valkey

| | Why |
| --- | --- |
| Persistence, with every write on disk before it is answered: `appendonly yes`, `appendfsync always` | Without it, a restart signs everyone out. With Valkey's default, `everysec`, a crash can bring back a session that ended in the last second |
| `maxmemory-policy noeviction` | Any other policy can remove a record to make room, and that signs somebody out |
| [A user of its own](../charts/krm-foyer/README.md#sessions-in-valkey), with a password | Whoever can write to these keys can end sessions, and undo a logout [if they also have the cookie](design.md#sessions-in-valkey) |
| TLS, with a certificate for the name in `valkey.address` | The password and every answer cross the network. krm-foyer checks the certificate and the name, and has no setting that skips that |
| A NetworkPolicy that admits krm-foyer's pods alone | The password is then the second lock, not the only one |
| One address, at which writes are accepted | krm-foyer does not speak to Sentinel, or to a cluster of shards. A read-only replica fails the check at the start |

At the start, krm-foyer tries every command it needs. What it cannot see is persistence and eviction: its
user may not read Valkey's configuration, on purpose. Check those yourself.

## Installing one

With the [official chart](https://github.com/valkey-io/valkey-helm). The e2e suite does the same with
[install-valkey.sh](../test/e2e/cluster/install-valkey.sh) and
[valkey-values.yaml](../test/e2e/cluster/valkey-values.yaml), which has every line of the table above; start
from that file, leave out its `admin` user, and name your own namespaces.

```bash
kubectl create namespace valkey
# Passwords without a line break at the end, and not as an argument, where others could read them.
umask 077
for user in default krm-foyer; do openssl rand -hex 24 | tr -d '\n' > "$user.password"; done
kubectl -n valkey create secret generic valkey-users \
  --from-file=default=default.password --from-file=krm-foyer=krm-foyer.password
kubectl -n krm-foyer create secret generic krm-foyer-valkey --from-file=password=krm-foyer.password
rm default.password krm-foyer.password
# The certificate for valkey.valkey.svc, from your own CA, as server.crt, server.key and ca.crt.
kubectl -n valkey create secret generic valkey-tls \
  --from-file=server.crt --from-file=server.key --from-file=ca.crt
kubectl -n krm-foyer create configmap valkey-ca --from-file=ca.crt
helm install valkey valkey --repo https://valkey.io/valkey-helm/ --version 1.1.1 \
  --namespace valkey -f valkey-values.yaml
```

Then set [`valkey`](../charts/krm-foyer/README.md#sessions-in-valkey) in krm-foyer's values.

## Turning it on

**Everyone signs in again once.** The cookies from before have no record, and a cookie without one is no
session. During that first rollout old and new pods serve side by side, and the old ones do not know of
records. So somebody who signs in at an old pod may have to do so again, and a logout at an old pod does not
reach copies. It also leaves streams that are open at other pods open, for up to `-max-response-duration`.
Signing out everywhere does not reach the old pods at all. All of it ends with the rollout. Scale
to zero first to rule it out.

The same happens when `valkey.keyPrefix` changes, or the address of another, empty Valkey is set. Turning it
off takes one replica, signs nobody out, and brings a copied cookie back to what it was without Valkey: good until its session
ends. Remove [the session key](design.md#rotating-the-session-keys) then too, if that matters.

**Turn it on with one replica, and raise `replicaCount` in a later upgrade.** In one upgrade, Kubernetes
first brings the old version up to the new number, so for a while there are several pods without Valkey:
until the new ones are ready, which they never are if, for example, the password is wrong.

**The password** is read at the start, and is in two Secrets: Valkey's (`valkey-users` above) and
krm-foyer's. To change it without a moment in which the two do not match, go by way of a second user:

1. Add a user with the same permissions to Valkey's values, and its password to Valkey's Secret. Upgrade
   Valkey, and see that it has restarted.
2. Set `valkey.auth.username` to the new user, put its password in krm-foyer's Secret, and restart krm-foyer.
3. Remove the old user from Valkey's values and Secret, and see that Valkey has restarted. Until then it
   still takes the old password.

## Calls to check what is open

With [`recheck.calls`](live-access.md#a-call-to-check-now), the pods tell each other about calls through one
channel, `<keyPrefix>:recheck`. krm-foyer's user needs these besides what it has. This is for the prefix
`krm-foyer`; two krm-foyers that share a Valkey each have a channel of their own:

```text
&krm-foyer:recheck +publish +subscribe +ping
```

They go after `resetchannels`, and `+…` after `-@all`. Without that setting krm-foyer uses none of them, so leave them out. Nothing is stored
for it. A pod that lost its connection checks everything it has open once it listens again.

A Valkey in cluster mode passes a message on to all of its nodes, whatever slot the name of the channel would have. So
one pod may publish at one node and another listen at the next. Between two nodes a message can get lost without
any pod noticing. Then, as for everything that nobody calls about, the timer finds what should have ended.

## When it is down

[The design has the table](design.md#sessions-in-valkey). For whoever is on duty:

- **Do not replace krm-foyer's pods while Valkey is down.** New ones do not become ready, and a pod that
  stops loses what it still had to write: with `krm_foyer_logouts_waiting` above 0, those are logouts, and a
  copy of those cookies works again until its session ends. A rollout waits by itself, as a new pod has to be
  ready first.
- **Nothing has to be done afterwards.** krm-foyer finds out within about a second, and writes what waited.
- **For about two minutes after it, a login can still fail,** though Valkey is well, and the user has to
  repeat it. While Valkey is away, some clusters do not refuse a connection to it, but send it nowhere (k3s
  does). The node remembers that, by the port the connection came from, and sends a new one from the same
  port nowhere too. krm-foyer makes a second attempt after half the time, and each from a port at random, so
  a login fails only if both meet such a port. Measured on k3s: 1 connection in 100 went nowhere, which costs
  a login 1 second, and 1 login in 20,000 failed.
- **If the data is lost,** everyone signs in again. A backup that is older than a logout brings that session
  back, for whoever has its cookie, and with the [token webhook](token-webhook.md) that session's token. So do
  not restore one: an empty Valkey is safe.

**When it answers and takes no writes,** everybody who is signed in goes on, nobody can sign in, and logouts
wait as above: until it takes writes again, the other pods accept a copy of those cookies. **Do not replace
krm-foyer's pods then either:** a new one does not become ready, and what waits in the old one is lost. krm-foyer's log has Valkey's reason: `MISCONF` or `OOM` for a disk or a memory that is full,
`NOREPLICAS` for a primary that has lost its replicas, `READONLY` for an address that leads to a replica.

**When its disk is slow,** it looks like a Valkey that is down for a moment, again and again. With
`appendfsync always` it writes every login and logout to disk before it answers anybody, so one slow write
holds up every question. krm-foyer waits 1 second for the answer to a question, and 2 for a login or a logout
([the design](design.md#sessions-in-valkey) has the details). If none comes, its log says that the session
store cannot be reached, or did not take a write, with `context deadline exceeded` or `i/o timeout` as the
reason. Who is signed in hardly notices, as the 10 minutes cover it, and some logins fail. Give Valkey a
faster disk; do not turn `appendfsync` down, which would bring ended sessions back after a crash.

**How fast it has to be.** `krm_foyer_session_store_question_duration_seconds` shows it. Up to 0.2 seconds
for each answer, everything works, with the [token webhook](token-webhook.md) too. From about 0.25 seconds a
new pod does not become ready, as it has 5 seconds for all that it tries. From about 0.45 seconds logins fail: one needs several answers within its 2
seconds. Above 1 second it counts as down.

**When only some connections hang,** as when a firewall or a Valkey that is full lets no new one through,
krm-foyer goes on with those that are open. Requests then take half a second and more, and neither the log
nor `krm_foyer_session_store_reachable` says so. The metric above does.

[Alert](bounds.md#reading-them) on `krm_foyer_session_store_reachable`, `krm_foyer_session_store_writable`
and `krm_foyer_logouts_waiting`.

## Running it for production

One Valkey pod with its data on a volume is enough for many: when it is replaced, it is away for some
seconds, which the 10 minutes cover. When its node is lost, it is away until the volume is attached
elsewhere, and for that time nobody can sign in.

The same chart can run a primary with replicas, where Sentinel makes another the primary when it fails, and
HAProxy gives the one address that always leads to it:

```yaml
replica: {enabled: true, replicas: 3, replicationUser: replication, minReplicasToWrite: 1}
sentinel: {enabled: true, monitorUser: replication, existingSecret: valkey-sentinel}
haproxy: {enabled: true}
```

- **`valkey.address` is then `valkey-haproxy.valkey.svc:6379`.** The Service `valkey` leads to any of the
  pods, the read-only replicas too.
- **HAProxy passes TLS through,** so the certificate must have that name as well, and the names of the
  pods ([the chart's own instructions](https://github.com/valkey-io/valkey-helm/blob/main/valkey/README.md)).
  The users for replication, and for HAProxy's check, are described there too.
- **The chart's NetworkPolicy does not cover HAProxy or Sentinel.** Write one for HAProxy that admits
  krm-foyer's pods alone; otherwise every pod can reach Valkey through it.
- **Replication does not wait.** A primary answers before its replicas have the write. So a logout in the
  last moment before a failover can be lost, and then a copy of that cookie works again.
  `minReplicasToWrite: 1` stops a primary that has lost all its replicas from taking logins and logouts;
  it does not close that gap.

**krm-foyer has not been tested with any of this.** Its tests run with one Valkey pod: stopped, restarted,
replaced and emptied. How long a failover is noticed, and what it loses, is for you to try before you rely
on it.

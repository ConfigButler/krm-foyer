# krm-foyer chart

Installs [krm-foyer](../../README.md): a Deployment, a Service for the origin, a Service for
metrics, the pod's service account, and a NetworkPolicy that admits traffic to krm-foyer's
ports alone. It runs one pod unless [`replicaCount`](#several-replicas) says more.
With `sharedWatches.resources` or `sharedWatches.namespacedResources` set, it also
creates the [shared-watch identity](../../docs/watches.md) and its grants: a ClusterRole
for the first, a Role in each named namespace for the second.

```bash
kubectl create namespace krm-foyer
kubectl -n krm-foyer create secret generic krm-foyer-oidc --from-literal=client-secret=...
kubectl -n krm-foyer create secret generic krm-foyer-session-keys \
  --from-literal=session-keys="$(head -c 32 /dev/urandom | base64)"
kubectl -n krm-foyer create secret tls krm-foyer-tls --cert tls.crt --key tls.key
helm install krm-foyer oci://ghcr.io/configbutler/charts/krm-foyer --version <release> \
  --namespace krm-foyer \
  --set publicURL=https://app.example.com \
  --set oidc.issuer=https://issuer.example.com,oidc.clientID=krm-foyer \
  --set oidc.clientSecret.secretName=krm-foyer-oidc,tls.secretName=krm-foyer-tls \
  --set sessionKeys.secretName=krm-foyer-session-keys
```

Sessions, and logins in progress, are sealed (AES-GCM) into the browser's cookies with the
keys in `sessionKeys`, so they survive an upgrade or a restart. Only with
[`valkey`](#sessions-in-valkey) does krm-foyer store something about them, and can a logout end one
everywhere. The chart never creates or changes that Secret: keys it generated would
change on every upgrade and end every session. Whoever can read it can read every
user's token from their cookie, so grant `get` on it to no one who should not have that.

To rotate, change the Secret and restart krm-foyer three times: add the new key on a line
after the old one; move it to the first line; remove the old one once what it sealed has
ended, after the longer of `sessionAbsoluteTimeout` and the ten minutes a login may take.
With the new key first at once, a pod that still has the old list cannot open new cookies
([why, and the emergency switch](../../docs/design.md#rotating-the-session-keys)).

A renewed `tls.secretName` is served to new connections within a minute or two, without a
restart ([a renewed certificate](../../docs/ingress.md#a-renewed-certificate)). A change to a CA
ConfigMap, `oidc.clientSecret` or `sessionKeys` needs one.

Login links may choose issuer options, such as Dex's connector, when `login` allows
them ([login parameters](../../docs/design.md#login-parameters)):

```yaml
login:
  authorizationParameters:
    connector_id: {default: audience, allowFromRequest: true, allowedValues: [audience, operator]}
    login_hint: {allowFromRequest: true}
  sessionClaims:
    connector: /federated_claims/connector_id
```

One krm-foyer can serve [several clusters](../../docs/clusters.md) that share a host. The
browser names one in the path, and the API server decides whether the user may use it:

```yaml
apiPath: /workspaces/{cluster}/data   # default: /k8s, or /k8s/clusters/{cluster}
kubernetes:
  server: https://clusters.example.com/clusters/{cluster}
  clusterNamePattern: "team-[a-z0-9-]+"   # optional
  caConfigMap: {name: clusters-ca}
```

Shared watches serve one cluster, so the chart refuses the two together. `apiPath` also works
for one cluster, without `{cluster}`. Route it to krm-foyer in the place of `/k8s`.

**Upgrading from 0.1:** `sessionKeys.secretName` is new and required, and
`bounds.sessionIdleTimeout` is gone; the schema refuses it. Everyone signs in again once,
after the first upgrade: the in-memory sessions of 0.1 end with its pod.

**Upgrading from 0.5:** what is open is now [checked again](../../docs/bounds.md#the-recheck)
every 30 seconds, and ends when its user may no longer read it. The settings are `recheck`,
for every open answer. `sharedWatches.tuning.recheckInterval` and `.decisionTTL` moved there,
and the schema refuses them in the old place:

```yaml
recheck: {interval: 30s, decisionTTL: 10s}   # the defaults
```

`krm_foyer_access_checks_total` and `krm_foyer_access_check_duration_seconds` have a new
label, `identity`: what they counted before is now `identity="shared"`, so add that to alerts
on them.

A yes from `/auth/check` is a `200`, where it was a `204`. The Traefik and nginx recipes take
both. In a page, the browser helper's `k8s()` says `signed-out` only when the session ended. A
401 from the cluster itself is now [`not-known-here`](../../docs/integration.md#what-a-request-can-answer).

The API server must accept ID tokens from that issuer for that client, and an ingress or
gateway must route `/auth`, `/k8s`, `/stream` and `/_foyer` on the application's origin
to the Service. [Deploy behind an existing Gateway](../../docs/gateway-api.md) goes through all
of it, with manifests; [ingress](../../docs/ingress.md) has the rules behind them.

Ask the issuer for every claim the API server's authentication configuration reads. The
default scopes are `openid email profile`; with Dex, a configuration that reads groups
needs `groups`, and one that reads `federated_claims` needs `federated:id`, or the API
server refuses every token after a login that succeeded:

```yaml
oidc:
  scopes: [openid, email, profile, groups, federated:id]
```

Without `tls.secretName`, krm-foyer serves plain HTTP behind the ingress, and the chart
needs `networkPolicy.from` to name the ingress's pods, since that hop carries session
cookies:

```yaml
networkPolicy:
  from:
    - namespaceSelector:
        matchLabels: { kubernetes.io/metadata.name: ingress }
      podSelector:
        matchLabels: { app.kubernetes.io/name: traefik }
```

## Sessions in Valkey

Without `valkey.address`, a logout clears the browser's cookie, and a copy of that cookie works until
the session ends. With it, krm-foyer records the open sessions in a [Valkey](https://valkey.io), and a
logout ends one at once, on every pod, for every copy. The chart does not install Valkey.
[Sessions in Valkey](../../docs/session-store.md) has what that Valkey must have, how to run one, and what
happens when it is down.

```yaml
valkey:
  address: valkey.valkey.svc:6379
  auth:
    username: krm-foyer
    secretName: krm-foyer-valkey   # with the key "password"
  tls:
    caConfigMap: {name: valkey-ca}   # the CA of Valkey's certificate; empty uses the system's
```

**Give krm-foyer a user of its own there.** It may touch its own keys and run what it uses, and nothing
else. This is that user in the official Valkey chart's values; the e2e suite runs with exactly this:

```yaml
auth:
  enabled: true
  usersExistingSecret: valkey-users   # a password for each, under the user's name
  aclUsers:
    default: # the chart's own probes, and nobody else
      permissions: "resetchannels -@all +ping"
    krm-foyer:
      permissions: "~krm-foyer:* resetchannels -@all +hello +watch +unwatch +multi +exec +getrange +set +del +expire +zadd +zrem +zrange +zcount +zscore +zremrangebyscore +zremrangebyrank +zunionstore"
```

`~krm-foyer:*` is `valkey.keyPrefix`. Two krm-foyers that share a Valkey each need a prefix and a user of
their own.

- **Valkey must write to disk at once, and never make room by removing keys:** `appendonly yes`,
  `appendfsync always` and `maxmemory-policy noeviction`. Otherwise a crash can bring back a session that
  has ended, or people are signed out. krm-foyer may not read Valkey's configuration, so it cannot warn you
  ([why each](../../docs/session-store.md#what-krm-foyer-needs-of-valkey)).
- **Pods are not ready until they have reached Valkey once** and done there all they will have to do. A
  wrong password, certificate or permission shows in the log, and a rollout waits: the old pods go on.
- **TLS is on, and the certificate and its name are checked.** `tls.enabled: false` sends the password in
  the clear, and whoever is between the two can undo a logout.
- **This chart's NetworkPolicy does not limit what krm-foyer connects to.** If one of your own does, admit
  Valkey's port. Valkey's policy must admit these pods.
- **Setting `valkey.address` signs everyone out once,** and so does changing `keyPrefix`
  ([turning it on](../../docs/session-store.md#turning-it-on)).

## Ended tokens at the API server

With `tokenWebhook.enabled`, the API server can ask krm-foyer about each request whether its token was
ended. Signing out then ends the token there too, and signing out everywhere ends those of `kubectl`. It
needs [`valkey.address`](#sessions-in-valkey), and does nothing until the API server asks: [signing out at the
API server too](../../docs/token-webhook.md) has all of it, for Kubernetes and for kcp.

```yaml
tokenWebhook:
  enabled: true
  tls: {secretName: krm-foyer-webhook-tls}   # for <fullname>-webhook.<namespace>.svc
  clientCAConfigMap: {name: krm-foyer-webhook-client-ca}   # a CA for nothing else
  tokenLifetime: 24h   # the longest your issuer's ID tokens last
  service: {clusterIP: 10.43.0.213}   # free, in your Service range
networkPolicy:
  webhookFrom: []   # the API servers' addresses; empty admits everybody, and the certificate decides
```

The Service `<fullname>-webhook` has port 443, where `<fullname>` is the name of the
Deployment: the release's own if that has `krm-foyer` in it, and `<release>-krm-foyer` otherwise. For kcp, set `service.clusterIP: None`, and use port 8444
([why](../../docs/token-webhook.md#3-kcp-asks-krm-foyer)). Both certificates can be renewed without a restart.

## Calls to check what is open

What somebody has open ends within a minute after they lost access. With `recheck.calls.enabled`, a program that
changes access can [call krm-foyer](../../docs/live-access.md#a-call-to-check-now), and then it is two seconds. Any pod takes the call,
at the Service `<fullname>-recheck`, port 443: `krm-foyer-recheck` for a release `krm-foyer`, and
`demo-krm-foyer-recheck` for a release `demo`.

```yaml
recheck:
  calls:
    enabled: true
    tls: {secretName: krm-foyer-recheck-tls}   # for <fullname>-recheck.<namespace>.svc
    clientCAConfigMap: {name: krm-foyer-recheck-client-ca}   # a CA for the callers alone
networkPolicy:
  recheckFrom: []   # the callers' pods; empty admits everybody, and the certificate decides
```

With `valkey.address`, give krm-foyer's user in Valkey
[one channel more](../../docs/session-store.md#calls-to-check-what-is-open) first. Both certificates can be renewed without a restart.

## Several replicas

**Run two for people who count on it:** then an upgrade or a lost pod is no outage
([measured](../../docs/bounds.md#measured-a-rollout-and-a-lost-pod)). `replicaCount` is 1 by default. More than one needs [`valkey.address`](#sessions-in-valkey), and the
chart refuses it without: that is where a pod finds out that a session ended at another. Any pod can
then serve any user, and no sticky sessions are needed
([how that works](../../docs/several-replicas.md)).

**How an update goes depends on Valkey, not on the number.**

| | |
| --- | --- |
| With Valkey, one replica or more | The new pod is ready before an old one stops, and the old one serves on for 10 seconds while the cluster stops sending it connections. Its streams then end, and open again at the other pods. Needs Kubernetes 1.30 or later |
| Without | The pod is stopped before the next one starts. Nobody is signed out, but for some seconds nothing answers. Two pods side by side would be worse: after a logout at one, streams at the other go on |

Two or more replicas add:

- **A disruption budget,** so that a node drain takes one pod at a time
  (`podDisruptionBudget.enabled`).
- **A preference for different nodes** (`topologySpreadConstraints`). It does not insist. Your own
  list replaces it, and a constraint without a `labelSelector` counts this release's pods.
  `helm upgrade --reuse-values` from a chart version without this value leaves it out.

Before you raise it:

- **Set `valkey.address` first, with one replica, and raise `replicaCount` in a later upgrade.** In one
  upgrade, Kubernetes first brings the old version, which knows nothing of Valkey, up to the new number.
  Until those pods are replaced, a logout at one leaves streams at the others open. If the new pods do not
  become ready, for a wrong password for example, that goes on. Scaling to zero first rules it out too.
- **Without Valkey, no `kubectl scale` and no autoscaler.** The chart cannot refuse those, and a logout
  then does not reach the other pods.
- **Size for one pod less.** When a pod stops, all its streams open again on the others. Two pods
  with a `maxStreams` of 2000 are good for 2000 streams in all.
- **Every limit in `bounds` is per pod,** so a session gets at most that many times as much.
- **Scrape every pod.** The metrics Service answers from one of them. A ServiceMonitor scrapes its
  endpoints, which is each pod.

## Values

[values.yaml](values.yaml) documents every value, and
[values.schema.json](values.schema.json) checks them: a misspelt key or a missing
required value fails the install.

What the chart will not do:

- **Grant the pod's service account anything, or mount its token.** krm-foyer never
  sends a request as its pod. `serviceAccount.automountToken` exists for the e2e
  fixture's bait, which makes that account cluster-admin to prove nothing falls back
  to it.
- **Use the pod's account as the shared-watch identity.** The binary allows it when
  pointed at the projected token; the chart refuses, so the pod's account stays bound
  to nothing.
- **Create the session keys.** They must outlive every upgrade.
- **Install Valkey,** or take its password as a value. It comes from a Secret.

The tests are in [cmd/krm-foyer/chart_test.go](../../cmd/krm-foyer/chart_test.go): the
rendered arguments parsed by the binary's own flag parsing, the schema's refusals, who
may reach each port, and the grants. `task lint-helm` lints it.

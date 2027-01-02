# krm-foyer chart

Installs [krm-foyer](../../README.md): one Deployment with one replica, a Service for the origin, a Service for metrics, the pod's service account, and
a NetworkPolicy that admits traffic to krm-foyer's ports alone.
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
keys in `sessionKeys`, so they survive an upgrade or a restart; nothing about them is stored in
the cluster. The chart never creates or changes that Secret: keys it generated would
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
- **Run more than one replica.** Sessions and logins would survive it, but the
  per-session bounds and logout's reach are still each pod's own
  ([roadmap](../../docs/roadmap.md#order-of-work)).

The tests are in [cmd/krm-foyer/chart_test.go](../../cmd/krm-foyer/chart_test.go): the
rendered arguments parsed by the binary's own flag parsing, the schema's refusals, and
the grants. `task lint-helm` lints it.

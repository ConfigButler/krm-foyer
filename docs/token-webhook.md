# Signing out at the API server too

Signing out of krm-foyer ends a session, and the API server knows nothing of it. Whoever has a copy of
the token can use it until it expires, and so can `kubectl` with a token of its own. With the token
webhook, **the API server asks krm-foyer about each request whether its token was ended**, before it asks
RBAC. So signing out here also ends this session's token, and signing out everywhere ends every token of
that person, `kubectl`'s too.

krm-foyer can only take access away. It answers "denied" or "no opinion", and has no way to say
"allowed": after "no opinion", RBAC decides as without it.

This page is for whoever runs the API server. [The design](design.md#ended-tokens-at-the-api-server) is
the contract. It works with Kubernetes and with kcp, and the e2e suite runs both, with the files that this
page shows. Most managed clusters do not let you configure what it needs: the authentication and the
authorization of the API server.

## What people notice

- **After signing out everywhere, `kubectl` says `Forbidden`.** It goes on with the token that it saved,
  and does not notice that it has to sign in again. People have to make it forget the token. With the
  kubelogin plugin that is `kubectl oidc-login clean`. The page after signing out says so.
- **For 5 seconds after signing out everywhere, a new sign-in with `kubectl` is refused too,** and for up
  to 10 if the issuer's clock is behind. Signing in again in the browser works at once.
- **The [list of sessions](design.md#your-own-sessions) shows `kubectl`**, and any other program with a
  token of that person: since when, and when it was last used.

## What it does not end

- **A program with a refresh token gets itself a new token,** without asking anybody, and that one is
  good. `kubectl` does so if its plugin asks the issuer for `offline_access`. Ending a refresh token is the
  issuer's to do. Do not ask for `offline_access` if signing out has to hold.
- **What is open already.** The API server asks when a request starts. A `kubectl get --watch` or
  `kubectl exec` goes on until it ends by itself. What is open through krm-foyer ends within seconds.
- **Tokens that are not from your issuer:** service accounts and client certificates. The API server does
  not ask about them.
- **For some seconds, the token itself.** The API server keeps an answer, for 5 seconds as configured
  below, and Kubernetes keeps what it decided about an impersonation for 10.

## When krm-foyer does not answer

It answers within a second, whatever happens, also when Valkey hangs. If all of its pods are gone:

| | Kubernetes, as configured below | kcp |
| --- | --- | --- |
| Administrators with a certificate, controllers, nodes, service accounts | Go on. They are never asked about | Go on, without a wait if kcp asks [as below](#3-kcp-asks-krm-foyer) |
| People with a token from your issuer | **Are refused,** with a 500, after up to 3 seconds (`timeout`), until it is back | Go on |
| A token that was ended | Is refused | **Is let in again**, if RBAC allows it, until krm-foyer is back. kcp has no setting for that |

`failurePolicy: NoOpinion` makes Kubernetes do as kcp does. It is a choice between people who cannot work
while krm-foyer is away, and ended tokens that work meanwhile. Either way, run
[two pods](several-replicas.md), and keep an administrator's certificate.

**kcp waits 30 seconds for a webhook that does not take its connection, with every request of everybody,**
and has no setting for that. So its Service needs `clusterIP: None`. The name of such a Service stands for
the pods that are ready, and without one there is no name, and nothing to wait for. A Service with an address
can keep it when it has no pods, and on many networks nobody then answers there. What is left is a pod that
stops answering without closing its connections: it hangs, or its node or network is gone. kcp then waits until
it notices, for 45 seconds in a trial with one pod, and after that goes on without krm-foyer.

**When krm-foyer answers, and cannot ask Valkey:** a token that this pod last saw open less than 10
minutes ago goes on, as [a session does](design.md#sessions-in-valkey). Any other is denied.

## Setting it up

You need krm-foyer with [Valkey](session-store.md), and for the order of things:

1. Make the certificates, and turn the webhook on in krm-foyer.
2. Have the API server say which token it is about.
3. Have it ask krm-foyer.

**Do step 1 in an upgrade of its own.** First upgrade krm-foyer to a version that has the webhook, without
turning it on, and see that the old pods are gone. An older version ends no token, and does not say so.
Whoever signs out at such a pod, while one with the webhook already runs, has a token that krm-foyer takes
for a good one. If you did both in one upgrade, **you have to wait one lifetime of a token** after it, before
step 3. Then those tokens have expired.

**With step 3, people may have to sign in again once.** krm-foyer does not know what happened to tokens
from before step 1, so it denies them. Sessions of krm-foyer's own go on if they began after step 1. If you
wait one lifetime of a token between 1 and 3, nobody notices.

**Turning it off and on again is like the first time.** Without the webhook, signing out ends no token. So
krm-foyer then drops its record of since when it knows of every sign-out, and it begins a new one when the
webhook is on again. Everybody with a token from before that signs in again. Undo step 3 before you turn it
off: otherwise it is as if [krm-foyer did not answer](#when-krm-foyer-does-not-answer). Going back to a
version without the webhook is different, as that does not drop the record: wait one lifetime of a token
before you do step 3 again. All krm-foyer pods with one `valkey.keyPrefix` need the webhook, or none.

### 1. krm-foyer

**Whoever can ask the webhook can find out whether somebody's token was ended,** and can put programs
in their list. So it has a listener of its own, which takes client certificates of one CA only. Use a CA
for nothing but this, and give no certificate of it to anybody else. Never use the cluster's own CA: every
node and every administrator has a certificate of that one.

```bash
openssl req -x509 -newkey rsa:2048 -nodes -days 3650 -subj "/CN=krm-foyer API servers" \
  -keyout client-ca.key -out client-ca.crt
openssl req -newkey rsa:2048 -nodes -subj "/CN=api-server" -keyout api-server.key -out api-server.csr
openssl x509 -req -in api-server.csr -CA client-ca.crt -CAkey client-ca.key -CAcreateserial -days 365 \
  -extfile <(printf 'extendedKeyUsage=clientAuth') -out api-server.crt
kubectl -n krm-foyer create configmap krm-foyer-webhook-client-ca --from-file=ca.crt=client-ca.crt
```

The certificate that krm-foyer serves, for `krm-foyer-webhook.krm-foyer.svc`, can come from any CA, such
as cert-manager's:

```bash
kubectl -n krm-foyer create secret tls krm-foyer-webhook-tls --cert webhook.crt --key webhook.key
```

```yaml
tokenWebhook:
  enabled: true
  tls: { secretName: krm-foyer-webhook-tls }
  clientCAConfigMap: { name: krm-foyer-webhook-client-ca }
  tokenLifetime: 24h
  service: { clusterIP: 10.43.0.213 }
```

- **`tokenLifetime` is how long your issuer's ID tokens last,** at most. Dex's last 24 hours unless told
  otherwise. krm-foyer remembers a sign-out for that long, and denies a token that is older. If yours last
  longer, people are signed out early. Have the API server hold the issuer to it, in step 2.
- **`clusterIP`** is for Kubernetes, whose API server mostly cannot resolve the names of Services. Choose a
  free address at the start of your Service range. For kcp, set it to `None`.

### 2. The API server says which token

In the [authentication configuration](https://kubernetes.io/docs/reference/access-authn-authz/authentication/#using-authentication-configuration),
at your issuer's entry, beside the username and the groups:

```yaml
claimMappings:
  extra:
    - key: configbutler.ai/token/issuer
      valueExpression: claims.iss
    - key: configbutler.ai/token/subject
      valueExpression: claims.?sub.orValue('')
    - key: configbutler.ai/token/client
      valueExpression: >-
        (has(claims.azp) ? (type(claims.azp) == string && claims.azp in (type(claims.aud) == string ? [claims.aud] : claims.aud) ? claims.azp : '') : (type(claims.aud) == string ? claims.aud : size(claims.aud) == 1 ? claims.aud[0] : ''))
    - key: configbutler.ai/token/issued-at
      valueExpression: "has(claims.iat) ? string(int(claims.iat)) : ''"
claimValidationRules:
  - expression: "has(claims.iat) && int(claims.exp) - int(claims.iat) <= 86400"
    message: "the token lasts longer than krm-foyer's tokenLifetime, or does not say when it was issued"
```

- **`client` is who the token was issued to:** `azp`, if it is among the audiences, and otherwise the only
  audience. It is the name in the list.
- **The token's own ID** comes from Kubernetes itself, from the `jti` claim. Dex sets it. Without one,
  `client` and the time name the token, and two that one client got in the same second end together.
- **An odd token is refused at sign-in.** krm-foyer reads the same claims, and has to give a token the
  same name as the API server does. With the webhook on, nobody signs in with a token that it cannot name,
  such as one without `iat`: signing out could not end it. The log says what is wrong with it.
- **Who can make these up:** whoever may impersonate `userextras`, and whoever may create
  `SubjectAccessReviews`. Neither gets any access with it, as the API server first asks about the token that
  they came with. But they can put programs in somebody's list, and they can learn whether a token was ended
  if they know its details: whose it is, when it was issued, and its ID or its client. And they can
  fill Valkey, by naming a new person each time: krm-foyer keeps about 470 bytes of each for a day, and its
  [bound of 1000 names](bounds.md#the-token-webhook) is for one person. Once Valkey is full, nobody signs in,
  and logouts wait. So give nobody these two rights who should not have them.

For kcp, the same lines go into the `WorkspaceAuthenticationConfiguration` of each workspace type
([the fixture's](../test/e2e/cluster/kcp/workspaces.yaml)). In a workspace without them no token ends.

### 3. Kubernetes asks krm-foyer

Two files on the control plane. How to ask, a kubeconfig for `--authorization-config` to name, readable by
the API server alone, as it holds a private key:

```yaml
apiVersion: v1
kind: Config
clusters:
  - name: krm-foyer
    cluster:
      server: https://10.43.0.213/authorize
      tls-server-name: krm-foyer-webhook.krm-foyer.svc
      certificate-authority: /etc/kubernetes/krm-foyer/ca.crt   # of krm-foyer's certificate
users:
  - name: api-server
    user:
      client-certificate: /etc/kubernetes/krm-foyer/api-server.crt
      client-key: /etc/kubernetes/krm-foyer/api-server.key
contexts:
  - name: krm-foyer
    context: { cluster: krm-foyer, user: api-server }
current-context: krm-foyer
```

And the order of authorizers, for `--authorization-config`, which takes the place of
`--authorization-mode`:

```yaml
apiVersion: apiserver.config.k8s.io/v1
kind: AuthorizationConfiguration
authorizers:
  - type: Webhook
    name: krm-foyer
    webhook:
      connectionInfo:
        type: KubeConfigFile
        kubeConfigFile: /etc/kubernetes/krm-foyer/webhook.kubeconfig
      subjectAccessReviewVersion: v1
      matchConditionSubjectAccessReviewVersion: v1
      timeout: 3s
      failurePolicy: Deny
      unauthorizedTTL: 5s
      authorizedTTL: 5s
      matchConditions:
        - expression: "has(request.extra) && 'configbutler.ai/token/issuer' in request.extra"
  - type: Node
    name: node
  - type: RBAC
    name: rbac
```

- **krm-foyer comes first.** After RBAC it would not be asked about anything that RBAC allows.
- **`matchConditions` keeps the cluster going without krm-foyer.** Without it, controllers and nodes would
  wait for krm-foyer too, which itself needs them to start.
- **`unauthorizedTTL` is how long an ended token goes on.** The default is 30 seconds.
- **The API server reads a changed file by itself,** within a minute or so. The flag needs a restart.

### 3. kcp asks krm-foyer

With [kcp-operator](https://github.com/kcp-dev/kcp-operator): a Secret with that kubeconfig, its
certificates inside it (`certificate-authority-data` and so on) and
`server: https://krm-foyer-webhook.krm-foyer.svc.cluster.local.:8444/authorize`, and in the `RootShard` and
every `Shard`:

```bash
kubectl -n kcp create secret generic krm-foyer-webhook --from-file=kubeconfig=webhook.kubeconfig
```

```yaml
spec:
  authorization:
    order: [Webhook, RBAC]
    webhook:
      configSecretName: krm-foyer-webhook
      version: v1
      cacheUnauthorizedTTL: 5s
```

Without the operator these are `--authorization-order=Webhook,RBAC`,
`--authorization-webhook-config-file`, `--authorization-webhook-version=v1` and
`--authorization-webhook-cache-unauthorized-ttl=5s`.

- **The port is 8444,** because the Service [has to have `clusterIP: None`](#when-krm-foyer-does-not-answer):
  kcp connects to the pods. The dot at the end of the name keeps the DNS from looking for other names when
  there is none.
- **The order is not kcp's default.** With RBAC first, krm-foyer is asked only about what RBAC refuses.
- **kcp asks about everybody,** its own controllers too: it has no `matchConditions`. krm-foyer answers
  those at once, without asking Valkey. kcp waits up to 30 seconds for a webhook that is slow, for
  everybody. So put nothing between the two that can hang, and keep them near each other.

### An API server outside the cluster's network

It needs a way to the Service `krm-foyer-webhook` (`demo-krm-foyer-webhook` for a release `demo`): `tokenWebhook.service.type: NodePort` or `LoadBalancer`,
with `tls-server-name` for the name in the certificate. Anybody who can connect still needs a client
certificate. Pass TLS through: an ingress that ends it would have to be trusted with everybody's answers.
Allow only the API servers' addresses:

```yaml
networkPolicy:
  webhookFrom:
    - ipBlock: { cidr: 192.0.2.10/32 }
```

An API server on a control-plane node connects with the address of its node, and many network plugins
see that as another one. So try it before you rely on that list.

## Is it working?

```bash
kubectl auth whoami   # as a person: the four configbutler.ai/token keys are there
```

Then sign out everywhere, and try again after 5 seconds: `Forbidden`, and on Kubernetes with the reason.
krm-foyer's [metrics](bounds.md#what-is-measured) show what it answered:

- **`krm_foyer_token_webhook_answers_total`** by `result`. If it stays at 0, nobody asks. `invalid` means
  that step 2 is not as above, and krm-foyer's log says what is missing. `unaccounted` is a token from
  before step 1, or an older one than `tokenLifetime`.
- **`unknown`** is Valkey that cannot be asked. Alert on it, and on
  [`krm_foyer_session_store_reachable`](bounds.md#reading-them).
- **Renew both certificates in time.** When the API server's own expires, krm-foyer no longer lets it ask,
  and that is the table above. krm-foyer's is in
  `krm_foyer_token_webhook_certificate_expiry_timestamp_seconds`, and a renewed one is used without a
  restart. So is a changed client CA: to replace it, put both in the ConfigMap for a while.
- **If a client's key has leaked,** take its CA out of the ConfigMap, and **restart krm-foyer.** A
  certificate is checked when a connection begins. One that is open goes on, also after its certificate
  expired or its CA was removed.
- **Do not restore a backup of Valkey.** Tokens that were ended after it was made are good again until they
  expire. An empty Valkey is safe: everybody signs in again.

**The clocks** of krm-foyer and the issuer may differ by 5 seconds. With more, a token that was issued just
before signing out everywhere can go on, if krm-foyer does not know it by name. It does if an API server
asked about it before, and keeps the 1000 of each person that were issued last. Use NTP.

## What is tested

Each of these is a [spec](../test/e2e/foyer_webhook_test.go), by its name, and K1 to K6, K8 and A9 run on
Kubernetes and on kcp:

| | |
| --- | --- |
| K1 | After signing out everywhere, the API server refuses every token that person had, `kubectl`'s too, within 15 seconds |
| K2 | After signing out of one session, it refuses that session's token, and no other |
| K3 | Signing in again works at once |
| K4 | The list shows `kubectl`, since when, and when it was last used |
| K5 | The webhook never gives access |
| K6 | All of it holds on Kubernetes and on kcp |
| K7 | Without krm-foyer, administrators and the cluster's own parts go on |
| K8 | Only API servers can ask |
| K10 | It adds less than 5 ms to 95 of 100 requests |
| A9 | Who may impersonate can make up whose token it is, and it does not help them once their own has ended |

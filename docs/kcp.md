# krm-foyer in front of kcp

[kcp](https://www.kcp.io) serves many small clusters, called workspaces, from one address.
Give each customer a workspace, and each has namespaces, roles and objects of their own. This
page says how to put krm-foyer in front of it, what a person can and cannot reach that way,
and which test shows it.

**krm-foyer needs nothing special for kcp.** A workspace is an API server at a path, which is
what [several clusters](clusters.md) is about. An e2e suite runs krm-foyer in front of a real
kcp on every pull request. Each [scenario](#the-scenarios) below is one of its specs, by the
same name.

## Two ways to use it

```mermaid
flowchart LR
    S[Browser on<br/>acme's own site] --> FS[krm-foyer<br/>for acme alone]
    E[Browser on<br/>an editor for everyone] --> FE[krm-foyer<br/>for every workspace]
    subgraph kcp
      P[front-proxy] --> A[acme<br/>trusts Dex<br/>alice is acme:alice@…]
      P --> G[globex<br/>trusts Dex<br/>alice is globex:alice@…]
      P --> I[initech<br/>trusts another issuer<br/>alice is nobody]
    end
    FS -->|/clusters/root:acme| P
    FE -->|/clusters/&lt;the name in the URL&gt;| P
```

**A site for one customer.** The workspace is configuration, and the browser cannot name
another. The API is at `/k8s`, as with any cluster:

```yaml
kubernetes:
  server: https://kcp.example.com/clusters/root:acme
  caConfigMap: { name: kcp-ca }
```

**An editor for every customer.** The browser names the workspace, in the path
(`/k8s/clusters/<name>/…`), in a stream's `target`, and in `cluster=` for the rest:

```yaml
kubernetes:
  server: https://kcp.example.com/clusters/{cluster}
  caConfigMap: { name: kcp-ca }
```

The name is the workspace's **logical cluster name**, which kcp makes up (`2qdqojyvaytvvve8`)
and shows as `.spec.cluster` of the `Workspace`. A workspace's path, `root:acme`, has a `:`,
which a [name in the browser's URL](clusters.md#the-rules) may not have.

**krm-foyer keeps no list of workspaces and does not know who belongs in which.** In the
editor, what keeps one customer from another is kcp's answer to a question asked with the
person's own token. That is on purpose: kcp has the rules, and a second copy could only
disagree with them.

## What you set up in kcp

A person gets something from a workspace only after three yeses, each kcp's:

| | What says yes | Without it |
| --- | --- | --- |
| **The login is known** | A `WorkspaceAuthenticationConfiguration` for krm-foyer's issuer and client ID, used by the workspace's `WorkspaceType`. It needs the `WorkspaceAuthentication` feature gate | 401 |
| **The person may enter** | The verb `access` on `/` in that workspace: a ClusterRoleBinding to `system:kcp:workspace:access` | 403 to everything, `/version` included |
| **The person may do this** | A role in that workspace, as in any cluster | 403 to this |

**Give each workspace a username prefix of its own**, as the fixture does with `acme:` and
`globex:`. Then a binding copied from one workspace to another means nobody, and the audit log
says which customer's alice it was. [workspaces.yaml](../test/e2e/cluster/kcp/workspaces.yaml)
is a complete example.

**Choose who runs kcp with care.** One address stands for every workspace, so whoever runs kcp
receives each person's token, as with [any shared host](clusters.md#security).

## What kcp answers

krm-foyer passes these on as they are. Measured with kcp v0.34.1:

| Request | kcp's answer | A stream says |
| --- | --- | --- |
| A workspace where this login is not trusted, `root` included | 401 | `UNAUTHENTICATED` |
| A workspace the person may not enter | 403, for every path | `FORBIDDEN` |
| A name that is no workspace, or one that is gone | 403, not 404 | `FORBIDDEN` |
| Allowed to enter, without a role for this | 403, for this | `FORBIDDEN` |

- **A 403 is also what a workspace that does not exist gets.** A page can say "you do not have
  access, or it does not exist". The text of kcp's message does tell the two apart: it has the
  person's username only when the workspace exists and knows them. krm-foyer passes that on,
  as anyone with the token would get it from kcp directly.
- **A 401 from one workspace does not mean signed out.** The session is still good for the
  others. The browser helper's `k8s()` says [`not-known-here`](integration.md#what-a-request-can-answer),
  and `signed-out` only when the session ended. A stream says `UNAUTHENTICATED` for both, so
  there, ask `/auth/session`. Do not send a person who is signed in to the login page: they
  would come back to the same 401.
- **The audit log is one for all workspaces.** An event's URL leaves the workspace out: it is
  in the annotations `kcp.io/cluster` and `kcp.io/path`.

### Two things to take away

Kubernetes checks a watch when it starts and never again, so krm-foyer [asks
again](bounds.md#the-recheck) while something is open. In kcp there are two things to take
away, and an open page sees a difference:

| Taken away | A stream | A native watch | On a retry |
| --- | --- | --- | --- |
| The role | `FORBIDDEN`, terminal | Cut short | 403 |
| Access to the workspace | `UPSTREAM_UNAVAILABLE`, may be retried | Cut short | 403, and `FORBIDDEN` for the stream |
| The workspace itself | `RESYNC_REQUIRED` or `UPSTREAM_UNAVAILABLE`, may be retried | Ends | The same |

An open answer ends within a minute at the default settings, and within two seconds if whoever takes the
access away [calls krm-foyer](live-access.md#a-call-to-check-now) about that workspace. The second row is less direct because kcp
refuses the question itself, as it refuses everything in that workspace. krm-foyer takes that
for no answer rather than for a no, ends the stream, and lets kcp refuse the retry.
krm-stream's client retries by itself, so the page ends up at `FORBIDDEN` in every case.

Signing out of krm-foyer can also end the person's tokens at kcp, `kubectl`'s too, if kcp [asks krm-foyer about
them](token-webhook.md#3-kcp-asks-krm-foyer).

## The scenarios

The specs are in [foyer_kcp_test.go](../test/e2e/foyer_kcp_test.go), in this order. Three
things in the setup make a mistake show:

- **Alice has another username in each workspace**, so an answer from the wrong one, or to the
  wrong person, has the wrong name on it.
- **Every object says whose it is.** Namespaces and objects have the same names in both
  workspaces, and only their content differs: `canary-of-<workspace>`. Where alice may not
  look, that text must not appear in any answer, a refusal included.
- **krm-foyer's own service account is an administrator of every workspace** (the
  [bait](testing.md#four-techniques)). If krm-foyer ever used it, a 403 would become a 200.

When kcp refuses a request, the suite asks kcp the same question directly, with alice's token,
and expects the same answer. In a workspace that knows her but does not let her do something,
it also finds the refused request in kcp's audit log: under her name there, in that workspace
and no other.

### A customer's site: one krm-foyer, one workspace

| Spec | What happens |
| --- | --- |
| **lets a person read, save and follow live, as themselves** | Alice reads what kcp itself would give her. She saves a change with an `Audit-ID`, and it appears in her stream and in her native watch. kcp's audit log has the ID, her username, and the claims a tool like gitops-reverser makes a commit's author of |
| **reaches no other workspace, not even for someone who may do everything there** | Alice is an administrator of globex, and signed in at acme's site. No path (`/k8s/clusters/<globex>/…`, `..`, encoded, doubled slashes, kcp's `/services/…`) and no stream `target` gets there; kcp never even sees the attempts. Headers that name another person or workspace change nothing |

### An editor: one krm-foyer, every workspace

| Spec | What happens |
| --- | --- |
| **keeps two workspaces apart for a person who is in both** | Alice asks acme and globex in turn, for objects with the same names. Each answer, identity and stream is that workspace's own, and a write lands only where she named it |
| **gives nothing from a workspace the person may not enter** | The main security check, [below](#nothing-from-a-workspace-that-is-not-yours) |
| **gives a person who is let in only what their role says** | Alice may list ConfigMaps in one namespace of globex. Secrets, a watch, the next namespace, the whole workspace and its role bindings are 403, and the [access page](design.md#what-may-i-do) says the same |
| **is nobody in a workspace that does not trust their login** | initech has a login of its own, which knows an alice with the same email address, and lets her read. Our alice gets 401, and stays signed in to acme |
| **cannot be steered to kcp's own workspaces, to all of them, or past the name** | `*` (every workspace at once), `root:globex`, `system:admin`, dot segments, encoded and overlong names never reach kcp. `root` and names that are nobody's get kcp's refusal |

### Access that ends while a page is open

The first two have a stream and a native watch open in both workspaces, and wait until these
have outlived several checks before they take something away. The third has them open in a
workspace of its own, and deletes it.

| Spec | What happens |
| --- | --- |
| **ends everything open in that workspace when a person loses their role, and nothing elsewhere** | Both in globex end. A change made there afterwards reaches neither. Both in acme carry on |
| **ends everything open in that workspace when a person loses access to the workspace, and nothing elsewhere** | The same, in the [less direct way](#two-things-to-take-away) |
| **ends everything open in a workspace that is deleted** | Both end, and once the workspace is gone, a retry gets 403 |

### krm-foyer itself

| Spec | What happens |
| --- | --- |
| **asks kcp nothing for a browser that is not signed in** | No cookie, or a session of the other krm-foyer, is 401, even with alice's valid token in an `Authorization` header. kcp sees nothing |
| **never asked kcp anything as itself, or as somebody else** | Runs last. Over the whole run, kcp's audit log has no request by krm-foyer's service account and no impersonation |

### Nothing from a workspace that is not yours

Alice works in acme. Globex has a ConfigMap and a Secret with the canary in them. She is not
let into globex, and two grants there look as if they might help her but must not: a role with
every right on ConfigMaps and Secrets in that namespace, without the `access` it needs, and
that same role with `access` for `acme:alice@example.com`, the name another workspace knows
her by.

1. She lists and gets the ConfigMap and the Secret, watches ConfigMaps in both spellings, asks
   for all Secrets, the namespaces, the workspace's own description, its version and its API
   list, and tries to create a ConfigMap and to delete one.
2. Each is a 403, the same as kcp gives her directly, without the canary in it, and in
   globex's audit log as refused to `globex:alice@example.com`.
3. A stream is refused, and `/auth/whoami` and `/auth/check` do not say who she is there.
4. **Bob, who is let in, reads the same ConfigMap and Secret and gets the canary.** Without
   this step, the refusals could have come from a mistake in the setup.
5. The ConfigMap is still there, nothing was created, and alice's acme still works in the same
   session.

## Running it

```bash
task test-e2e-kcp                            # what CI runs
task test-e2e-kcp -- -v -ginkgo.v            # every spec, step by step
task test-e2e-kcp -- -ginkgo.focus='may not enter'
```

It uses the [e2e fixture](testing.md#the-e2e-fixture) and puts kcp in it, with
[kcp.sh](../test/e2e/cluster/kcp.sh): cert-manager, kcp-operator, etcd, one kcp shard behind a
front-proxy, the three workspaces, and the two krm-foyers. Versions are pinned there, the
images by digest. A second run reuses all of it. `task e2e-down` removes it.

`.e2e/kcp/` has an administrator's kubeconfig for each workspace, to look around:

```bash
kubectl --kubeconfig .e2e/kcp/globex.kubeconfig get configmaps -A
```

### Do the specs notice a mistake?

A security test that cannot fail proves nothing. So krm-foyer was broken on purpose, in seven
ways, and run in front of kcp:

| The break | The specs that failed |
| --- | --- |
| Any name goes to kcp, `*` included | cannot be steered to kcp's own workspaces |
| Open answers are never checked again | loses their role; loses access to the workspace |
| A review kcp refuses counts as a yes | loses access to the workspace |
| An answer about one workspace is reused for another | loses their role; loses access to the workspace |
| The browser's identity headers are passed on | reaches no other workspace |
| krm-foyer's service account is used, for `/version` alone | lets a person read; gives nothing from a workspace the person may not enter; is nobody; never asked kcp anything as itself |
| Every stream goes to the first workspace asked for | keeps two workspaces apart; is nobody; all three where access ends |

Do the same when you change a spec here, or the code it is about.

## What this does not show

- **More than one shard.** The fixture's kcp has one. The front-proxy finds the right shard,
  and krm-foyer cannot tell.
- **[Shared watches](watches.md)**, which krm-foyer [refuses together with
  `{cluster}`](clusters.md#security).
- **kcp's virtual workspaces** (`/services/…`), where an API provider sees the objects of all
  its customers. krm-foyer does not serve them.

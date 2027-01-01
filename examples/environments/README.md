# environments: asking for something, and following what becomes of it

A person asks for an environment, an operator in the cluster decides and makes it, and the
page shows how far it is. The environment is a namespace in which the requester, and nobody
else, may work with ConfigMaps. That is a stand-in for whatever your platform hands out.

Beside the [hello example](../hello), which edits, this one shows **work that takes time**, on
another API group and with a controller of its own. krm-foyer needed no change for it.

```bash
task demo-environments   # from the repository root; task e2e-down removes it
```

Then open <https://foyer.localhost:8443/environments/> and sign in with password `password` as
`alice@example.com` or `bob@example.com`. Things to try:

| Ask for | What happens |
| --- | --- |
| A small one | Received, accepted, and ready a few seconds later, with a link to what you may do in it |
| A large one | Rejected: `TooLarge` |
| A small one named `shop`, then `kubectl delete` the request and ask for `shop` again | Failed: `NameTaken`. The namespace is still there, and belongs to the first request |

## What is here

| File | |
| --- | --- |
| [web/](web) | The page. It shares `style.css` and `krm-stream.js` with the hello example, which are served beside it |
| [manifests.yaml](manifests.yaml) | The `EnvironmentRequest` resource, the rule that a request is made in one's own name, and the grants |
| [operator/](operator) | The operator: [operator.go](operator/operator.go) is what it decides and does, [main.go](operator/main.go) connects it to the cluster, [operator.yaml](operator/operator.yaml) is what it may do |

## Who enforces what

| Rule | Enforced by |
| --- | --- |
| A request is made in one's own name | A ValidatingAdmissionPolicy, which compares `spec.requester` with the user the API server authenticated. The page fills it in, and could not get away with anything else |
| A request does not change afterwards | The resource's schema (`self == oldSelf`) |
| Only the operator answers | RBAC: requesters have no grant on `environmentrequests/status`, and Kubernetes drops a `status` sent along with a create |
| One request makes one environment, whatever restarts | The operator marks the namespace with the request's UID, and takes a namespace with another mark, or none, for somebody else's |
| Only the requester gets in | A RoleBinding in the environment. Knowing its name is worth nothing |

None of these is in the page or in krm-foyer, so `kubectl` and scripts get exactly the same.

Two things it does not do. **Everyone who may ask can read all requests**: the page asks the
API server for the signed-in user's only, with a field selector, but that is a filter and not a
rule. Give each team a namespace of its own if requests are private. And **nothing removes an
environment**: deleting the request leaves the namespace, and the work in it.

## Things to keep when you copy the page

- **"Received" is not "ready".** A 201 means that Kubernetes stored the request. The rest
  comes from the operator's conditions, and a request without any is shown as waiting.
- **Choose the name in the browser, not with `generateName`.** When the answer to a create is
  lost, the page can then look whether it arrived, and sending it again cannot make a second one.
- **Say so when you do not know.** A lost connection is neither a success nor a failure.
- **Keep what was typed when the session ends**, for the same user only.
- **Offer to sign out everywhere only where krm-foyer can**, and say neither "done" nor "not done" when
  the helper says that it is not confirmed. Linking to krm-foyer's own page, `/auth/sessions`, is
  less work.

The [integration guide](../../docs/integration.md) has the reasons, and the answers this page
does not run into.

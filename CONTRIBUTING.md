# Contributing

## Prerequisites

Open the repository in its devcontainer. It provides Go, Task, golangci-lint, actionlint,
hadolint, Node, the TypeScript compiler, Helm, `kubectl` and `k3d`, at the versions CI uses. Rebuild it when a
tool is missing: a newer `.devcontainer/Dockerfile` has more.

```bash
task          # list every task
task test     # Go race tests, short fuzz runs, and Node tests for the browser helper
task lint     # go vet, golangci-lint, actionlint, hadolint
task test-e2e # a real API server trusting a real Dex; see docs/testing.md
task verify   # the local gate: the same checks CI runs in separate jobs
```

## Design rules

- The service contract is [docs/design.md](docs/design.md). A change to a route's behavior
  changes that document in the same pull request.
- Kubernetes decides access. krm-foyer adds no access rules of its own; see
  [docs/application-scope.md](docs/application-scope.md) before proposing one.
- The browser never receives a bearer token, and the service never falls back to its own
  service account for a user's request.
- Preserve Kubernetes semantics: status codes, `Status` errors, patch types and
  concurrency preconditions pass through unchanged. Never replay a mutation.
- No application-specific endpoints. Domain logic belongs in the domain's operator and
  admission, not here. See [docs/bff-choice.md](docs/bff-choice.md).
- krm-foyer's own pages are server-rendered and have no JavaScript build. See
  [docs/frontend.md](docs/frontend.md).

## Commits and releases

Commit messages follow [Conventional Commits](https://www.conventionalcommits.org/), because
release-please reads them to cut versions: `fix:` is a patch, `feat:` a minor and `feat!:`
a breaking change. Before 1.0 a breaking change bumps the minor version.

Every push to `main` brings the release pull request up to date, within a minute or so. Merge it once
the "release pull request" workflow has finished for the last push: a change that came in after that
would be released without being in the changelog. (`ci:`, `chore:`, `test:`, `build:` and `style:` are
never listed.) Merge it by itself, not in a stack. Earlier pushes may still be in CI: once CI has
passed on the commit of that merge, the release is tagged and the image
`ghcr.io/configbutler/krm-foyer:<version>` is published from it, with nothing in it that came later.

## Style

- Format with `task fmt` (gofmt and goimports).
- Comments explain constraints and non-obvious choices, not what the next line does.
- Test the guarantee a change promises, not only the happy path. Security boundaries need
  tests that try to get past them.

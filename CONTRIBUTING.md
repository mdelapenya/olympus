# Contributing

Before preparing either kit or running the sandbox smoke test on a fresh machine, run `GOTOOLCHAIN=go1.25.6 GOFLAGS=-buildvcs=false GOPROXY=https://proxy.golang.org go mod download` from the repository root. You can substitute your module proxy. The offline build uses the same Go cache. See [the enrollment guide](ENROLLMENT.md) for details.

Run `go build ./...`, `go test ./...`, `go test -race ./...`, `go vet ./...`, and `npm test` before opening a change. For changes to a sandbox mixin, run
`sh scripts/prepare-agent-kits.sh amd64` (use `arm64` for an arm64 sandbox)
before running `sbx kit validate ./kits/team-context`, or run
`sbx kit validate ./kits/slack-socket-mode` as applicable. Record the command,
result, and revision tested in the pull request.

The Test workflow runs Go build, tests, race tests, vet, and `npm test` on pull requests and pushes to `main`.
The Sandbox test workflow runs for pull requests targeting `main` and can
also be dispatched from `main`. Its live job creates a disposable sandbox
from the generated environment file on same-repository PRs. Set
`DOCKERHUB_USERNAME` and `DOCKERHUB_TOKEN` as secrets in the GitHub Actions
`sandbox-e2e` environment. Fork PRs run the credential-free Test workflow.
A maintainer can run the live check by opening a same-repository PR with the
reviewed changes.

Run `sh scripts/sandbox-smoke.sh` with jq installed after signing in with
`sbx login`. The test builds the CLI and kits, checks the enrollment plan
and manifests, then creates a temporary sandbox. It compares pinned context
on the host and guest, probes Git changes inside the guest, checks the roster,
and confirms that `verify` and `run` reject a stale sandbox ID. The exit trap
removes the sandbox. The test uses synthetic team data and does not provision
GitHub or Slack identities or start an interactive agent.

Use synthetic data in documentation and fixtures. Keep App IDs, workspace
IDs, real repository names, credential files, and operator details in the
operator's private configuration. Describe changes to credential scope or
network access explicitly so a reviewer can check their effect.

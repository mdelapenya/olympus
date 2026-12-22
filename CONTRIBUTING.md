# Contributing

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
For a local run on a host already signed in to Docker Sandboxes, use
`sh scripts/sandbox-smoke.sh`.

Use synthetic data in documentation and fixtures. Keep App IDs, workspace
IDs, real repository names, credential files, and operator details in the
operator's private configuration. Describe changes to credential scope or
network access explicitly so a reviewer can check their effect.

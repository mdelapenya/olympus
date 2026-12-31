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

The smoke discovers its own existing disposable sandbox under a different
agent handle, rejects preview/apply without installed identity bindings, checks
that inventory is unchanged, and compares the exact canonical TSV bytes with
the watcher’s TSV contract. It checks the sandbox ID before and after
adoption attempts. Existing user sandboxes are never selected or removed.

For a positive adoption fixture, run:

```sh
SANDBOX_ADOPTION_FIXTURE=1 sh scripts/sandbox-smoke.sh
```

This opt-in path uses `scripts/sandbox-adoption-fixture.sh`: real disposable
inventory/ID reads with synthetic identity and scoped-binding responses from
a strict host adapter. It checks preview, apply, verify and byte-identical
retry. The adapter rejects provisioning and attachment commands. It does not
install guest identity probes or establish real GitHub/Slack bindings; a passing
fixture is evidence about CLI plumbing and pinned target handling only.
The same-repository Sandbox workflow enables this fixture; fork CI receives
no sandbox credentials. Never run these live smoke commands as an offline test.

Prerequisites for either smoke: Git, jq, Go 1.25.6 and its downloaded module
cache, an installed `sbx` signed in by the operator, a working sandbox VM
backend (Linux CI also requires `/dev/kvm`), network access to sandbox images
and kit package sources, and the supported Codex sandbox runtime. The script
builds local guest binaries and creates/removes only its generated environment.
It runs Git in temporary host and guest checkouts. Shell syntax checks require
none of those live prerequisites:

```sh
bash -n scripts/sandbox-smoke.sh
sh -n scripts/sandbox-adoption-fixture.sh
sh -n scripts/bind-slack.sh
sh scripts/sandbox-adoption-fixture.test.sh
```

The last command builds the host CLI and exercises the positive adapter,
retry, exact roster TSV and stale-ID refusal using fake Git and sbx
executables. It invokes neither host Git nor live sandboxes and requires the
cached Go toolchain and jq. The credential-free Test workflow runs it too.

Successful adoption against actual effective identities additionally needs an
operator-prepared disposable sandbox with scoped GitHub repository grants,
Slack bot/app bindings, channel membership, and installed `gh`, `curl`, `jq`
and the team identity probe. The fixture cannot validate those credentials,
provider refresh, policy or external API availability. Do that separately with
explicit operational authorization; do not point this smoke at an existing
user sandbox or provision live identities from fork CI.

Use synthetic data in documentation and fixtures. Keep App IDs, workspace
IDs, real repository names, credential files, and operator details in the
operator's private configuration. Describe changes to credential scope or
network access explicitly so a reviewer can check their effect.

For supervisor changes run the [isolated suites](SUPERVISION.md#isolated-verification).
The standalone Go module in `integration/supervisor` uses Testcontainers Go's
Dolt module and the pinned Beads CLI. It needs Docker and no provider accounts.
Run the managed-server script separately to exercise backup and restore.

For reconciliation changes, use synthetic provider and native adapters. Exercise
retained review bindings through restart, duplicate head wakes, missing and
ambiguous references, retirement, migration and uncertain starts. The disposable
Dolt fixtures require their documented local dependencies. Cover selected native
team review separately from restricted profiles, including authorized focused
contributions, independent review and one re-review on a fresh head. Fixture
success does not establish effective native capability isolation, trusted push
attribution or guest receipt recovery.

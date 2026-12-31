# Factory team kit

The team kit installs shared workflow commands and session guidance using
the Docker Sandboxes mixin format. Compose it with your agent workload on
creation. Inside the sandbox, the kit lives at
`/usr/share/sandbox/kit/team-context/`, with its scripts in `scripts/`.

| Command | Purpose |
| --- | --- |
| `whoami.sh APP-SLUG` | Verify the active GitHub App identity |
| `pr-watch.sh watch OWNER/REPO NUMBER` | Read or replay a pull request delivery |
| `pr-watch.sh ack OWNER/REPO NUMBER DELIVERY-ID` | Record a handled PR delivery |
| `/usr/share/sandbox/kit/team-context/olympus-agent team watch scan MEMBER` | Discover PR assignments using team-provided settings |
| `pr-approvals.sh OWNER/REPO NUMBER HEAD REVIEWER...` | Check required reviews at the exact head |
| `wt.sh work BRANCH DESTINATION [BASE]` | Create a worktree from a verified base |
| `olympus-agent team context EXTENSION-DIR ROLE [MEMBER]` | Read a team extension against its pinned factory checkout |
| `/usr/share/sandbox/kit/team-context/olympus-agent slack post CHANNEL-ID [THREAD-TS]` | Post a message supplied on stdin with `SLACK_BOT_TOKEN` set in the environment |

The kit includes `gh` for team PR discovery.
The workload provides Git, and the PR watchers also need `jq` and either
`shasum` or `sha256sum`.
Team PR discovery takes `PR_WATCH_ROSTER` and
`PR_WATCH_REPOS` as operator-provided inputs. For a federated team, set
`FACTORY_UPSTREAM` to the factory clone inside the sandbox:

```sh
FACTORY_UPSTREAM=/workspace/factory-base \
  /usr/share/sandbox/kit/team-context/olympus-agent team context \
  /workspace/factory-team engineer builder
```

Provision the individual App credentials on the host. Compose the separate
Slack Socket Mode kit for Slack network rules and mention delivery. The team
kit supplies workflow commands with no credentials, network permissions,
or startup jobs of its own.

## Session identity

The readiness setup places a managed instruction block at the start of the
sandbox user’s Codex or Claude instructions. New sessions read the member
and role there, then run the pinned context command above. Keep the official
profile in `team/<member>/README.md`, `team/<member>/soul.md` and
`team/<member>/portrait.png` in the team checkout. These files are optional.
The context command renders text only. Open the portrait separately from
the read-only team mount when needed.

If a runtime regenerates its instructions, run the readiness check again,
reapply setup if prompted, then start a fresh session. Leave the managed
markers intact and keep personal instructions outside the block.

## Prepare the kit

From the module root on a clean host, use your installed Go command and a
configured Go module proxy to cache Go 1.25.6 and module dependencies.

```sh
GOTOOLCHAIN=go1.25.6 GOFLAGS=-buildvcs=false GOPROXY=https://proxy.golang.org go mod download
```

Substitute your Go module proxy URL if you use a mirror. The cache
supports both target architectures. Run `sh scripts/prepare-agent-kits.sh amd64`
or `sh scripts/prepare-agent-kits.sh arm64` for the Linux sandbox architecture
before kit validation or composition. Preparation builds offline and stages
an ignored executable at `kits/team-context/olympus-agent`. Rerun it after
any agent source change or change of target architecture. The kit directory
is its Docker build context and contains the artifact alongside its Dockerfile.

For a native host installation, see the [federation guide](../../FEDERATION.md).

## Notify a coworker

Use `olympus-agent ping reader review 42`,
`olympus-agent ping reader,peer review 42` for a shared review, or
`olympus-agent ping reader "Can you take the next shift?"`. Insert
`--dry-run` after `ping` to preview without a network call. The sender
comes from FACTORY_MEMBER, the channel from factory.json and the destination
from team/agents.json on the read-only team mount. The sending bot must
match the workspace and sender. For an adopted sandbox without a team mount,
provide a private ~/.local/state/olympus/ping.json with mode 0600, for example

    {"Workspace":"T1","Channel":"C1","Member":"writer","Users":{"writer":"U1","reader":"U2"}}

A successful send prints the Slack timestamp. Inspect the thread before
retrying an uncertain send. Automatic handling requires a supervisor.

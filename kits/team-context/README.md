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
| `pr-watch-team.mjs scan MEMBER` | Discover PR assignments using team-provided settings |
| `pr-approvals.sh OWNER/REPO NUMBER HEAD REVIEWER...` | Check required reviews at the exact head |
| `wt.sh work BRANCH DESTINATION [BASE]` | Create a worktree from a verified base |
| `olympus-agent team context EXTENSION-DIR ROLE [MEMBER]` | Read a team extension against its pinned factory checkout |
| `/usr/share/sandbox/kit/team-context/olympus-agent slack post CHANNEL-ID [THREAD-TS]` | Post a message supplied on stdin with `SLACK_BOT_TOKEN` set in the environment |

The kit includes `gh` and Node.js 22 for the remaining JavaScript commands.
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

## Prepare the kit

From the module root, run `sh scripts/prepare-agent-kits.sh amd64` or
`sh scripts/prepare-agent-kits.sh arm64` before kit validation or composition.
Choose the Linux sandbox architecture. The build uses Go 1.25.6, which must
already be installed or cached, and stages an ignored executable at
`kits/team-context/olympus-agent`. Rerun preparation after any agent source
change or change of target architecture. The kit directory is its Docker
build context and contains the artifact alongside its Dockerfile.

For a native host installation, see the [federation guide](../../FEDERATION.md).

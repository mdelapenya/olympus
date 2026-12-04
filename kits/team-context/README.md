# Factory team kit

The team kit installs shared workflow commands and session guidance using
the Docker Sandboxes mixin format. Compose it with your agent workload on
creation. Inside the sandbox, the commands live at
`/usr/share/sandbox/kit/team-context/scripts/`.

| Command | Purpose |
| --- | --- |
| `whoami.sh APP-SLUG` | Verify the active GitHub App identity |
| `pr-watch.sh watch OWNER/REPO NUMBER` | Read or replay a pull request delivery |
| `pr-watch.sh ack OWNER/REPO NUMBER DELIVERY-ID` | Record a handled PR delivery |
| `pr-watch-team.mjs scan MEMBER` | Discover PR assignments using team-provided settings |
| `pr-approvals.sh OWNER/REPO NUMBER HEAD REVIEWER...` | Check required reviews at the exact head |
| `wt.sh work BRANCH DESTINATION [BASE]` | Create a worktree from a verified base |
| `factory-context.mjs EXTENSION-DIR ROLE [MEMBER]` | Read a team extension against its pinned factory checkout |
| `slack-post.mjs CHANNEL-ID [THREAD-TS]` | Explicitly post a message supplied on stdin |

The kit includes `gh` and Node.js 22. The workload provides Git, and the PR
watchers also need `jq` and either `shasum` or `sha256sum`.
Team PR discovery takes `PR_WATCH_ROSTER` and
`PR_WATCH_REPOS` as operator-provided inputs. For a federated team, set
`FACTORY_UPSTREAM` to the factory clone inside the sandbox:

```sh
tool_dir=/usr/share/sandbox/kit/team-context/scripts
FACTORY_UPSTREAM=/workspace/factory "$tool_dir/factory-context.mjs" \
  /workspace/team engineer builder
```

Local code checkouts can continue using repository-relative command paths.
Provision the individual App credentials on the host. Compose the separate
Slack Socket Mode kit for Slack network rules and mention delivery. The team
kit supplies workflow commands with no credentials, network permissions,
or startup jobs of its own.

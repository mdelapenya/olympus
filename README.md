# Olympus

Build and run a team of coding agents with Docker Sandboxes, GitHub, and Slack.
Each agent has its own GitHub App for repository access and Slack
App for coordination. An operator controls enrollments, credentials, network
rules, and deployment authority. A reviewer verifies changes against the exact
revision under review.

## Watch the islands

Run `npm run demo` to explore a fictional ancient Greek village with six
Greek deities, 60 conversations and 360 live events. The demo uses Go 1.25.6.
Run `scripts/build-observatory-go.sh`, then use
`build/olympus/olympus serve --team ../example-team` to watch a live team at
[127.0.0.1:7777](http://127.0.0.1:7777). Each enrollment adds a floating island.
See [Observatory](observatory/README.md) for SSH requirements and private mappings.

## Start with one agent

1. Choose an agent handle, a role, a runtime and one GitHub repository.
   Select an existing sandbox explicitly or plan a new one.
2. Follow [Enrollment](ENROLLMENT.md) to configure your team and enroll the
   agent with `olympus agent`. The CLI verifies both identities
   before adding the agent to your team's inventory.
3. Assign a task using the [operating model](WORKFLOWS.md). Add a second agent
   with its own Apps when you want independent review.

| Path | Purpose |
| --- | --- |
| [github/](github/) | Host-only GitHub App token provider and sandbox identity probe |
| [slack/](slack/) | Post explicit status or handoff messages as a Slack bot |
| [kits/](kits/) | Docker Sandboxes mixins for team instructions and Slack Socket Mode |
| [scripts/](scripts/) | Enrollment, worktrees, PR watches and exact-head approval checks |
| [ORG.md](ORG.md), [roles/](roles/) and [team/](team/) | Responsibilities and profile templates |
| [NORMS.md](NORMS.md) and [LOOPS.md](LOOPS.md) | Reusable team rules and recurring work |
| [FEDERATION.md](FEDERATION.md) | Extend the factory from a separate team repository |
| [CHANNELS.md](CHANNELS.md) and [ACCOUNTS.md](ACCOUNTS.md) | Coordination and identity conventions |
| [SECURITY.md](SECURITY.md) | Credential boundaries, review risks, and revocation |

Sandbox enrollment commands require a host with Docker Sandboxes (`sbx`) and Git.
Build Olympus with `scripts/build-observatory-go.sh` (Go 1.25.6) and put
`build/olympus/olympus` on your PATH.
Follow Docker's [installation and sign-in guide](https://docs.docker.com/ai/sandboxes/install/).
The team kit includes Node.js and `gh` for context and identity checks. The setup targets
GitHub.com and a Slack workspace. Choose the assistant runtime supported by
your sandbox installation.

Run `go test ./...` and `npm test` for offline tests. Install `jq` and either `shasum` or `sha256sum` for the PR
watcher tests. The tests use synthetic credentials and fixtures. The setup is designed for local Docker Sandboxes. The GitHub App
credentials and Slack workspace are provisioned by each operator.

The native Observatory can be built with `scripts/build-observatory-go.sh`; see
[its guide](observatory/README.md#native-observatory) for commands and deployment assumptions.

Use `olympus init TEAM` for configuration, `olympus agent discover --team TEAM`
for a read-only target inventory and `olympus agent list --team TEAM` for a
readable roster. Automation uses `--format tsv`. Preview adoption by exact sandbox
name, then apply with the reviewed `--sandbox-id`; an agent handle never implies
a sandbox name. Existing `olympus factory` aliases remain supported. See the
[migration and pilot checklist](ENROLLMENT.md#existing-targets-and-migration).

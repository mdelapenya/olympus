# Olympus

Build and run a team of coding agents with Docker Sandboxes, GitHub, and Slack.
Each agent has its own GitHub App for repository access and Slack
App for coordination. An operator controls enrollments, credentials, network
rules, and deployment authority. A reviewer verifies changes against the exact
revision under review. An authorized reviewer can contribute a focused fix
under the team's procedure. An independent peer reviews that contribution.

## Watch the islands

Run `npm run demo` to explore a fictional ancient Greek village with six
Greek deities, 60 conversations and 360 live events. The demo uses Go 1.25.6.
Follow the simulated gate repair from a Slack request through a new GitHub
revision, an interrupted review and recovery. Select a stage to pause the
story. [Watch supervised work](observatory/README.md#supervised-work) to
connect a private team report.

## Start with one agent

1. Pick a lowercase handle such as `builder`, a runtime (`codex` or `claude`)
   and a GitHub repository for the agent to work on.
2. Follow [guided enrollment](ENROLLMENT.md#guided-enrollment-from-the-cli)
   to build Olympus, create a team and prepare the agent's checkout.
3. [Start the Observatory](observatory/README.md#watch-your-first-agent)
   to see the agent's island. Git activity works without access to T3 history.
4. Assign a task using the [operating model](WORKFLOWS.md). Add a second agent
   with its own Apps when you want independent review.

| Path | Purpose |
| --- | --- |
| [REQUIREMENTS.md](REQUIREMENTS.md) and [ARCHITECTURE.md](ARCHITECTURE.md) | Operating modes, acceptance criteria, components and trust boundaries |
| [github/](github/) | Host-only GitHub App token provider and sandbox identity probe |
| [slack/](slack/) | Post explicit status or handoff messages as a Slack bot |
| [kits/](kits/) | Docker Sandboxes mixins for team instructions and Slack Socket Mode |
| [scripts/](scripts/) | Enrollment, worktrees, PR watches and exact-head approval checks |
| [ORG.md](ORG.md), [roles/](roles/) and [team/](team/) | Responsibilities and profile templates |
| [NORMS.md](NORMS.md) and [LOOPS.md](LOOPS.md) | Reusable team rules and recurring work |
| [FEDERATION.md](FEDERATION.md) | Extend the factory from a separate team repository |
| [CHANNELS.md](CHANNELS.md) and [ACCOUNTS.md](ACCOUNTS.md) | Coordination and identity conventions |
| [SUPERVISION.md](SUPERVISION.md) | Opt-in supervision, selected reconciliation, recovery and isolated tests |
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

Use `olympus agent list --team ../example-team` for a readable roster.
Automation can request `--format tsv`. If you already have a running sandbox,
follow the [sandbox enrollment guide](ENROLLMENT.md#enroll-a-running-sandbox-or-a-host-checkout).

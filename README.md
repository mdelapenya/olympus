# Olympus

Run coding agents in separate Docker Sandboxes and coordinate their work
through GitHub and Slack. Give each agent its own checkout, GitHub App and
Slack bot so you can tell who made a change, who reviewed it and which
revision they checked.

For example, ask `builder` to fix a failing test. A second agent reviews the
pull request from a separate checkout. If the review finds a bug, `builder`
pushes a fix. With [supervision](SUPERVISION.md) configured, Olympus can
route the new revision back to the reviewer without another Slack mention.
You decide who can push, merge or deploy.

| I want to… | Start here | What I need |
| --- | --- | --- |
| Let my assistant guide setup | [Use the setup skill](#set-up-olympus-with-your-coding-assistant) | Codex or Claude Code in the Olympus checkout |
| Try the CLI on my laptop | [Preview an agent](#try-the-cli-without-accounts) | Git, Go and a shell |
| Give an agent a real task | [Start with one agent](#start-with-one-agent) | Docker Sandboxes, a coding runtime, GitHub and Slack |
| See a review recover after a disconnect | [Open the interactive demo](https://mdelapenya.xyz/olympus/) | A browser. The team and events are fictional. |

## Set up Olympus with your coding assistant

Clone Olympus and open the checkout in Codex or Claude Code on your host.

```sh
git clone https://github.com/mdelapenya/olympus.git
cd olympus
```

| Assistant | Try this in the chat |
| --- | --- |
| Codex | `$olympus-setup Show me the local preview without creating accounts.` |
| Claude Code | `/olympus-setup Show me the local preview without creating accounts.` |

The [setup skill](skills/olympus-setup/SKILL.md) runs the CLI in temporary
repositories, shows the rules and permissions for a sample engineer and
cleans up. This preview needs Git and Go 1.25.6. Your coding assistant uses
its usual login. To try the CLI without an assistant, use the manual steps below.

Ready for a real project? Ask the skill to **set up one engineer for my
repository and let me review its first change**. It checks the host, helps
you choose a team and guides you through GitHub and Slack approvals.
Keep tokens in private files on your host. If setup stops, invoke the same
skill with your team directory and agent handle to continue.

If the skill is missing, start a new session in the trusted checkout.
The repository includes both discovery paths. You can also ask the assistant
to read `skills/olympus-setup/SKILL.md` directly.

## Try the CLI without accounts

Use a macOS or Linux shell with Git and Go 1.25.6. The first build downloads
Go dependencies. You can try the team rules and enrollment plan without
Docker, API keys or a model session.

### 1. Build the CLI

```sh
git clone https://github.com/mdelapenya/olympus.git
cd olympus
trial=$(mktemp -d)
go build -o "$trial/bin/olympus" ./cmd/olympus
export PATH="$trial/bin:$PATH"
olympus --help
```

Already cloned Olympus? Start in the checkout and skip the first two lines.
Keep using the same terminal for the rest of the exercise.

### 2. See what the agent would read

The team directory holds your rules. Olympus pins the current revision of
its shared instructions in the team's `factory.json`. These example IDs
are local placeholders.

```sh
git init -q "$trial/team"
cp -R federation/example/. "$trial/team/"
olympus init "$trial/team" --github-org example-org \
  --slack-workspace TEXAMPLE --slack-channel CEXAMPLE
olympus team context "$trial/team" engineer builder > "$trial/context.md"
tail -n 12 "$trial/context.md"
```

Look for **Engineer extension** and **Builder**. Now add a team rule and
check that it reaches the instructions for `builder`.

```sh
printf '\nRun go test ./... before requesting review.\n' >> "$trial/team/roles/engineer.md"
olympus team context "$trial/team" engineer builder | tail -n 14
```

### 3. Preview repository and channel access

Give an empty local repository an example GitHub remote. This records a URL
in Git without contacting that repository.

```sh
git init -q "$trial/product"
git -C "$trial/product" remote add origin https://github.com/example-org/example-service.git
olympus agent enroll builder --team "$trial/team" --runtime codex \
  --repo example-service --workspace "$trial/product"
olympus agent list --team "$trial/team"
```

The JSON plan should name `builder`, `example-org/example-service` and
`CEXAMPLE`. Inspect the GitHub permissions and Slack bot scopes. The roster
should contain just the column headings. Enrollment defaults to a preview,
so no App, sandbox or roster entry was created.

The temporary CLI and both practice repositories are under `$trial`. Print the path
with `echo "$trial"` and discard that temporary directory when finished.
Use a fresh team directory with real IDs for the next step.

## Start with one agent

Start with one agent on your laptop. You can review its work yourself
before adding a second agent. Choose a disposable GitHub repository with
a README and a Slack channel for the trial. You need permission to register and install Apps in both
services, a signed-in [Docker Sandboxes installation](https://docs.docker.com/ai/sandboxes/install/)
and a Codex or Claude login. Model usage can incur charges.

1. [Provision and verify builder](ENROLLMENT.md#guided-enrollment-from-the-cli).
   The CLI guides you through App approvals and sets up the sandbox.
2. [Give builder a local task](WORKFLOWS.md#your-first-task). Check the diff
   on your host before granting permission to publish anything.
3. [Watch the checkout](observatory/README.md#watch-your-first-agent) or
   [add a reviewer](WORKFLOWS.md#add-an-independent-reviewer) for a PR.

If you already have a running sandbox or a host checkout, follow
[existing enrollment](ENROLLMENT.md#enroll-a-running-sandbox-or-a-host-checkout).
You can run this on a laptop behind a home router. The interactive setup
needs outbound network access, with no public server, supervisor or Dolt database.
The default receiver collects notifications. Automatic work requires
[explicit supervision](SUPERVISION.md).

## Watch the islands

[Open the demo](https://mdelapenya.xyz/olympus/) and select **Update**,
**Recover** and **Re-review**. Watch the revision change and the attempt
count stay at two during recovery. Select an island to explore its activity.
To run the same simulation locally from the checkout, use `npm run demo`
with Node.js 22 and Go 1.25.6. See the [Observatory guide](observatory/README.md)
for the native CLI and private team reports.

## Project guide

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

For development, see [Contributing](CONTRIBUTING.md). Run `go test ./...`
and `npm test` from the checkout. The PR watcher tests require `jq` and
either `shasum` or `sha256sum`.

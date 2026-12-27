# Supervised work

## Ownership and failure model

Delivery-only enrollment stays unchanged. The sandbox automation process owns
the Socket Mode connection and writes mention references before advancing its
cursor. The GitHub scan replaces a snapshot. Neither proves acceptance.
A host supervisor independently reconciles authoritative observations, including
thread replies. It never uses the transport cursor as a task checkpoint.

Use one private operator directory per team on one host. A kernel lock excludes
a competing publisher. Keep normalized receipts and external write intents in
private atomically replaced JSON, separate from the Beads graph. Write the
receipt before creating a deterministic bead. A retry can recover a bead created
before a crash by ID. An ambiguous outbound request requires positive read-back
before progress. Never replay a possibly successful write just because a read
came back empty. Only the host publishes. Workers receive no publication token.
An interrupted worker cannot be replaced on heartbeat expiry alone.

## Store decision

Use bd 1.4.2 with Dolt 2.9.1 in server mode, in a private operator workspace
outside every product checkout. Two concurrent bd update --claim processes
against the same task returned one success and one conflict. The winning actor
was visible via bd show --json. A claim does not fence external writes or
guarantee a worker has exited. The supervisor must check ownership again before
publication and reconcile external effects independently.

## Scope of the review pilot

This experimental path runs one reviewer for one configured repository and
author. No enrollment invokes it. Each reviewer needs a separate private host
directory and an exclusive publication identity. Do not share that identity
with another publisher. The operator owns the bridge, keys, quota and process.
The team supplies the reviewed roster and routing policy. Assignment cannot
change the credentials or enable merge, deployment or provisioning.

GitHub discovery looks for a `Reviewers: @reader` line in the open PR body
and checks its author. The configured author must also post a message like

```text
to: reader <@U222> https://github.com/sample/service/pull/42 aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa checks pending: integration
```

Use one PR, SHA and destination per message. Either service can deliver first.
History scans start at the configured UTC boundary. Set it before the oldest
thread root of interest. Both roots and replies are paginated and re-read,
so the sandbox's existing receiver remains the only Socket Mode client.
Use a dedicated low-volume channel. A partial read, expired token, rate limit
or malformed response cannot authorize work. The initial deadline starts at
first observation of a nonempty head. A changed head restarts the clock. Business hours run Monday through Friday from 09:00 to
17:00 in the configured time zone. Missing requests produce a reminder to
the sender and an escalation to the chief. A new reviewable head after
acceptance reuses the thread. When the current SHA and PR link are missing,
the reviewer posts an unmentioned status reply. Closure or removal retires the assignment.

The host journals the request, claims its bead and starts the guest process.
The guest fetches the exact objects and checks out the head in a temporary
repository. It waits for the execution ID before invoking a model. The host
rechecks enrollment, live assignment, request and lease, posts acceptance,
and persists release before returning the ID. The guest reviews the patch
from a clean directory with a fresh session. The host verifies again before
writing a commit-specific GitHub review. Completion requires reading the
matching marker, login, commit and verdict back from GitHub. Slack gets the
link, revision and verdict. GitHub and Slack each have independent write
intents. No provider supports a transaction spanning both services.

## Isolated verification

```sh
go test -race -count=1 ./internal/supervisor
sh integration/slack/test.sh
# With bd 1.4.2, dolt 2.9.1, git and jq on PATH
sh integration/supervisor/beads.sh
```

The first suite starts real subprocesses with deterministic stand-ins for
the two model CLIs. It uses local Git objects and simulated provider responses.
A fixture author commits a change, corrects it, fast-forwards the approved
head and removes its clean worktree. The Slack suite runs the pinned emulator
and checks delivery plus repeated discovery of an addressed thread reply.
The Beads suite creates an isolated HOME, races claimants, checks dependency
release and history, runs the process pilot and restores a stopped snapshot.
For an explicitly authorized guest smoke, build a Linux olympus-agent and
pipe its bytes to `sh -c "$(cat integration/supervisor/guest.sh)"` inside an
already running disposable environment. The script creates its own HOME and
local repository and never invokes an installed model.

## Host configuration

Provision a mode-0700 directory outside all checkouts and mounts. Use a
dedicated OS account, authenticated local Dolt service and restricted network
access. The fixture's passwordless loopback server is for isolated tests only.
Initialize a server-mode store with prefix `review` inside its `tasks`
subdirectory. Keep the Dolt password in the host credential manager.
Example `policy.json` with synthetic values

```json
{
  "Team": "example", "TeamRoot": "/srv/example-team",
  "Repo": "sample/service", "Workspace": "T111", "Channel": "C111",
  "Author": "writer", "Sender": "U111", "Reviewer": "reader",
  "Handle": "reader", "Bot": "U222", "Chief": "U333",
  "Guest": "reader-box", "SandboxID": "fixture-id", "Runtime": "codex",
  "TimeoutSeconds": 180, "MaxRuns": 4,
  "ReminderHours": 2, "EscalationHours": 24, "Zone": "UTC",
  "Since": "2026-12-01T00:00:00Z"
}
```

The operator installs a trusted executable named `connect` in the private
directory. It receives the sandbox name as its only argument. It must connect
to an already running, authenticated guest and run `olympus-agent review-worker`
with stdin and stdout connected, no PTY and no environment forwarding. Pin
the destination independently of the name. For example, a preconfigured SSH
alias with a pinned host key and a forced command can use

```sh
#!/bin/sh
set -eu
test "$1" = reader-box
exec /usr/bin/ssh -T -o BatchMode=yes -o StrictHostKeyChecking=yes reader-box
```

The operator must provide the transport. Stock sbx exec can boot a stopped
sandbox and is unsuitable for this bridge. Inventory checks use only
`sbx ls --json`. A separate credential-free runtime home and restricted
network are essential. Give the guest read access to the repository and a
metered inference account. Do not expose host keys, Slack or write tokens,
MCP integrations, unrelated files or secrets to model tools. Treat patches
and generated review text as untrusted. Never enable automatic publication
against sensitive code without an independent content and permission review.

Provide these variables to the host supervisor through a private launcher

- `OLYMPUS_REVIEW_TOKEN` for the reviewer, with repository PR read/write.
- `OLYMPUS_BOT_TOKEN` for the configured Slack user with chat write.
- `OLYMPUS_HISTORY_TOKEN` with channel history and thread read access.
- `BEADS_DOLT_PASSWORD` when required by the local store.

The provider destinations are api.github.com and slack.com. Redirects are
disabled. The host receives no Socket Mode token. The task budget counts
guest starts across restarts, including failed starts. A maximum of three
attempts per revision applies before release. The guest timeout is at most
240 seconds. Claude has a one-dollar per-call cap. Enforce other monetary
limits at the provider. Actual usage is unknown.

## Operation and rollback

```sh
olympus team supervise status "$private"
olympus team supervise start "$private"
olympus team supervise pause "$private"
olympus team supervise resume "$private"
olympus team supervise drain "$private"
```

Status reads the local journal only. It reports the owner, worker phase,
generation, attempts, last and next scan, deadlines, evidence and problems.
For read-only monitoring, export that JSON through the operator account.
Keep the private directory inaccessible to dashboards. Pause persists across
restart and gates execution and publication. Drain lets the current cycle
finish and exits. Resume clears both controls. Restart the service after a
drain. SIGTERM cancels the bridge. The guest independently enforces its
timeout. An interrupted released worker requires process and evidence
inspection. Do not start a replacement solely because the lease expired.

On macOS install a private LaunchAgent in ~/Library/LaunchAgents with a
unique Label per reviewer, ProgramArguments containing the absolute path
to a mode-0700 launcher, RunAtLoad true, KeepAlive with SuccessfulExit false
and ThrottleInterval 60. The launcher should set PATH, fetch credentials
without tracing and exec the foreground start command. Use
`launchctl bootstrap gui/$(id -u) "$plist"` to install. Leave stdout and
stderr discarded or rotate private diagnostic files with newsyslog. Never
log raw API responses, prompts or tokens. Sleep suspends scans, logout ends
the agent and network loss backs off from one to fifteen minutes. The next
successful scan re-reads both providers. To uninstall, drain and use
`launchctl bootout gui/$(id -u) "$plist"`, then remove the plist. Leave the
existing delivery receiver running throughout.

Keep receipts and intents at least as long as provider replay is possible.
Before upgrading, drain, stop Dolt, and take a protected consistent copy
of policy, journal and task store. Restore together with the same versions
and paths. Unknown journal versions or a mismatched policy fail closed.
Inspect pending write markers against the original thread and PR after a
restore. Missing evidence is ambiguous. Preserve the journal and investigate
before authorizing further work. Never reset a budget by deleting state.

## Remaining validation

The live provider and paid runtime pilot is outstanding. The production path
does not yet implement issue triage, author execution, same-head discussion
routing, merge, cleanup or an Observatory UI. The local Git scenario exercises
the handoff with those author and merge decisions supplied by the test.

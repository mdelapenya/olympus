# Olympus Observatory

Watch a team as a group of floating islands. Select any island for coverage,
the time of the last successful sample and recent activity. List gives a compact
keyboard-accessible view. Pause motion stops the scenery and event effects.
The initial setting follows the device's reduced motion preference.

To try the offline demo, run these commands from the Olympus checkout.

```sh
scripts/build-observatory-go.sh
build/olympus/olympus observatory demo
```

Open [the observatory](http://127.0.0.1:7777) on the same host. Set `PORT` to
change the port or use `PORT=0` to allocate a port and print its URL. Stop with
Ctrl+C. Demo generates synthetic activity offline.

## Watch your first agent

Follow [guided enrollment](../ENROLLMENT.md#guided-enrollment-from-the-cli)
to build Olympus and enroll `builder`. From the Olympus checkout, confirm the
handle and start the viewer.

```sh
build/olympus/olympus agent list --team ../example-team
build/olympus/olympus serve --team ../example-team
```

Open [127.0.0.1:7777](http://127.0.0.1:7777) and select `builder`. Git
observation needs batch SSH access to the sandbox's `<sandbox>.sbx` alias.
After the first sample, try the [local README task](../WORKFLOWS.md#your-first-task)
and watch for a changed file.
If the lamp stays amber, check [probe coverage](#what-the-lamps-mean).

### Choose private preferences

For sandbox Git activity alone, skip this step. To choose artwork or limit
worktree coverage, create `$HOME/.config/olympus/team.json` outside the team
repository with permissions `0600`. Use the exact lowercase handle from
`agent list` as the key, even when the sandbox has a different name.

```json
{
  "builder": {"island": 3, "limit": 4}
}
```

Stop the first server with Ctrl+C and start it with your private file.

```sh
build/olympus/olympus serve --team ../example-team \
  --mapping "$HOME/.config/olympus/team.json"
```

Only include enrolled handles. If the viewer reports an unknown handle,
compare the keys with `agent list`, including case. Team inventory supplies
the sandbox name and pinned ID, so you can leave both out of the mapping.
For an enrolled host agent, explicitly include its matching absolute
`host` path to authorize observation.

To opt an agent into [T3 activity](#sessions-tools-and-subagents), add
`"t3": true` to that agent's private entry. Putting it in the shared
inventory cannot enable history. [Conversation access](#private-conversation-reader)
also requires a reader key or one-time login.

## A living roster

Team mode watches the [enrollment](../ENROLLMENT.md) inventory at
`team/agents.json`. Enroll as usual. On the next poll the new agent gets
a named island. Removing a record withdraws its island and events. A changed
record starts a fresh baseline. Every poll rereads inventory and mapping;
results from the previous target generation cannot overwrite the new one. An empty object is a valid team. A missing
or malformed inventory shows a warning and suspends new sampling until fixed.

If a private entry specifies a target, it must match the team record.
Conflicting names, IDs or host paths cause the join to fail. A host without
private authorization stays unavailable while other islands remain live.

## Watch workspaces without a team

Standalone `olympus observatory serve --mapping FILE [--profiles TEAM]` retains
its independent mapping-only mode. Use distinct aliases and one entry per
workspace. Update by atomic rename.

```json
{
  "builder": {"sandbox":"worker-c","sandboxId":"example-id","island":3},
  "observer": {"host":"/absolute/path/to/checkout","island":0,"limit":4}
}
```

Use the exact name and ID from `sbx ls --json`. A changed ID requires
operator verification. A mismatched ID displays **Identity changed** and skips
probing the replacement; there is no fallback to host. Island styles 0–5 are observatory, star temple, library,
forge, amphitheatre and throne. Omit the style for a stable assignment from
the alias. Styles repeat for larger teams. Names remain unique.

## Read an island’s soul

Open an island to see its optional local `portrait.png` (up to 10 MiB).
Expand **Soul** to read `team/<lowercase-alias>/soul.md`.
Team mode uses the team root. For a private mapping, append
`--profiles ../example-team` to the launch command. Reopen the section to
refresh it. The viewer formats headings and paragraphs, leaving links and
HTML inert. It skips symbolic links and Markdown files over 128 KiB.

Profiles are served on demand to the local viewer, outside the activity
stream. Treat them as readable by other users on this host. Keep sensitive
information out of profiles. Omit `--profiles` in mapping mode to disable them.

## Sessions, tools and subagents

In a private mapping, add `"t3": true` to each agent whose runtime history
you want to see. The island displays the latest event and its age. Open
**Activity** or an island to filter by sessions, turns, tool calls, subagents
or repository changes. Each turn represents one provider execution in T3.
A run can have zero, one or several turns. Observatory shows each sampled
turn’s latest status and uses its completion time when available, otherwise
its start time. Subagent labels link starts to outcomes within the workspace.
A start records an observation and does not guarantee a task is still running.

The probe queries the local T3 statev2 database read-only, scoped to the
exact workspace root. The Go probe uses an embedded SQLite driver. Each refresh
samples the eight most recently updated threads, up to 16 items and three
provider turns per thread, and keeps up to
12 records per event type within 24 hours. Session rows show the last state
update. This sample can miss events. A missing or incompatible database
leaves Git monitoring available. The feed includes categories, statuses,
timestamps, tool names where available, short hashed subagent labels and
numeric references. Shell commands have a generic label. Other local users
can see this summary. Prompts, arguments and results stay out of the feed.

## Private conversation reader

Enable only for trusted projects and users. Private transcripts and tool
inputs and outputs may contain secrets. Use a private directory outside the
repository and never share the key.

```sh
mkdir -p "$HOME/.config/olympus"
OLYMPUS_READER_KEY_FILE="$HOME/.config/olympus/reader.key" \
  build/olympus/olympus observatory serve --mapping /path/to/observatory.local.json
```

Use a mapping entry with `"t3": true`. The server creates an owner-only key.
Select Browse conversations on an island or select a runtime event.
Choose the key file in the local viewer. Lock or reload to clear the in-memory
key. To rotate it, restart with a fresh key path.

For a one-time login without a key file, run the server in a private terminal.

```sh
olympus observatory serve --mapping /path/to/observatory.local.json --login
```

Open the private link within five minutes. Anyone with the unused link can
read private activity, so keep it out of shared logs. The browser removes
the fragment and exchanges it once for an eight-hour session held in tab
memory. Lock or reload to forget it. Restart the server to revoke it or
issue a fresh link. The existing key file can also be enabled as a fallback.
The listener remains restricted
to loopback. For a trusted local forward use the same local port.

The archive lists project conversations beyond the sampled feed, newest
first in pages of 20. A session opens its conversation, which can span
multiple sessions. Select a turn to narrow it down, or a tool to fetch
its stored details. Subagents link to their assignment, result, parent and
available child transcript in the same project. The newest page follows the island’s samples
automatically, normally every five seconds. Older pages stay fixed until you
return with Newer. Server-Sent Events carry observation metadata only.
The open reader fetches details separately with its existing authorization. The reader shows recorded user and assistant messages and skips
hidden reasoning, attachment binaries and secret-request records. Individual
responses over 8 MiB may be unavailable. Git observations have no transcript.

## Village demo

Run `npm run demo`. The simulated review follows Atenea as she reviews
Hefesto’s repair to the village gate. Select a numbered stage to pause and
inspect the issue, PR, revision and attempts. Compare Recover and Re-review
to see the same launch resume. Play story advances every eight seconds.
Reduced motion starts the story paused. The public export runs the same
simulation entirely in the browser.

Open Village life. Follow a messenger on an errand,
open a workshop record, or visit an island’s chronicles. The browser builds
60 fictional conversations with 360 events and adds another event every
four seconds. No sandbox connection, credentials or profile data are used.

`olympus observatory export [OUTPUT-DIR]` writes a standalone browser bundle.
The default is `dist/olympus/` relative to the working directory.
The exporter updates the eight demo files and preserves other files in the
destination. The static page blocks network connections to data sources.

Build the native binary with `scripts/build-observatory-go.sh` and run
`olympus observatory export`. `npm run build:demo` is a local alias
from the checkout. Pass an explicit output directory when invoking an installed
binary from another directory.

## What the lamps mean

Green indicates successful observation. A change count is outstanding Git
state across sampled trees. A recent edit, clearing or local commit gets a
temporary label and a spark. Git history holds the last 60 events in memory.
A clean tree says nothing about whether an agent is thinking or reviewing.
Evidence belongs to the workspace and does not establish authorship.

Amber indicates missing evidence. Check the last sample time and coverage.
After two missed intervals a connected reading becomes stale. A failed
probe backs off up to 40 seconds. Check the configured host path or verify
that batch SSH to the existing `<sandbox>.sbx` alias opens in the workspace
with Git available. Host key verification is mandatory. The
collector skips stopped, missing and mismatched instances before SSH.
It never calls `sbx exec`, enrolls users or provisions SSH.

While a dashboard event stream is open, the host rereads the roster every
five seconds. With no viewers it checks once a minute. The first viewer
triggers an immediate refresh. Up to six probes run concurrently with a
45-second deadline per sample. Large rosters can take several
cycles. The probe checks linked worktrees including detached ones, two at
a time. A positive limit selects the primary tree plus others by root
directory modification time. Edits inside nested directories might not
change that order. Omit the limit for full coverage. Failed or excluded
trees reduce the displayed coverage. Large repositories may need a limit.

The probe compares Git status, file sizes and modification times, and the
latest HEAD reflog entry. It skips submodules and ignored files. Brief
changes between samples, identical metadata, absent reflogs or multiple
commits in one interval can hide activity. Checkout and fetch alone should
not trigger commit celebrations. This is a sampled view, not an audit log.

## Trust boundary

Use only trusted workspaces, SSH configuration and inventory. The host
stores the Linux probe under `$HOME/.cache/olympus/probes/<sha256>` in each
sandbox. It checks the digest before execution and uploads a verified
replacement on a cache miss. The cache holds executables only. Opaque fingerprints and
counts return to the collector. No App credentials, chats, patches or PR
watch state are needed. The activity stream includes display aliases, artwork
indices, source types, counts, timing and event labels. No external assets
or analytics are loaded. The summary is unauthenticated on IPv4 loopback.
Other local users can read that summary. Do not expose it through a proxy.

Run `go test ./...` for offline regression tests. To exercise discovery with
a disposable team, add a second workspace while the page is open, edit a
file twice, commit in a linked worktree, then remove the mapping. Check the
activity log, island count and detail panel without reloading.

### Native Observatory

Build the native controller and Linux probes with `scripts/build-observatory-go.sh`.
The optional first argument selects the output directory (default `./build/olympus`).
The build uses Go 1.25.6 and produces `olympus`, `olympus-linux-amd64`, and
`olympus-linux-arm64`. Run `build/olympus/olympus observatory demo` for the
synthetic view, or `build/olympus/olympus serve --probe-dir build/olympus --team TEAM_ROOT`
for a live team. A private mapping uses `olympus observatory serve --probe-dir DIR
--mapping FILE --profiles TEAM_ROOT`. The canonical `serve --team` command joins team metadata and optional private
mapping; the `observatory` namespace preserves standalone commands. When `--probe-dir` is omitted, the
controller looks for the probes next to its executable.

For direct diagnostics, run `olympus observatory probe observe LIMIT git|t3`
or `olympus observatory probe read KIND REF PAGE` from the target workspace
with the binary on PATH. The probe emits JSON to stdout. The read command
can return private T3 data.

The controller listens on IPv4 loopback; `PORT` selects the port. Sandbox probes
require Linux amd64 or arm64, a writable and executable home cache,
`sha256sum`, `mktemp` and `timeout`. The host remembers the architecture
by sandbox name and immutable ID. SSH uses a private socket per
target and closes idle connections after two minutes.
Removing old probe files while the server is stopped is safe. The next
sample restores the current version.

## Supervised work

In team mode, set `OLYMPUS_SUPERVISOR_REPORT` to an absolute path.
All dashboard viewers can see the chosen report. Limit access to the team.
For the legacy [supervisor](../SUPERVISION.md), use a member’s `report.json`. Use an operator-owned copy
with mode 0600 if the dashboard runs separately. Never share the journal
or mount the operator directory. The read-only panel shows scan freshness,
pause or degraded state, ownership, issue or PR, phase, revision and attempts
for up to 100 entries. Missing or invalid reports hide the panel. Demo mode
ignores this setting. The dashboard cannot start workers or change ownership.

### Selected reconciliation runtime

Use the inspection configuration from [Supervision](../SUPERVISION.md).
In a private operator shell, set `root` to the selected supervisor root or
a member directory. Refresh a separate file with an atomic rename. Stop
the loop with Ctrl+C.

```sh
umask 077
dir="$HOME/.local/state/olympus/dashboard"
mkdir -p "$dir"
while true; do
  tmp=$(mktemp "$dir/report.XXXXXX") || exit 1
  if olympus team supervise reconcile-report "$root" > "$tmp"; then
    mv "$tmp" "$dir/report.json" || exit 1
  else
    rm -f "$tmp"
  fi
  sleep 30
done
```

In a second shell, start the viewer with the matching enrollment.

```sh
OLYMPUS_SUPERVISOR_REPORT="$HOME/.local/state/olympus/dashboard/report.json" \
  olympus serve --team ../example-team
```

Expand Reconciliation to see the mode, epoch and report time. A snapshot
older than five minutes is stale. An unavailable store hides the work rows.
The timestamp records inspection time, independent of provider health.
An event may have several recipients. A delivered event and a work
acknowledgement measure different steps. A finished turn can still belong to
a subscribed assignment. Retirement ends that assignment.

Rows show up to 100 assignments, with blocked work first. Attempts include
earlier revisions. The report omits repository names on this path, so use
private inspection to disambiguate matching PR numbers across repositories.

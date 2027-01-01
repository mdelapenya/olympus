# Supervised work

## Ownership and failure model

On the legacy path, delivery-only enrollment stays unchanged. The sandbox automation process owns
the Socket Mode connection and writes mention references before advancing its
cursor. The GitHub scan replaces a snapshot. Neither proves acceptance.
A host supervisor independently reconciles authoritative observations, including
thread replies. It never uses the transport cursor as a task checkpoint.

On the legacy path, use one private operator directory per repository and agent pair on one host. A kernel lock excludes
a competing publisher. Keep normalized receipts and external write intents in
private atomically replaced JSON, separate from the Beads graph. Write the
receipt before creating a deterministic bead. A retry can recover a bead created
before a crash by ID. An ambiguous outbound request requires positive read-back
before progress. Never replay a possibly successful write just because a read
came back empty. In review and lifecycle mode the host publishes. In directed mode the
trusted guest broker publishes. Keep publication credentials out of model input.
An interrupted worker cannot be replaced on heartbeat expiry alone.

## Selected reconciliation store

The legacy JSON path remains the default. Selection uses a separate supervisor
Dolt store, distinct from Beads and the webhook relay. Keep its configuration,
snapshots and exports private. `reconciliation-migration.json` supplies the
installation, epoch and independently verified inventory, including any exact
legacy review proofs. `reconciliation-config.json` pins members, repositories
and readers. It contains `Shadow`, `Repositories`, `ClockProfiles` and
`Members`. Member pins include enrollment epoch, Slack and sandbox identities,
primary repository and reader App and installation identifiers. The bridge
verifies the viewer and repository identity. Its live credential installation
number is an operator pin, not a bridge attestation.
`reconciliation-sql.json` contains the private store connection.
Status and export use `reconciliation-inspect-sql.json` with a read-only
account. A repository grant does not replace the primary Slack roster.

With the daemon drained, use `olympus team supervise reconcile-stage ROOT` to
capture and stage the frozen sources. Repeat staging on synthetic data and
compare the report. `reconcile-select ROOT` verifies the frozen sources and
store and selects delivery-only mode. `reconcile-activate ROOT` requires clean
staging without quarantines or uncertain writes. Pending legacy relay work can
carry over only when its frozen count, routes and recorded members match and
the configured repository and reader pins agree with selected enrollment.
Unverified carryover blocks activation; reconcile it before retrying. Activation
marks authority dirty before selected writes. On startup the supervisor restores
the recorded recipients durably before starting selected loops or acknowledging
relay work; a failed restore is retried. It does not add members from a current
route to a historical event. Duplicate delivery converges on the same recipient
dispositions. Validate the runtime's execution
proofs separately before any activation. For isolated shadow comparison use
`reconcile-stage-shadow ROOT` and `reconcile-select-shadow ROOT` on an
independent cloned private root, a distinct installation and isolated `reconciliation-shadow-sql.json` store with `Shadow` enabled. Shadow has no
live socket, relay ACK, model launch, claim or publication authority.

Each native wake recipient is settled against the exact generation and effects
bound by its complete provider read. Pending or uncertain obligations hold that
recipient even if a sibling effect succeeded. A later hint with the same
discussion does not inherit an old refusal or success. Older unassociated wake
receipts remain pending while the object is open; independent terminal evidence
can settle them. Inspect the affected recipient and provider evidence rather
than assuming a repeated snapshot proves its outcome.

A durable, proven no-start permits other eligible work for the same member to
proceed; the original event may remain queued for retry. An unknown settlement,
unresolved reservation or possibly started process holds the member. Preserve
the evidence and use the exact launch recovery procedure below before releasing
that capacity. Other members and independent provider retry scopes continue.

`reconcile-status ROOT` reports mode, epoch, availability, dirty state,
observed, pending, queued, delivered, rejected, completed, retired and work
acknowledgment counts, plus hashed association scopes, states and reasons.
A store outage can leave only mode, epoch and unavailable status visible.
For [Observatory](observatory/README.md#supervised-work), run
`reconcile-report ROOT` with the same inspection configuration. It writes
a dashboard summary to standard output. Use a member directory to narrow
the snapshot. Keep the report private and separate from the store archive.
The selected store remains authoritative when unavailable. Resolve the outage
before resuming work rather than switching back to stale journals.
`reconcile-export ROOT` writes a private store archive. Check permissions before preserving it.
`reconcile-delivery-only ROOT` disables selected effects while retaining the
selected authority. `reconcile-rollback-check ROOT` permits legacy restore
only with unchanged sources and matching clean staging. After selected writes,
preserve and export the selected store. A writable legacy conversion is not
supported. Keep delivery-only and repair forward unless an independently
validated compatible recovery is available. `reconcile-restore-legacy ROOT`
removes only a verified clean selector.

To reactivate a dirty selected store after an authorized repair, stop the
delivery-only daemon and finish the repair first. Export the selected store,
then invoke `reconcile-activate ROOT` with the unchanged protected
`reconciliation-export.json` in place. Activation drains members and
structurally validates a fresh archive against that exact export. A missing,
stale or mismatched export blocks activation. The selector remains dirty and
the same store retains queued, terminal, inhibited and uncertain work; do not
clear the dirty marker or fall back to legacy journals.

### Diagnosing a review with zero attempts

Inspect selected status and association reasons first. Check that the exact
addressed source, sender, primary roster, repository grant, reviewer assignment,
open PR and current head are independently verified. Missing or ambiguous
references remain held. Check retired and rejected counts, provider read errors,
queued work and the member's pause or drain controls. A completed worker turn
is distinct from a retained assignment. A new head invalidates queued work
for the old revision while the authorized assignment remains active. A verified binding follows a new head
without another ping and duplicate wakes converge. A session alone cannot
restore authority. Legacy adoption requires the exact independent review proof
and an unambiguous source. The migration report records missing or ambiguous
legacy associations. Never revive retired work from session history.
The selected runtime retries Slack, GitHub repository and execution scopes
independently. Correct the affected evidence and inspect the next status. Do not start a second worker or infer a launch from a missing attempt.

If Slack was handled but a GitHub-only review update does not wake the
reviewer, check the review association as well as enrollment. Enrollment and
the primary mention roster establish the member and eligible senders; they do
not by themselves pair a GitHub author with a Slack sender. The primary
`policy.json` uses `Author` and `Sender`, with further pairs in
`AdditionalAuthors`. An additional repository instead needs its explicit
author pairs in `review-repositories.json` and the same primary roster
eligibility. A native review receipt must associate the exact addressed Slack
request with that repository and PR; GitHub assignment alone does not create
that association. `missing-review-association` means the wake remains pending
without the required active association; `review-membership-ended` records a
verified ended review membership and rejects that wake. Inspect the specific
reason and provider evidence before correcting a grant or requesting fresh
authorized work. Preserve the existing journal and its receipts and retirement
evidence; do not reset it to force a wake.

Selected native team implementation review can release using its verified
enrolled guest envelope. The stock transport does not attest effective capability
isolation. Native team issue authors and team plan authors and reviewers can
also use their verified enrolled guest envelope. Restricted profiles require
their own enforced proofs and unsupported releases hold safely. After an ambiguous start, the current guest receipt lookup
returns `native-receipt-lookup-unsupported` and retains capacity. A timeout,
missing process or reboot does not prove that the guest did not start. Preserve
the attempt and seek trusted receipt evidence before recovery. Provider calls
remain bounded. The native model path has no arbitrary inference deadline.

For an audited resolution, drain the selected member and stop the daemon.
`reconcile-resolve-launch ROOT` reads the owner-only
`reconciliation-resolve-launch.json` from the absolute selected root. It
requires a dirty active or delivery-only selector, private ownership and the
member drain and exclusive locks. Supply the exact selected launch identity,
version, binding and verified evidence; an identical request is idempotent.
Supported actions record a verified start or finish, confirm a proven no-start,
or retire an uncertain launch. No-start rejects the original work rather than
replaying it. Retiring uncertainty preserves the fence and holds capacity; it
does not prove exit or publication. The stock guest lookup remains unsupported.
A PID, reboot, elapsed time or operator assertion is not a receipt.

Before any live rollout, compare shadow and existing decisions on the same
recorded observations. Investigate unexplained differences and rehearse both
clean restore and dirty delivery-only recovery. A live canary requires its own
authorization and verification of the applicable execution boundary.

Native team plan review can use an exact issue-comment URL in the addressed
request. A linked implementation requires the independent reviewer's exact
plan decision, the implementer's own current grant and a separate exact Slack
source. Approval alone grants no implementation authority. A team implementation
grant can set the optional `PlanReviewer` field to the independent reviewer's
member handle. When omitted, one reciprocal private plan-review grant for the
same issue and base can identify the link; if none exists, the grant admits
direct implementation. Ambiguous or unreadable matching evidence holds the
request. Existing grants may omit the field; set it explicitly when migrating a
linked workflow to pin the intended reviewer. `PlanReviewer` is valid only for
a team implementation author and must identify another member in the same
repository. Native unbound Slack
conversations require current primary mention and sender enrollment and exact
Slack evidence; a resumed turn must match its recorded lineage and execution
context. A native marker proves neither role completion nor publication.

The owner serializes the final local authorization check and process start
against accepted retirement and pause controls. Preparation and provider reads
occur outside the short gate. A remote change after the final read remains an
external race. A finished native marker alone does not establish a verified
review or other role outcome.

## One daemon per host

Use `olympus daemon` for several guest-backed engineers. One scanner per
Slack workspace and channel reads a page once for everyone. One loop per
engineer handles Socket Mode wakeups, the private queue, GitHub verification
and execution. The daemon requires `GuestAPI` and direct mentions for every
listed engineer. Directed dispatch and the separately credentialed lifecycle
mode retain their own commands. Enabling the daemon grants no new authority.

1. Prepare each member directory as described below, including `mentions.json`,
   the pinned bridges and the Beads store. Put them under a private 0700 root
   with the handle as the directory name. Use 0600 for policy and configuration
   files. The manifest is explicit. Unlisted directories are ignored.
2. Check each member with `olympus team supervise verify "$root/reader"`.
   Drain old services, wait for `Running` to become false, then unload their
   startup entries. Preserve all journals and stores. Resume only members
   that were running before the migration.
3. Run the following with the same PATH as the old launchers, including the
   sandbox CLI, bd, Dolt and the pinned transports' dependencies.

```sh
umask 077
printf '%s\n' '["reader","writer"]' > "$root/daemon.json"
exec olympus daemon "$root"
```

On macOS use one LaunchAgent with the daemon executable and absolute root
as its arguments. Set RunAtLoad and KeepAlive, with a throttle interval.
Use a private working directory and stderr log. Stop the job with bootout
before switching back to individual launchers. A root lock rejects duplicate
instances. Existing member and publisher locks still apply.

4. Verify `LastScan` and `Reader` in each private `channel-*.json` and check
   `olympus team supervise status "$root/reader"` for each engineer. Once
   history is healthy, write the exact channel ID to the guest's private
   `~/.local/state/olympus/host-history` file. The updated automation receiver
   reads it on each connection. This disables only guest history recovery
   for that channel. Preserve the existing member, app, repository and channel
   arguments when restarting an existing combined receiver. Keep one socket
   per Slack app. Remove the marker and reconnect before rolling back.
5. Pause, drain or resume one member with the existing commands. A drained
   member releases its lock. Resume lets the daemon reopen it automatically.
   Drain all members before replacing the daemon or changing the manifest,
   policies or sender lists. Restart to load changes. Keep earlier channel
   checkpoints until the new audience has reconciled its retained history.

Each scanner chooses an available enrolled guest and verifies its Slack
identity. A read failure tries another eligible reader. Every selected
recipient independently verifies the live Slack thread before acting.
References for offline members survive until their journals record them.
An offline channel catches up when a reader returns, within Slack retention.
A missing or invalid manifest or policy prevents startup. A running member's
temporary failure does not stop peer loops. Inspect daemon stderr for scanner
failures and the individual journal for execution failures.

## Optional GitHub wakeups

The daemon can consume the private [relay](WEBHOOKS.md) over mutual TLS.
Leave this off until the operator verifies baseline GitHub capacity for
scheduled polling and fresh author checks, including runner recovery.
Issue-only team authors require a complete open PR list under their own
identity even with wakeups disabled. Multiple matches or incomplete pages
defer release. Explicit PR grants remain pinned.

Upgrade the guest provider bridge first. It must allow authenticated
`GET /repos/{owner}/{repo}` for the pinned repository and forward GitHub
rate limit and retry headers. Verify the canonical full name and numeric ID
with the repository administrator. Keep the host key out of guest mounts.
Use a private 0600 `github-wake.json` in the daemon root. This example uses
synthetic IDs and paths.

```json
{
  "enabled": true,
  "url": "https://relay.example.invalid",
  "ca_file": "/private/relay/ca.pem",
  "cert_file": "/private/relay/host.pem",
  "key_file": "/private/relay/host.key",
  "routes": [{
    "observer": "sample",
    "installation_id": 20,
    "repository_id": 10,
    "repository": "sample/service",
    "members": ["reader"],
    "reading_installations": {"reader": 30}
  }],
  "budgets": [{"installation_id": 30, "requests_per_hour": 120}]
}
```

Use the observer installation in the route and each member's reading App
installation in `reading_installations`. Allocate disjoint shares across
hosts. Members using the same installation share a rolling hour of optional
GitHub reads on this host. Missing mappings or zero allowance disable those
reads. Preserve the private 0600 `github-inbox.json` across restarts. It holds
pending work per member, generation checkpoints and usage. After disk loss
keep optional reads disabled for a full hour to avoid double spending.

Use the same drain and restart procedure as for policy changes. Include
only enrolled primary repositories or explicit additional reviewer grants.
The host checks repository metadata before targeted provider work. Resolve
renames and transfers manually. Reconcile retained work under the original
policy before removing a route. Disabled or removed routes can leave
unprocessed entries on disk.

The daemon saves each batch before acknowledging it. A member can wake
between scans to recheck a single object and its authorized sessions.
Ordinary jobs and plan actions wait for scheduled reconciliation. Missing
request notices wait for a later successful channel scan and member intake.
Inspect daemon stderr for relay failures and lag over five minutes, and
compare pending entries with member journals, provider health and usage.
Repeated pagination failures or a read larger than the allowance need
operator investigation. Keep regular scans enabled. To stop the consumer,
set `enabled` to false and restart. Preserve the inbox and reconcile
before decommissioning the host binding.

## Store decision

Use bd 1.4.2 with Dolt 2.9.1 in server mode, in a private operator workspace
outside every product checkout. Two concurrent bd update --claim processes
against the same task returned one success and one conflict. The winning actor
was visible via bd show --json. A claim does not fence external writes or
guarantee a worker has exited. The supervisor must check ownership again before
publication and reconcile external effects independently.

## Review-only mode

This experimental path runs one reviewer for one configured repository and
author. No enrollment invokes it. Each reviewer needs a separate private host
directory and an exclusive publication identity. Do not share that identity
with another publisher. The operator owns the bridge, keys, quota and process.
The team supplies the reviewed roster and routing policy. Assignment cannot
change the credentials or enable merge, deployment or provisioning.

GitHub discovery looks for a `Reviewers: @reader` line in the open PR body
and checks its author. The author can send `@reader please review #42` with a real Slack mention. Olympus resolves the head from GitHub and checks it again before acceptance and publication. To pin an explicit revision, use

```text
<@U222> https://github.com/sample/service/pull/42 aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa checks pending: integration
```

Use one PR and destination per request. Either service can deliver first.
History scans start at the configured UTC boundary. Set it before the oldest
thread root of interest. Both roots and replies are paginated and re-read,
so the sandbox's existing receiver remains the only Socket Mode client.
A partial read, expired token, rate limit
or malformed response cannot authorize work. The initial deadline starts at
first observation of a nonempty head. A changed head restarts the clock. Business hours run Monday through Friday from 09:00 to
17:00 in the configured time zone. Missing requests produce a reminder to
the sender and an escalation to the chief. A new reviewable head after
acceptance reuses the thread. When the current SHA and PR link are missing,
the reviewer posts an unmentioned status reply. Closure or removal retires the assignment.

Before launching a native reviewer, the detached runner checks the original
Slack message, current reviewer assignment and head again after checkout.
If the request was edited or deleted, a fresh verified request can replace it.
A provider failure leaves delivery pending. A confirmed removal revokes
the old request even if the reviewer returns on the same head.

On the legacy path, for a reassigned review, the author sends a fresh request after retirement.
Olympus checks its Slack timestamp and the current GitHub assignment,
then starts a new review without inheriting the old thread. If an older
journal lacks a retirement time, wait for the first scan of the renewed
assignment before sending the request. Managed lifecycle jobs retain their
original retirement evidence for manual merge verification.

In selected mode, a clean verified historical retirement is a scoped hold,
not an installation-wide quarantine. A new generation requires a verified
same-workspace cutoff, a fresh request strictly after that cutoff and current
exact PR and review authority. Missing or incomparable clock evidence and
provider failures hold the affected work. The retirement and cutoff remain
durable; unrelated eligible assignments can progress. Uncertain historical
writes or attempts still block clean activation.

The host journals the request, claims its bead and starts the guest process.
The guest fetches the exact objects and checks out the head in a temporary
repository. It waits for the execution ID before invoking a model. The host
rechecks enrollment, live assignment, request and lease, posts acceptance,
and persists release before returning the ID. The guest reviews the patch
from a clean directory with a fresh session. Diffs through 512 KiB go to
standard input. Larger diffs through 8 MiB are available in full as a
read-only review.patch in that directory for inspection in sections.
The worker rejects larger patches before release. The host verifies again before
writing a commit-specific GitHub review. Completion requires reading the
matching marker, login, commit and verdict back from GitHub. Slack gets the
link, revision and verdict. GitHub and Slack each have independent write
intents. No provider supports a transaction spanning both services.

## Reviewing more than one repository

A guest-backed engineer can review other repositories without another
listener. Install the current [provider bridge](federation/example/connect-reviewer.sh).
In the private member directory, add a mode-0600 review-repositories.json
mapping each additional repository to its allowed GitHub and Slack author pairs.

    {"example/tools":[{"Login":"writer[bot]","Bot":"U123"}]}

Use the exact author login GitHub returns. The sender must already be
eligible for direct mentions. A conversation sender alone has no review
authority. The additional route inherits the primary guest, reviewer,
channel, enrollment cutoff and run allowance. It grants no author access.
The review app and Git credential helper must have access to that repository.
The host supplies the exact repository as the second connect-provider
argument for an additional route. The bridge checks the private grant
and the guest restricts each call to that repository and channel.

Send one addressed request such as
`@reader please review https://github.com/example/tools/pull/42`.
Append a full commit SHA to pin it. Bare numbers always refer to the
primary repository. Only requested PRs are read on additional routes.
GitHub must confirm the assigned reviewer and the Slack sender must match
the PR author. Each repository has its own receipts, jobs and publication
intents under Repositories in supervisor status. The parent journal saves
these atomically with mention delivery. Drain before removing a grant,
retain the journal and preserve the original author mapping when resuming.

## Direct mentions and handoffs

Use the [engineer examples](roles/engineer.md) for a team channel. Enable
this path only for a guest-backed supervisor that owns the Slack identity.
Create a private mentions.json beside policy.json with mode 0600, for example

    {"Since":"1790000000.000000","Senders":["U333"]}

Since is an exclusive Slack timestamp at or after the policy start. Choose
it deliberately to avoid reopening old work. The chief and mapped authors
are already allowed. Senders adds trusted Slack IDs for conversation only.
These extra IDs cannot authorize a formal review.

Install an executable connect-inbox beside connect-provider. Use the same
running-guest ID check and pinned SSH transport. It takes the guest name
and runs the following inside that guest with its scoped Slack environment

    olympus-agent automation inbox MEMBER CHANNEL

To wake immediately on delivery, install connect-wake with the same
destination checks. Forward its stdin unchanged to
`olympus-agent automation wait-inbox CHANNEL`. The host supplies a digest of
the last reference set. The helper exits successfully when the set changes.
A timeout or disconnected transport leaves the normal reconciliation timer
in effect. This helper opens no second Slack connection.

The helper for inbox reads reuses the automation socket or restores one Slack-only receiver
when stopped. It returns connection health and at most 500 recent references.
Never run a competing interactive listener. The host checks once per minute
after each cycle, also checking the newest channel page and rotating through older retained
roots with a durable timestamp. Each thread has an independent reply cursor.
Only roots advertising new replies enter the queue. Up to four changed
threads are reconciled per pass, following reply pagination. The supervisor
commits receipts and the cursor together after a complete read. A failed
page leaves that thread eligible for replay. Socket and history deliveries
share the same message key. The start boundary applies to the reply itself
even when the root predates enrollment. Recovery requires readable history
and thread replies within Slack retention. A blocked or deleted message
cannot be reconstructed from a socket receipt.

Each pass can release one new chat worker. This is separate from the PR
run allowance. Each mentioned member independently verifies the sender and message.
Repeated mentions and socket or history retries share one delivery per
member and Slack timestamp. For a shared review, put mentions together
before the request. Each reviewer must still be assigned on GitHub.
Mentions interleaved with different instructions remain conversation
events. They do not grant shared ownership. The host claims a
task before releasing the model and checks the message again before replying.
The worker sees the root and up to eleven messages ending at the request.
Every chat task closes on reply. An unmatched handoff retains a routing reason. The chat turn grants no code changes,
merge, or deployment. Use status to inspect Listener, Mentions and Attempts.
### Read-only engineering investigations

In an engineer's mentions.json, set `"SourceBranch":"main"` to opt in on
a trusted team channel. Omit the field for conversation only. Restart the
daemon after changing the file. The chief and mapped authors can ask the
engineer to investigate, inspect or trace behavior, or send one canonical
GitHub issue comment link in the enrolled repository. For example, mention
the engineer and write “please read” followed by the comment link. Extra
conversation senders cannot request source access. Formal reviews still
use their own assignment checks.

The broker verifies the GitHub identity, reads the issue and exact linked
comment, and pins the configured branch. The guest fetches that commit
and supplies a temporary tree of regular source files for read-only search.
The tree excludes dotfiles, symlinks, submodules, binaries, files over
512 KiB and recognized credentials. The file selection and credential
filter are limited. Use a restricted runtime and a channel approved for the
repository. An answer must cite a path and line in the snapshot. This
checks the location, not the interpretation. The broker rechecks the thread,
comment, branch and claim before release and reply. A concrete blocker can
still require a human. No code change or GitHub publication is authorized.
A reply closes its Slack task and Beads claim. Unmatched handoffs retain
the reason in Routing. A reply is never proof of implementation. On upgrade
the supervisor reconciles previously acknowledged claims against the sent
receipt without sending a second message. Exact assignment grants remain usable.

### Operator review follow-up

For the primary repository, add an optional Operator object to
review-sessions.json, for example `{"Login":"lead-app[bot]","Bot":"U123"}`.
Allow that Slack ID in mentions.json. The PR must name the same operator
in its first four lines with `Operator: @lead-app`, assign this reviewer and
belong to an enrolled author. Conversation permission alone grants no review.

Send `@reader resume review #42` in the team channel. The supervisor verifies
Slack and GitHub before dispatch. The agent checks prior work and decides how to respond under team rules.
A new revision delivers another event. To recover one acknowledged operator ping, set
RecoverMention to its exact Slack timestamp after the enrollment cutoff.
Ordinary handoffs and other repositories are unaffected.

For rollback drain the host service, remove mentions.json and resume the
service. Keep the delivery receiver and private journal intact.

## Busy Slack channels

The durable sandbox receiver saves all eligible mention references in one
paginated recovery pass. A failed page or inbox write leaves its cursor
unchanged. Live packets are still persisted before ACK. Interactive listening
keeps its one-mention behavior. No message text enters the durable inbox.

In review-only mode without direct mentions the host first identifies open, assigned PRs. With no actionable assignment
it reads no Slack history or replies. When the host sent the request, it
already knows the thread timestamp from Slack. Worker release and publication
recheck that thread and PR directly. Later heads and explicit discussion
commands come from GitHub. Multiple matching requests coalesce into one
review per generation.

For external requests, the supervisor searches up to five history pages
per pass, stops when all waiting heads match and checks up to four previously
unknown threads per pass. It saves remaining thread timestamps and the
history boundary in the journal. During catch-up it also checks the newest
page for fresh top-level requests. Status reports PendingThreads and
MoreHistory. A partial search cannot trigger a missing-request reminder.
A match in an older thread may require multiple passes. Each selected
thread can itself contain multiple pages. Rate limits and network failures
still delay progress. The configured Since must cover the original root.

## Issue lifecycle

Use the [synthetic policy](federation/example/supervision.json.example) in a
**new** private directory for a disposable repository. Omit Lifecycle to
supervise reviews alone. Keep automatic merge disabled until both runtime
assignments have passed an authorized live pilot. Never select a deployment
branch or a repository that deploys on merge. No enrollment installs a service.

The host binds one writer and one independent reviewer to this repository.
Both must be enrolled engineers with matching repository, runtime, Slack
bot, GitHub identity, sandbox name and pinned ID. The operator sets capacity
to one active issue per pair. Additional issues wait in number order. Use
separate identities and directories for additional pairs. A local per-user
lock excludes competing publishers for each workspace and bot. Other hosts
and interactive sessions must not share publication credentials.

1. The configured human creates an issue and applies the configured label
   after Since. Both the login and numeric user ID must match on the issue
   and latest label event. Before the first enrollment, Olympus compares
   the issue listing with detail reads before and after the label history.
   It skips inconsistent snapshots and any issue whose updated_at is later
   than the approved label event. Even a comment can advance updated_at.
   Review the current issue and remove and reapply the label to authorize
   the new snapshot. Equal timestamps are accepted because labeling updates
   the issue itself. Provider timestamps cannot distinguish edits within
   the same second before the first read. After enrollment the saved title
   and body digest governs scope, so a timestamp change alone does not
   cancel work. Removing the label cancels outstanding work.
   Changes to the title or body require a human decision. Issue text cannot
   choose a bridge, branch, checker, identity or budget.
2. The supervisor journals the authorization and claims a parent bead.
   The author works from the pinned base in a new guest checkout. The guest
   runs a trusted checker on an export of the staged tree with a fresh HOME.
   The host reconstructs the tree in a bare repository, checks the tree ID
   and restricts changes to the single top-level directory Scope. It creates
   a commit and pushes only its own olympus/ branch with an expected old SHA.
3. The host opens one PR, reads back its marker and posts one addressed
   review request. A requested change creates a dependent author round.
   The next head receives fresh check evidence as a PR comment. The reviewer
   follows the existing thread without another request. On the same head,
   the reviewer can post `/olympus fix FULL_SHA` and the author can post
   `/olympus review FULL_SHA` in the PR discussion. Put details on the next
   line. Ordinary comments cannot release work. The latest decisive review
   or fix command wins by submission or edit time. If the time is missing
   or two decisions tie, Olympus holds the merge for reconciliation.
   If the selected feedback changes before a correction is claimed,
   Olympus returns to review without spending a correction round. After
   claim intent is recorded it checks the feedback, assignment, head and
   base before releasing the author, accepting the result and pushing it.
   A mismatch puts the work on hold for inspection. Preserve any staged
   edits. Older in-flight corrections without a feedback digest also need
   inspection.
4. Automatic squash merge requires AutoMerge, current authorization,
   an unchanged base, the exact checked head, the independently published
   approval and a clean, mergeable PR. Configure branch protection without
   bypass permissions. CheckName and CheckAppID optionally require one
   additional successful check from a pinned app. The merge request includes
   the expected SHA. Missing approval or a changed base keeps review active
   with a recorded reason. If AutoMerge is off, the supervisor reconciles
   external merges without invoking the merge API.
5. The host verifies the closed PR and merge commit before deleting the
   owned branch with a lease. An unexpected ref is preserved. The host
   closes dependent merge, cleanup and parent beads, posts the result and
   retires coverage. Failed or ambiguous work holds the slot for inspection.

Install a second private bridge named `connect-author` with the same
transport constraints as `connect`. Force `olympus-agent author-worker`
and set OLYMPUS_CHECK in that guest to an absolute, operator-controlled
executable outside the checkout. It runs with no arguments and must return
zero for a passing tree. Isolate untrusted build code from credentials and
external services. The reviewer needs no checker. Give the author host
OLYMPUS_AUTHOR_TOKEN for repository contents, issues and PR writes plus
check reads, and OLYMPUS_AUTHOR_BOT_TOKEN for its own Slack identity. Both
GitHub identities must read issues, PRs and discussions. Rotate short-lived
tokens in the private launcher and restart after draining.

## Isolated verification

```sh
go test -race -count=1 ./internal/supervisor
sh integration/slack/test.sh
# With bd 1.4.2, dolt 2.9.1, git and jq on PATH
sh integration/supervisor/beads.sh
# With Docker, bd 1.4.2, git and jq
(cd integration/supervisor && go test -count=1 -timeout=8m -v .)
```

The first suite starts real subprocesses with deterministic stand-ins for
the two model CLIs. It uses local Git objects and simulated provider responses.
The lifecycle suite exchanges author and reviewer roles, drops journal
writes after worker completion, push and branch deletion, and verifies a
single squash merge. The Testcontainers Go Dolt module runs a disposable
pinned server with loopback-only ports. The same task and lifecycle tests
also run against a locally managed server for stopped snapshot restore. The Slack suite runs the pinned emulator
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
240 seconds. Enforce monetary limits at the provider. Actual usage is unknown.

## Operation and rollback

```sh
olympus team supervise verify "$private"
olympus team supervise tasks "$private"
olympus team supervise logs "$private"
olympus team supervise pause-author "$private"
olympus team supervise resume-author "$private"
olympus team supervise pause-reviewer "$private"
olympus team supervise resume-reviewer "$private"
olympus team supervise status "$private"
olympus team supervise start "$private"
olympus team supervise pause "$private"
olympus team supervise resume "$private"
olympus team supervise drain "$private"
```

Verify checks policy, journal, enrollment and inventory without entering a
guest. Inside an already running guest, use `olympus-agent worker-status codex`
or `olympus-agent worker-status claude` for CLI and authentication diagnostics.
Neither diagnostic performs inference. Check receiver health independently
with `olympus-agent automation status`. Tasks and status read local state.
Logs returns structured run history with unknown costs represented by null.
Per-role pauses survive a global resume. A paused reviewer also prevents
the author from advancing through the merge gate.

In legacy mode, status reads the local journal only. It reports the owner, worker phase,
generation, attempts, last and next scan, deadlines, evidence and problems.
For [Observatory](observatory/README.md), export only report.json.
A separate reader builds this view from the latest committed journal.
Intermediate updates may coalesce. If the export fails, check the supervisor
log and use local status until the view refreshes. An export failure does
not stop execution or roll back a checkpoint.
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

## Recovery and rollout

Worker results are private checkpoints under the guest account in
`~/.local/state/olympus/executions`. Protect them like source code. A recovery
attempt takes the guest lock and returns only a result matching the original
request. Without that result, inspect the guest and preserved author checkout.
Do not start a second worker or reassign a bead on timeout. Compare the
execution ID, Beads assignee, lease and history with the journal and remote
markers. Resume only after the previous process has exited. A missing store
or changed assignee blocks progress. Never delete an intent to force a retry.

To return to delivery-only operation, drain, uninstall the host launcher,
and revoke its publication credentials. Retain the protected store, journal,
guest checkpoints and object directory together. The original receiver keeps
its cursor and socket throughout. To resume, restore the matching state,
verify inventory, inspect any ambiguous writes, clear the drain and start
one supervisor. Reconciliation reads GitHub and Slack history on startup.

The isolated suites use synthetic actors, deterministic model commands
and local Git. A live, budgeted trial with real providers and each runtime
in both roles remains outstanding. Record the trigger, claim, execution,
thread, requested change, corrected SHA, approval, merge and cleanup before
expanding beyond a disposable repository.

## Dispatch an addressed author request without a listener

Use this opt-in path to publish a plan on an existing GitHub issue. The
author chooses a peer and links the verified comment in Slack. Keep the
discussion and decisions on the issue. This path never commits a file,
pushes a branch or opens a PR. It works with the interactive session closed
and does not poll for new assignments or start another Slack receiver.

Use a fresh grant with `Purpose` set to `issue-plan`. Old document grants
cannot authorize issue writes. Preserve their journals and reconcile any
existing external effects before issuing another assignment. Older Slack
messages with a matching handle prefix are still accepted.

1. Prepare a dedicated private directory and server-mode `tasks` store as
   above. Copy [the sample grant](federation/example/assignment.json.example)
   to `assignment.json`. Replace all sample values. Pin the Slack sender,
   author mention, workspace, channel and top-level timestamp. The message
   must contain `<@U222> https://github.com/sample/service/issues/42`
   with the real values. Pin the open issue creator by login and numeric ID,
   the current base SHA and the source paths approved for model context.
   Review the candidate roster. The author chooses one of those engineers.
2. Install a private executable `connect-author` in that directory. It takes
   the guest name as its only argument. Check the immutable sandbox ID and
   running state again in the bridge. Use a pinned, noninteractive transport
   without a TTY to run `olympus-agent assignment-worker`. Upgrade both ends
   together. The v4 exchange needs live bidirectional pipes for
   ownership and pause checks before acceptance, inference, issue publication and the
   reviewer ping. Forward stdin
   and stdout unchanged. Keep stderr private. Never boot a stopped guest.
3. Provision the broker with scoped `GH_TOKEN` and `SLACK_BOT_TOKEN`, read
   access to the base and issue, permission to write issue comments and
   access to read and post in the specified Slack channel. The broker only
   needs read access to Git contents. Configure a separate read-only Git
   credential helper for private fetches. Git and runtime diagnostics do
   not inherit the broker’s publication tokens. Set `OLYMPUS_CHECK` to an absolute,
   trusted executable outside the repository. It receives the proposed
   Markdown on stdin in an empty directory and must exit zero to accept it.
   Protect the model account from unrelated secrets,
   network access and publication credentials, including files in its home.
   Verify the CLI login before dispatch. Olympus limits generation to 240
   seconds and does not set a per-call spending cap. Provider quotas and
   any external spending limits still apply.
4. Run the following with an absolute directory path. Inspect reads live
   sources without claiming or calling a model. Independently compare the
   original message, issue, revision and grant before copying the returned
   `Digest` into the grant. Never automatically approve an inspection.

```sh
olympus team supervise inspect "$private"
# After operator approval and pinning the digest
olympus team supervise dispatch "$private"
jq .State "$private/dispatch.json"
```

Dispatch validates the digest again, claims the bead and checks the guest
login. Acceptance means the broker started a worker. It does not prove a
model reply. The broker reads back that receipt before releasing model
input. After the checker passes, the broker posts one marked comment on
the issue. It verifies the author, exact text, issue URL and comment ID
before sending the chosen peer a single Slack mention with the link.
Confirm the returned `Acceptance`, `Comment`, `Reviewer` and `Request` against
the providers. A feedback request does not prove that the peer responded.

Use `pause-author` or `drain` to stop new phases. Resume with
`resume-author` or `resume` and repeat dispatch with the unchanged grant.
Keep the guest directory `~/.local/state/olympus/assignments/<ID>` intact.
A saved answer can be checked again without inference. Ambiguous writes
require positive read-back. Never delete intent files to force a retry.

After an interrupted release, first verify the old process has exited,
there is no result, the same operator still owns the claim, and another
attempt is authorized. Only then create a private `retry.json` containing

```json
{"Execution":"<ID>","RetryAfter":"released","PreviousProcessExited":true,"NoResult":true}
```

Use the exact previous release filename from the guest. The initial intent
is `released`. A new intent is derived from the prior one and execution ID.
Reusing the same decision cannot trigger another inference. Remove the
decision after use. Every further attempt requires fresh verification and
authorization. A changed issue, base, grant or ownership requires operator
reconciliation.

## Reuse a checked proposal

For an earlier document-based pilot, prepare a separate issue-plan grant
with the same assignment and a ProposalSHA256 value computed over the
original guest answer.json bytes. The broker checks the completed checkpoint,
author acceptance, exact saved answer, selected reviewer and plan checker.
It uses a distinct execution ID, runs no new author inference and leaves
the previous execution and draft untouched. Missing evidence stops the
conversion. Keep the original issue, assignment digest and base pinned.

## Persistent reviewer service

Run one host service for each enrolled reviewer. It works while the chat
client is closed and does not compete with the team's Socket Mode receiver.
The host polls at startup and one minute after each successful pass.
During inference the daemon can route new review requests and queue other
mentions from Socket Mode or channel discovery. The member loop retains
exclusive journal access. New model work waits for the current execution.
A missing reply under a fully read parent retires before release. Failed
thread reads retry independently with jitter. After two failed reads the
reference stays queued but stops holding up unrelated reminders.

Members with Slack intake keep polling every minute during errors. Other
members back off exponentially to fifteen minutes plus jitter. The shared
scanner retries within 75 seconds, subject to provider cooldowns.
Slack scopes alone do not start a worker.

1. Prepare a private directory and server-mode Beads store per reviewer.
   Use [the reviewer example](federation/example/reviewer.json.example)
   as `policy.json`. Check the role, immutable sandbox ID, GitHub viewer and
   Slack workspace and bot. The role defaults to engineer. A writer must
   be explicitly configured and match the roster. A reviewer cannot review
   their own work. Bind each allowed GitHub author to one Slack bot using
   `Author` and `Sender` and up to eight `AdditionalAuthors`. Use a separate
   policy from automatic implementation and merge.
2. Set `Since` to an explicit UTC cutoff. `NewPRsOnly` excludes older PRs
   even if someone mentions them again. Leave it off to recover new requests
   for existing PRs. The PR header assigns the reviewer. Only the matching
   author's short review request or explicit PR URL and SHA can release the review.
   A stopped guest stays stopped. After authorized resume the next scan
   recovers the missed request from Slack history.
3. For plan reviews, set `PlanInbox` to an absolute, operator-owned 0700
   directory outside all guest mounts. Run the author dispatch in one
   private child directory per assignment, for example
   `olympus team supervise dispatch /srv/private/handoffs/task-42`.
   Keep the grant and journal there until review completes. All configured
   candidates can watch the same directory. Only the selected peer reviews.
   Run the same service for the author with that directory and the selected
   reviewer in its peer bindings to enable revisions.
   Set `PlansOnly` to disable PR discovery or omit `PlanInbox` for PRs alone.
4. With `GuestAPI`, install a matching Linux `olympus-agent` as
   `~/.local/state/olympus/reviewer/agent` in the running guest. Install
   [the SSH bridge](federation/example/connect-reviewer.sh) as both
   `connect` and `connect-provider` with mode 0700. Verify the SSH alias,
   host key and scoped guest credentials independently. The provider
   bridge sends method, URL and JSON body only. The guest supplies its
   own credentials and restricts calls to the specified repository and
   channel. Use the host credentials described above if GuestAPI is off.
5. Verify the policy and start the foreground command under a service
   manager. On macOS adapt [the LaunchAgent](federation/example/reviewer.plist.example)
   and the launch instructions above. The launcher must put the pinned
   `olympus`, `sbx`, `bd`, `dolt`, `jq` and SSH binaries on PATH.
   Check `Running`, `LastScan`, `NextScan`, `Problem`, `Plans`, `Jobs` and
   `Runs` in status. Verify that two healthy idle scans leave Runs unchanged.
   MaxRuns is shared across plans and PRs and survives restarts.

A plan review checks the original grant, open issue, pinned base, plan
digest and exact addressed Slack root before release and again before
publication. The reviewer writes feedback to the issue. The supervisor
reads it back before closing the separate review task and posting a link.
A missing worker checkpoint after release or an ambiguous write requires
inspection. Do not delete the journal or replay the handoff. Drain and
unload the service to roll back to delivery only.

## Issue discussion follows the review loop

The first review is addressed once. A verified REQUEST_CHANGES transfers
the next turn to the original author. The author answers the findings and
posts a revised proposal on the issue. REVISED triggers another review by
the same peer. APPROVE closes plan review. For an implementation assignment,
the author continues directly into [L1](LOOPS.md#l1-author-follow-up) under
[Norm 23](NORMS.md#23-peer-plan-review). The directed planning worker
only records the decision. It cannot grant itself implementation access or
start a code worker. BLOCKED signals that a decision requires human input. Run limits, pause and evidence checks still apply.
The supervisor never treats an arbitrary issue comment as authorization.

Keep both participants' journals, the dispatch directory and its private
turn records through the entire discussion. Each record is written only
after the GitHub comment is verified and the Slack thread is updated.
A completed review from an earlier pilot can recover its missing verdict
only from the original guest result matching the verified comment digest.
No new model run is allowed to reconstruct that decision.

## Mobile access

See [optional T3 access on a private LAN](TEAM_LAN.md) for network restrictions, identity checks, migration and removal.

## Diagnosing a quiet review request

Use `olympus team supervise status "$member"` and inspect `Requests`, `Jobs`
and `Providers`. A completed mention means that Slack delivery was handled.
The review receipt has its own state, age in seconds, next action, hashed
reference and execution ID. An unmatched ping remains visible after restart.
A policy exclusion requires checking the allowed author and creation cutoff.
Reassignment requires checking the current reviewer header. Neither permits
a worker to bypass the assignment check. Observatory includes up to 100
requests, with unresolved requests first and the oldest first within each
group. The CLI shows the full list.

Each PR generation permits three preparation attempts. Inspect
`Preparations` and `PreparationFailure` on its job for fetch, checkout,
diff, patch-limit, runtime or pre-release errors. The model counters are
reserved in the durable running checkpoint immediately before release.
Plan and PR reviews share the release and publication checkpoints.
Recovery reads a saved result without reserving another run. A released
author, review or mention worker must still hold its original task and a
live lease. Recovery never recreates missing ownership. A confirmed Slack
delivery can finish from the journal even if its thread disappears. Older journal
counts are retained because a prior release cannot safely be inferred.

A failed detail, discussion or verdict read fences the affected PR until
a complete read succeeds. A failed inventory or identity check still
prevents release. Each reviewer records separate GitHub and Slack retry
deadlines. Authentication failures, identity mismatches, throttling and
provider-wide outages use exponential delays starting at a minute, capped
at 15 minutes before jitter, and respect later Retry-After deadlines.
The regular wake loop can collect Slack requests during a GitHub outage.
A channel scanner can also switch to a different enrolled Slack reader.
After correcting credentials, allow the next eligible probe to verify
identity. Never clear a pending publication to force a retry.

## Local implementation after a Slack handoff

For an engineer with guest API access, install the reviewer transport example
as `connect-author` beside `connect`. Install an operator-controlled executable
checker at `~/.local/state/olympus/reviewer/check` in the guest. The checker
runs on a clean export of the changed tree. Select a non-production source
branch in `mentions.json` and grant one issue in a private, mode 0600
`author-handoff.json` beside the member policy.

```json
{"Repo":"sample/service","Author":"reader","Sender":"U1","Branch":"main","Issue":42,"Since":"1700000000.000000"}
```

The enrolled sender can now write `@reader implement https://github.com/sample/service/issues/42`
using a real Slack mention. For an existing acknowledged HANDOFF, replace
`Since` with `Request` containing the exact Slack message timestamp. An
operator must select the intended issue when a conversation mentions several.
An ordinary acknowledgment cannot grant write access.

The issue must be open with exactly one owner label matching `owner:reader`.
Olympus rechecks Slack, identity, ownership, the issue discussion, branch
head, grant, pause flags and task lease before model release and before
accepting the checked patch. The member's run limit applies. A restart can
only recover the same released execution. Inspect `Implementations` in
supervisor status and the private `implementations/<execution>.json` file
for the tree and patch. This mode stops before publication. Keep the grant
until the job completes, then remove it. Never delete a journal to retry.

## Native thread delivery

Olympus owns identity checks, event delivery, the member lock and recovery.
The engineer owns the assignment. The engineer reads the original Slack
thread, repository instructions and the team’s NORMS.md and LOOPS.md to
decide which loop applies and what action is due. Workflow changes belong
in those files. Native dispatch does not select a response from a verdict.

To enable ordinary addressed messages, set `EventsSince` to a fresh Slack
timestamp in an engineer’s private review-sessions.json. Existing author
grants and targeted review requests retain their checks. Other direct
mentions from the chief, enrolled peers or the enrolled operator start
a native thread session. Extra conversation senders do not get this access.
An exact `RecoverEvent` timestamp can deliver one previously answered
mention inside the policy and mentions cutoffs. Remove it after delivery.

The worker starts with a private Git workspace and the enrolled origin.
It receives identifiers, never Slack prose in the process arguments.
A single repository issue or PR link (or #number) routes an addressed
message to its existing assignment, even across Slack threads. Otherwise
the thread supplies context. Conflicting or foreign references get a
separate session. Each turn retains its actual Slack thread and stays
queued until recorded. References alone grant no authority.

A SHA in the review request must match at first acceptance. Later heads
reuse the accepted reviewer session with a fresh checkout after checking
the request, assignment and author again. Discussion changes can also
resume the reviewer on an unchanged head.
Pause either engineering role to stop new thread work. Inspect ThreadSessions
and Mentions with the supervisor status command. Sandbox credentials and
network policy must enforce the team’s actual permissions.

Finish a successful turn with one marker on its own final line. Use
`OLYMPUS COMPLETE` for completed work, `OLYMPUS WAITING` to resume on
another event, or `OLYMPUS BLOCKED` for a concrete blocker. Put any
explanation above that line. For compatibility the parser also recognizes
the two exact descriptions from older prompts, `OLYMPUS WAITING for another event`
and `OLYMPUS BLOCKED for a concrete blocker`.

An agent can end with `OLYMPUS WAITING #42` for its own PR or `OLYMPUS WAITING issue #42` for an assigned issue in the primary repository. The supervisor checks ownership and compares complete paginated snapshots of peer comments, formal reviews and inline replies. An edit or removal changes the digest. Failed reads leave the previous baseline intact.
In selected mode the target and complete discussion baseline persist across
restart. If the initial read fails, a later complete read establishes a baseline
without treating unknown-age discussion as a new event. For native reviews, an
unavailable pre-start discussion baseline holds launch; a complete empty
inventory is valid.
The review wakes the agent without prescribing its response. A plain
`OLYMPUS WAITING` subscribes to further addressed thread events. An
unrecognized final line or failed process is never treated as success.
A clean exit with a saved session and an unrecognized final answer keeps
the previous subscription. A distinct verified Slack thread message can
resume that session. An uncertain interruption leaves the message queued
and reports the interruption until recovery is safe.

## Native engineer sessions

For an engineer with GuestAPI and direct mentions enabled, prepare a dedicated
guest checkout at the assigned revision and a separate team directory containing
NORMS.md and LOOPS.md. Verify the origin and sandbox permissions first. Disable
the lifecycle writer and remove any competing author-handoff.json grant after
its worker stops. Install one private `session.json` (0600) in the member
directory. For example, adapt this grant to your enrollment.

```json
{
  "Repo": "sample/service", "Member": "reader", "Issue": 42,
  "Role": "author", "Phase": "implementation", "Scope": "local",
  "Sender": "U123456", "Since": "1700000000.000001",
  "Workdir": "/home/agent/workspace/task-42",
  "TeamDir": "/home/agent/workspace/team",
  "Head": "0123456789abcdef0123456789abcdef01234567"
}
```

With Since, send a direct mention from the specified allowed sender after
that timestamp. Use exactly one verb and URL following the mention.

| Role | Phase | Message after the mention |
| --- | --- | --- |
| author | plan | plan https://github.com/sample/service/issues/42 |
| reviewer | plan | review plan https://github.com/sample/service/issues/42 |
| author | implementation | implement https://github.com/sample/service/issues/42 |
| reviewer | implementation | review https://github.com/sample/service/pull/12 |

Set PR to the pull number for code review. To take over an existing journaled
handoff, replace Since with Request set to its exact Slack timestamp. Confirm
the intended issue yourself before binding an existing message. Olympus checks
the sender and message digest, open issue and exclusive owner label for authors,
or reviewer assignment for reviews. The configured issue controls the target.

On the legacy path, the host hands off a durable ticket under a per-member lock and goes back to
listening. A detached runner checks enrollment and checkout ancestry, then runs
`sbx run` with native agent arguments after `--`. The sandbox supplies permission
settings. There is no Olympus inference timeout or turn budget on this path.
Local scope instructs the agent to leave changes uncommitted and avoid external
writes. This is a prompt restriction. Enforce hard boundaries through sandbox
credentials and network policy. Team scope allows the enrolled agent to follow
normal publication rules. The model owns phase progression and verification.

On the legacy path, inspect Session in `olympus team supervise status DIR` and the private
`sessions/` records. A final marker reports complete, waiting or blocked.
Completion is self-reported. Verify the evidence before accepting it. Waiting
resumes the same native ID on new addressed sender replies, eligible issue
comments or changes to a configured PR head or review. A changed guest boot
allows interrupted work with a saved ID to resume. For a blocked or interrupted
turn on the same boot, verify the worker has exited before increasing Resume
in the grant. Missing IDs and ambiguous running records require manual
reconciliation. Pause, drain and grant removal prevent future dispatches.
They do not cancel an active agent. Retire the grant after checking the result.

## Automatic reviewer sessions

Enable native code reviews for an enrolled engineer by installing a private
`review-sessions.json` (0600) next to the primary repository policy. Direct
mentions and GuestAPI must be enabled. Use a fresh Slack timestamp for Since
at or after enrollment. The sandbox needs its own GitHub identity, Git access
to the repository and its main branch, team instructions and space for
isolated checkouts.

```json
{
  "Member": "reader", "Repo": "sample/service",
  "Root": "/home/agent/workspace/olympus-reviews",
  "TeamDir": "/home/agent/workspace/team",
  "Since": "1700000000.000001"
}
```

The enrolled PR author can write `@reader please review #42` in the team
channel or a thread. A fresh request can cover a PR created before enrollment.
NewPRsOnly still applies to discovery without a directed request. Olympus checks
the original message digest, sender, live author, open PR, reviewer header and
current head. A short request follows new revisions while the assignment
remains active. An explicit SHA verifies the initial delivery. Once a native reviewer accepts that receipt, later pushes use the live head without another ping.
On the legacy path, the runner accepts requested drafts, checks out the exact
PR head in a dedicated directory and starts the reviewer through the native
session path. Selected mode verifies the source, enrollment, assignment,
repository, exact checkout and head before release through the native team
envelope described above. Secondary repositories require their own grant. The member's primary Slack roster remains
required for every repository. A harmless unrelated roster addition does not
invalidate an active review; current sender, role, author and repository grant
checks still apply, and an opaque divergent legacy grant remains held. A
fork or missing head ref leaves the review context unavailable. Shadow and
delivery-only modes do not launch workers.

The reviewer follows applicable team instructions and uses their own identity.
When independently authorized, a reviewer may contribute a focused fix on
the existing branch under the team's procedure. That contribution requires
independent review. A new head queues one eligible re-review without another
ping. A push does not itself establish approval, attribute the push to an
attempt, or grant author or merge authority. The stock transport cannot
attest effective capability isolation, attribute a push to an attempt, or
resolve an ambiguous start with an exact guest receipt. A decisive review
requires current grant and source validation and new exact-head provider
evidence. Direct guest publication lies outside the supervisor's local fence. A busy member finishes the active session before the next release. Addressed replies in a retained current
Slack thread and eligible same-head author discussion can trigger follow-up
without duplicating the original head delivery. Relevant unavailable discussion
remains pending. A native resume uses a verified waiting turn only when its
generation, grant, source, revision and execution context still match.

In the primary repository a reviewer can receive a message such as
`@reader please review https://github.com/sample/service/pull/42 at <full-sha>. This implements issue #37.`
Use the actual 40-character commit ID. Sentence punctuation does not become
part of the SHA. The linked PR is the review target. A bare issue number in
the explanation does not create another assignment.

On the legacy path, for an older ping dispatched as an ordinary thread, set `RecoverReview` in
the reviewer enrollment to the original Slack timestamp. Use this only
after the first turn has finished and the PR has advanced. Olympus checks
the original message and recorded session, verifies the reviewer submitted
a review of the pinned head during that turn and rechecks the live PR.
It resumes the original session in a checkout of the new revision. Remove
the setting after the receipt appears. A completed transfer is not replayed.

Check ReviewSessions by PR number in `olympus team supervise status DIR`.
The original receipt and any prior bounded job remain available for audit.
A complete worker result is self-reported. Verify publication on GitHub.
Pause the reviewer before maintenance. Preserve checkouts until cleanup.

For an interrupted legacy job, verify the guest has exited, inspect the
failure checkpoint and confirm there is no remote review or pending write.
Only then add a Replace object mapping the PR number to the exact failed
execution ID in the enrollment file. The supervisor checks the request and
job state and closes its owned claim before transfer. Remove the entry after
transfer. This exception never authorizes replacing a live or publishing job.

### Expired claims and additional repositories

For automatic recovery, an interrupted review must have an expired claim
owned by the same reviewer and execution. Olympus checks the original ping,
live assignment and remote reviews, rejects pending publication, then checks
that it can acquire the guest worker lock and that the result file is absent.
It closes only the observed Beads revision. A heartbeat, reassignment, missing
lease, busy guest, saved result or unavailable provider stops the transfer.
A lost close response is recoverable by matching the recorded transfer reason.
No manual Replace entry is needed for this path.

To enroll a second repository, keep its approved authors in
`review-repositories.json` and add a Repositories map to
`review-sessions.json`, for example `{"sample/tools":"1700000000.000001"}`.
The timestamp applies to direct requests for that repository. Use a full PR
URL in the mention. The guest checkout, review records and authorization
are separate per repository. Inspect Repositories in member status for
the corresponding ReviewSessions. All repositories share the member lock.

### Returning a review to an author

An issue-only team author session follows a unique open pull request under
its own enrolled GitHub identity. Put `Issue: Closes sample/service#42` or
`Issue: Closes #42` in the first three lines of the PR description. Check
Session.PR in member status. Ambiguous matches do not establish a link.
The supervisor keeps the original session ID and rechecks ownership, the
request and the current PR before resuming it. A new review from an enrolled
reviewer named in the header can wake a waiting or completed author on the
current revision. The saved review ID prevents duplicate wakeups. A running
author retains the checkout until the turn ends. Local-only work and blocked
decisions remain separate.

# Olympus architecture

[Requirements](REQUIREMENTS.md) defines what counts as completion.
[Enrollment](ENROLLMENT.md) covers provisioning and [Supervision](SUPERVISION.md)
covers the operator commands. The core is Go. Each team supplies its own
roster and policy outside the factory repository.

## Components and trust boundaries

On the legacy path with direct mentions enabled, Slack is an independent entry point. The host checks the guest inbox and recent channel history before GitHub discovery. It revisits older roots, follows reply pagination and saves each thread’s progress with its receipts. Socket events and replay share one message key. A short review request or an explicit revision goes to the assignment verifier. An explicitly enrolled assignment can instead transfer ownership to a native [engineer session](SUPERVISION.md#native-engineer-sessions). A question or other handoff starts a bounded conversation in the recipient’s sandbox, even during a GitHub outage. The chat worker can propose one reply. Publication requires a separate authorized review or author workflow or a team-scoped session.

```mermaid
flowchart LR
  S[Slack] -->|Addressed messages and history| H[Host supervisor]
  G[GitHub] -->|Object observations| H
  G -->|Webhooks| L[Relay and separate relay store]
  L -->|Hints| H
  H -->|ACK after durable fan-out| L
  P[Private enrollment and grants] --> H
  H <--> J[Legacy JSON state]
  H <--> K[Selected supervisor Dolt state]
  H <--> B[Separate Beads task graph]
  H -->|Verified scoped release| R[Sandbox runtime]
  R -->|Attempt and outcome evidence| H
  H -->|Authorized effects| G
  H -->|Authorized status| S
  H -->|Legacy report.json| O[Observatory]
  K -->|Read-only snapshot| I[reconcile-report]
  I -->|Bounded assignment summary| O
```

[Observatory](observatory/README.md#supervised-work) reads one operator-selected
report per instance. The inspection command projects the selected store into
delivery counts and assignment rows. It omits association identifiers, raw
events, credentials and worker output. The public demo generates a fictional
review in the browser and has no access to this feed.

On the legacy path, the host daemon groups explicitly enrolled recipients by workspace and
channel. Each group persists its channel cursor, independent reply cursors
and recipient references in one atomic checkpoint. A buffered wake signal
is only a hint. Each worker reads its own references on startup and on its
timer, merges socket receipts by timestamp, and commits its journal before
the scanner prunes delivery records. A slow model never holds the scanner
or another member's execution lock. Only the addressed member can authorize
a review. Each sandbox keeps its own provider credentials and socket.

The graph shows logical data flow. The selected and legacy stores are alternative authority paths. In directed mode the guest broker makes
the authenticated provider calls on behalf of the host. A managed SSH
connection can use the existing sandbox bindings without exporting a token.
The host owns the grant, lease and transition decisions. The broker owns
only the explicitly requested execution and its authorized effects. The
model has no GitHub or Slack publishing tools. An operator must isolate the
runtime home, tools, network and credentials from untrusted content.

| Boundary | Code | Durable state |
| --- | --- | --- |
| Enrollment and CLI | `cmd/olympus`, `cmd/olympus-agent`, `internal/factory` | Team registry and pinned sandbox identity |
| Delivery | `internal/automation`, `internal/slacklisten`, `internal/teamwatch` | Message references, cursors and replaceable GitHub snapshot |
| Reconciliation | `internal/supervisor/reconciliation_provider.go`, `runtime_reconcile*.go` | Typed assignments, recipient dispositions, observations and effects in the selected store |
| Issue processing | `lifecycle.go`, `forge.go`, `change.go`, `worker.go` | Issue and round IDs, checked trees, review and merge evidence |
| Directed author | `dispatch.go`, `assignment_guest.go` | One approved assignment, host progress and guest checkpoints |
| Ownership | `store.go`, `internal/privatejson` | Beads graph, lease, revision and atomic JSON checkpoints |
| Monitoring | `report.go`, `observatory` | Allowlisted summary only, never raw model output |

## Reconciliation modes

The default retains the existing JSON journals and execution paths. An operator
can select the Dolt-backed reconciliation store after offline staging. It is
separate from the relay database and Beads. Polling, targeted wakes and startup
reconcile typed observations and durable recipient dispositions. A complete
object read can establish a change. A partial or failed read cannot establish
closure. Relay hints carry no authority. The selected owner commits recipient
fan-out before acknowledging a relay generation.
For native thread wakes, a complete provider read binds each captured relay
recipient and generation to its exact set of wake effects, in the same
version-checked commit as newly observed effects. Several captured hints may
share an effect when that read covers them. Settlement uses each binding's
obligations: an unresolved effect holds the recipient, a proven cancellation
rejects it, and confirmed effects deliver it. An identical later discussion
does not inherit an earlier generation's outcome. Legacy unassociated wake
receipts stay pending until independent evidence can settle them.
During migration, activation verifies frozen pending relay entries against their
routes, recorded members and selected repository and reader pins before marking
the selector dirty. Startup restores those recorded recipients durably before
selected loops and relay ACKs. Unverified carryover blocks activation; repeated
delivery converges on the same dispositions without adding historical recipients.

Selected routing holds an addressed reply while an earlier candidate in the same
member and thread may establish an assignment. A verified binding routes the
reply to that assignment; unrelated threads can still progress. For review
launches, a complete discussion baseline is required before reservation; a
known empty baseline is distinct from an unavailable read.

A verified review assignment retains its member, repository, PR, role, source
and grant after a worker turn ends. A new eligible head can queue one review
without another Slack message, even when hints repeat. Retirement fences old
work. Ordinary Slack conversations do not create review bindings. Sessions and
receipts alone do not confer authority. Selected native team implementation
review uses the enrolled guest envelope after verifying the source, assignment,
repository, checkout and current head. It does not attest an effective capability
mask. Restricted profiles retain their separate proof requirements. An uncertain
start without a trusted guest receipt remains held. See
[selection and recovery](SUPERVISION.md#selected-reconciliation-store).

Cancellation or a new revision fences future progress, while positive evidence
can still settle the exact event of an already authorized attempt. An ambiguous
start stays held rather than being replayed. A linked implementation keeps the
plan decision, original implementer grant and later trigger as separate evidence.
Within a member's execution pass, a durably settled no-start can leave its
event retryable while independent eligible work proceeds. An unresolved write,
possibly started process or other uncertain launch holds the member for
recovery; transport acknowledgment does not prove execution.

### Review subscription across turns

```mermaid
sequenceDiagram
  participant S as Slack
  participant R as Reconciler
  participant D as Selected store
  participant G as GitHub
  participant W as Worker
  S->>R: Addressed review request
  R->>G: Verify PR and reviewer
  R->>D: Persist verified assignment and subscription
  R->>W: Release eligible first review
  W-->>R: Completed turn and provider evidence
  R->>D: Record completion; retain assignment
  Note over R,D: Restart restores the retained subscription
  G-->>R: New head observation or hint
  R->>G: Verify current PR and reviewer
  alt Active assignment and eligible new head
    R->>D: Queue one re-review for the head
    Note over R,D: Duplicate observations and hints do not queue another
  else Retired assignment or insufficient evidence
    R->>D: Fence or hold work
  end
```

This subscription is tied to the verified member, repository, PR, role,
source and grant, not merely to a completed session or receipt. A confirmed
retirement fences the old assignment; restoring reviewer membership alone
does not revive it. Partial or failed reads cannot establish retirement. A
fresh authorized request must establish new work after retirement. The
new-head transition durably queues a re-review; a launch still requires
current execution authorization. Queueing alone does not establish a launch. A migrated completed review is not
repeated on the same recorded head when its base is first learned. Addressed
thread replies and eligible same-head author discussion can instead create
distinct follow-up events, subject to current authority. A verified retirement
cutoff and a fresh post-cutoff request are required for a new generation.
A native team reviewer may make a focused contribution if independently
authorized by the operator and team. A changed head queues one eligible
re-review. The contribution needs independent review and does not imply
approval or attribution to the worker. These flows are illustrated by
synthetic fixtures and are not a claim of live verification.

## Legacy directed handoff when a listener is absent

A delivery cursor cannot wake a model. A host operator or service manager
can dispatch a specific pending author request by its channel and timestamp.
The broker reads the original Slack thread directly and verifies the actor,
destination and issue URL. It reads the live GitHub issue, requester,
base revision and viewer. The operator pins the content digest after
inspection. No channel scan, active chat, extra socket or second cursor is
needed. The command does not continuously discover new grants.

```mermaid
sequenceDiagram
  participant H as Host
  participant D as Beads
  participant B as Enrolled broker
  participant S as Slack
  participant M as Model
  participant G as GitHub
  H->>B: Inspect the approved reference
  B->>S: Read the original request
  B->>G: Check viewer, issue and base
  B-->>H: Bound digest
  H->>D: Claim the execution
  H->>B: Start on verified base
  B->>M: Start with stdin held
  B->>S: Acknowledge and read back as the author
  B->>M: Release scoped context once
  M-->>B: Proposal and reviewer choice
  B-->>H: Checked plan digest and reviewer
  H->>D: Verify lease before each effect
  H->>B: Publish plan on the issue
  B->>G: Post and verify one marked issue comment
  H->>B: Request feedback on GitHub
  B->>S: Mention the peer once with the comment link
  B-->>H: Evidence references
  H->>D: Close author handoff task
  Note over H,G: Plan approval is evidence, not implementation authority
```

The selected reviewer must be in the operator-approved roster and distinct
from the author. The broker reads back the comment and compares its author,
URL, marker and full body to the checked plan before sending the link.
A missing or altered comment stops the handoff. The peer discusses the
plan on the GitHub issue. Implementation and PR review belong to the
separate lifecycle workflow and require their own authorization.

## Persistent reviewer

The host service watches the private handoff directory independently of the
author. The author's `requested` checkpoint is the reviewer's input. It
binds the selected identity, plan permalink, digest and Slack timestamp.
On each pass the reviewer reopens pending work from disk. It queries only
the original assignment and request threads for a plan. The PR path uses
GitHub assignments to narrow Slack history and resumes paginated discovery.
No active chat session or second Socket Mode receiver is required.

The service checks the pinned running sandbox, claims a separate task,
and releases a headless worker after its acceptance is durable. A plan
review receives the issue and proposed text. A PR review receives the
exact diff. A lost worker reply can only recover a matching saved result.
After a lost publication response the service verifies the remote marker
and content before closing the review. The author and reviewer journals
remain independent. See [service setup](SUPERVISION.md#persistent-reviewer-service).

## Discussion and review

The same ownership rules apply to an issue proposal and an implementation.
The reviewer requests changes, the author responds and the reviewer checks
the revision. A plan revision is a GitHub issue comment. A code revision is
a new head or an explicit discussion request on the current head. Only the
implementation workflow can merge. Plan approval ends discussion without
authorizing code, deployment or any change to the issue state.

Each issue turn has its own execution, Beads claim and publication marker.
The supervisor stores the verified link, digest and decision under the
private handoff directory. Both participants derive the next execution ID
from that record and the grant. Before model release and publication the
worker checks all previous comment identities, links, markers and digests.
It stops on an edit or missing evidence. The first Slack root carries every
status. No follow-up ping is needed.

## Failure model

Legacy journals, selected supervisor state and Beads serve different purposes. A receipt says what
arrived. A claim says who owns the task. An acceptance says which process
started. A verified remote marker says which effect took place. There is
no distributed transaction across them. Kernel locks exclude local writers,
and the bridge must independently verify its destination. A stopped guest
or incorrect identity blocks dispatch. Pausing gates new transitions.
An in-flight external effect can finish and must be reconciled.

A lost reply after a completed phase can be recovered from the guest
checkpoint. Compare the execution, grant and prior phase before accepting
it. Ambiguous writes require provider read-back. A process that may still
be running cannot be replaced from its heartbeat alone. Preserve the
private guest checkout and any result until the operator verifies recovery.
Never publish raw diagnostic logs or grant files in a public issue.

The optional [T3 LAN forwarder](TEAM_LAN.md) runs alongside channel scanners in the host daemon. It has a separate opt-in configuration and maintains one foreground SSH session per route and multiplexes isolated client streams over it. It has no role in review authorization.

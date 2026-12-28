# Olympus architecture

[Requirements](REQUIREMENTS.md) defines what counts as completion.
[Enrollment](ENROLLMENT.md) covers provisioning and [Supervision](SUPERVISION.md)
covers the operator commands. The core is Go. Each team supplies its own
roster and policy outside the factory repository.

## Components and trust boundaries

With direct mentions enabled, Slack is an independent entry point. The host checks the guest inbox and recent channel history before GitHub discovery. It revisits older roots, follows reply pagination and saves each thread’s progress with its receipts. Socket events and replay share one message key. A short review request or an explicit revision goes to the assignment verifier. An explicitly enrolled assignment can instead transfer ownership to a native [engineer session](SUPERVISION.md#native-engineer-sessions). A question or other handoff starts a bounded conversation in the recipient’s sandbox, even during a GitHub outage. The chat worker can propose one reply. Publication requires a separate authorized review or author workflow or a team-scoped session.

```mermaid
flowchart LR
  H -->|Verified assignment and durable ticket| D[Detached host runner]
  D -->|sbx run| N[Native agent in isolated checkout]
  N -->|Session ID and turn status| D
  S[Slack] -->|Socket Mode| R[Single guest receiver]
  R --> I[Private inbox and cursor]
  G[GitHub] -->|PR discovery| W[Team watcher]
  W --> I
  I -->|Addressed Slack references| H
  S -->|Paginated history| Q[Channel scanner]
  Q -->|Durable references by recipient| H[Per-engineer loop in host daemon]
  H -->|Verify selected thread| S
  G -->|Issue, PR and evidence| H
  T[Reviewed roster and operator grant] --> H
  H <--> J[Private journal]
  H <--> D[Beads and Dolt server]
  H -->|Pinned bridge| B[Guest broker]
  B -->|Bounded input| M[Headless model]
  M -->|Proposed result| B
  B --> C[Isolated checker]
  H -->|Sanitized report| O[Observatory]
  H -->|Verified effects| G
  H -->|Status| S
  B -->|Directed author mode only| G
  B -->|Directed author mode only| S
```

The host daemon groups explicitly enrolled recipients by workspace and
channel. Each group persists its channel cursor, independent reply cursors
and recipient references in one atomic checkpoint. A buffered wake signal
is only a hint. Each worker reads its own references on startup and on its
timer, merges socket receipts by timestamp, and commits its journal before
the scanner prunes delivery records. A slow model never holds the scanner
or another member's execution lock. Only the addressed member can authorize
a review. Each sandbox keeps its own provider credentials and socket.

The graph shows logical data flow. In directed mode the guest broker makes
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
| Reconciliation | `internal/supervisor/engine.go`, `routing.go`, `provider.go` | Receipts, thread references, jobs, deadlines and write intents |
| Issue processing | `lifecycle.go`, `forge.go`, `change.go`, `worker.go` | Issue and round IDs, checked trees, review and merge evidence |
| Directed author | `dispatch.go`, `assignment_guest.go` | One approved assignment, host progress and guest checkpoints |
| Ownership | `store.go`, `internal/privatejson` | Beads graph, lease, revision and atomic JSON checkpoints |
| Monitoring | `report.go`, `observatory` | Allowlisted summary only, never raw model output |

## When a listener is absent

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

The host journal and Beads serve different purposes. A receipt says what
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

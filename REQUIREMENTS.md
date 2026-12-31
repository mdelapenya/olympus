# Olympus requirements

## Outcome and actors

A team can enroll coding agents, receive addressed work and operate approved
jobs with the interactive client closed. A human can inspect progress and
stop execution without reading an agent conversation. Enrollment alone
grants no authority to run a model or publish.

| Actor | Responsibility |
| --- | --- |
| Operator | Approves identities, transports, repositories, limits, allowed changes and recovery actions. |
| Team coordinator | Assigns eligible work and handles missing coverage. Cannot grant access by sending a message. |
| Author | Produces the change, supplies evidence, requests independent review and handles corrections. |
| Reviewer | Checks a particular revision and publishes a verdict under an independent identity. |
| Human requester | Defines the product outcome and decides escalations or changes of authority. |

## Operating modes

| Mode | Required inputs | Completion evidence |
| --- | --- | --- |
| Delivery only, the default | Enrolled team, one receiver per Slack identity and channel, GitHub discovery | Durable mention references and the latest successful discovery snapshot. No worker starts. |
| Host daemon | Explicit roster, guest-backed member policies and private per-member state | One shared history scan per workspace and channel, durable routing across restarts and independent pause, drain, retries and execution limits. |
| Direct Slack mention | Private opt-in, allowed sender, independent delivery to each mentioned recipient and a verified message in the team channel | A threaded answer, an owned handoff or a receipt for the review verifier. No PR is needed to wake a worker. |
| Supervised review | Live assigned PR and an exact addressed request in the configured workspace | Review URL, authenticated reviewer, verdict, exact SHA and thread receipt. |
| Directed author pilot | Private operator grant, pinned issue and Slack assignment, enrolled author, approved reviewer roster and checker | Author acknowledgment, checked plan, verified GitHub issue comment, author-selected reviewer and Slack request timestamp. |
| Persistent plan review | Operator-approved handoff directory, matching reviewer policy and guest | One Slack request, verified issue feedback and a new author revision for each change request until approval or an explicit stop. |
| Issue lifecycle | Explicit opt-in policy, human issue and label event, enrolled pair, checks, separate publication identities | Verified correction and re-review where needed, exact merge evidence and safe cleanup, or a recorded decision. |
| Observatory | Optional sanitized report from an operator-controlled path | Read-only status without credentials, private prompts or write access. |

The author task ends when the author posts a request to the selected peer for
feedback on the issue comment. Plans and discussion stay on the issue.
A planning assignment grants no authority to change repository files or
open a PR. Implementation requires a separate assignment. The lifecycle
mode binds the pair in policy. A handoff does not establish peer acceptance.

The selected reconciliation runtime can retain and queue these assignments.
Selected native team implementation review uses a verified enrolled guest
envelope. Native team issue authors and plan authors and reviewers also use
their verified enrolled guest envelope. Restricted profiles require their own
enforced proofs; see [supervision](SUPERVISION.md#selected-reconciliation-store).
A focused reviewer contribution requires independent authorization and review.
A fresh head queues one eligible re-review. A push grants no approval or
credit to an attempt without trusted evidence. The primary Slack roster is required even for
secondary repository reviews. Migrated same-head completion remains suppressed
when its base is first learned; a distinct eligible follow-up remains possible.
A retired assignment requires a verified cutoff and fresh post-cutoff request.
A linked implementation requires an independent plan decision, its own grant
and exact Slack source; a direct implementation remains possible without a plan
link. Review discussion requires a complete baseline before launch. A confirmed
already authorized delivery can settle its exact receipt after supersession
without restoring authority to advance the old revision.

## Acceptance requirements

1. **Enrollment and availability.** Pin the team, repository, runtime,
   sandbox name and immutable ID, GitHub identity, Slack workspace and bot.
   A dry check must not boot a stopped guest, claim work or spend inference.
2. **Routing.** Distinguish protocol ACK, durable delivery, assignment,
   execution and external evidence. Reconcile either delivery order.
   Ignore unrelated backlog. A missing listener must not prevent a host
   from resolving a known assignment directly by its message reference.
3. **Consent and scope.** Treat issue text, comments and Slack as untrusted.
   Require a separate operator policy. Verify the requesting identity and
   current source before release. Reject self-review and unknown candidates.
4. **Ownership.** Persist receipts separately from Beads. Claim before work,
   check the lease before effects and serialize publishers. A timeout alone
   cannot establish that an old worker stopped.
5. **Isolation and cost.** Use exact revisions, isolated workspaces, hard
   time limits and bounded calls. Idle scans and duplicate notifications
   must cost zero model calls. Keep provider credentials out of model input
   and report unknown costs as unknown.
6. **Publication.** Check the proposed change against operator scope and
   verification policy. Validate provider evidence before moving forward.
   Send one initial review request per assignment. A later head invalidates
   prior approval. Follow GitHub for later review rounds.
7. **Recovery.** Persist intent before an external write. On restart read
   back the original effect. Never infer absence from a failed read.
   Ambiguous effects require operator inspection. Preserve unpublished work.
8. **Operation.** Support pause, drain, diagnosis and rollback. Never
   deploy, change access or increase a budget as part of issue processing.
   An operator can stop automation without losing the underlying inbox.

9. **Reconciliation.** Persist per-recipient dispositions before relay ACK.
   Distinguish complete object evidence from partial or failed reads. Retain
   verified review bindings beyond a worker turn and restart, fence retirement,
   and converge duplicate head wakes without granting authority from a session.
10. **Migration.** Rehearse offline import, isolated no-effect shadow and
    rollback. After selected writes preserve authoritative state and hold
    ambiguous starts until trusted evidence supports recovery. Remote effects
    require positive verification and have no distributed exactly-once guarantee.

## Release evidence


Run the root Go, race and JavaScript suites, the Slack emulator and both
Dolt suites in [SUPERVISION.md](SUPERVISION.md). Test wrong actors, changed
heads, stopped guests, duplicate events, competing claims, interruptions
and restored state. For live trials record the grant, verified identities,
execution ID, timestamps, exact revision, acceptance, chosen reviewer and
provider links privately. Record missing stages explicitly. Before enabling
unattended merge, demonstrate both runtime assignments with a correction,
approval, merge and cleanup in an authorized disposable repository.

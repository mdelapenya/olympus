# Operating loops

A loop coordinates work that may outlast a session. Give it a trigger, one
owner per scope, a wake mechanism, an iteration, durable state, an observable
exit, and an escalation deadline. Record team-specific schedules, channel
names, access, and runbooks in the [team extension](FEDERATION.md).

## Rules for every loop

1. **Read → act → record → rearm.** A wake starts an iteration. Inspect the
   authoritative state and take the next authorized action. Rearm before
   leaving an open loop. Recover and reconcile pending work after a restart.
2. **Use native notifications first.** Use bounded polling when a source
   needs reconciliation. Let a script detect changes without waking an agent
   on every empty pass. Treat timeout as idle time and rearm.
3. **Record durable progress.** Save the cursor or delivery ID, reviewed SHA,
   owner, next step, and evidence outside session memory. Acknowledge a
   delivery after all of its items have been handled and their effects verified.
4. **Recover from tool failures.** Reconcile an uncertain write before
   retrying it. Publish a blocker with a redacted error and the next owner
   when a failure needs intervention. Resume listening through a working path.
5. **Close explicitly.** Record the exit condition and final result. If
   someone else has the next move, request it in the original thread and
   name the owner. For role status, report each open item, its step, its
   next owner, and which wake sources are armed.

## Pull requests

The author runs L1 through L3. An assigned reviewer runs L2 through merge or
explicit closure. Keep the GitHub watch and feature-channel listener
independent. GitHub holds the review and repository state. The channel holds
the handoff. See [PR tooling](scripts/pr-watch.md) and [team norms](NORMS.md).

For teams using [Slack-first routing](NORMS.md#slack-first-teams), L4
also watches the team's coordination channel. GitHub discovery registers
ownership. The addressed request releases the first review. Teams without
this policy use their configured handoff route.

### L1. Author follow-up

| Piece | Definition |
| --- | --- |
| Trigger | The latest plan is approved for an implementation assignment (Norm 23), the author opens a draft, or an item arrives on an open PR. |
| First action after approval | The original author checks the latest issue decision and current base, resumes any existing branch and PR, implements the agreed change with tests, and pushes the first reviewable head within the assignment's permissions. Record the PR on the issue. Continue without waiting for another ping. A duplicate approval resumes the same work. |
| Owner | Assigned implementation author, including before the PR exists. |
| Wake | PR watch plus feature-channel listener (L4). |
| Iteration | Open the draft early and record the assignment. Send the initial request on the first reviewable head and verify acceptance. Fill in the verification checklist before marking it ready. Read each delivered review, discussion, comment, or edit. Fix the whole class of each finding on the same branch, or challenge it with evidence in its thread. Cite the fix SHA, rerun affected checks, and verify mergeability. Link the corrected head on the PR while coverage is confirmed, ACK the delivery when all items are handled, and rearm. Move to L3 when the gate is ready. |
| State | Issue, approved plan revision, author, branch, PR head, open findings, pending handoff, delivery ID and its ACK. Keep the channel ACK separate. |
| Exit | L3 completes or the PR closes with a recorded disposition. |
| Escalation | Start the deadline on each reviewable push. Check the exact-head verdict independently of watch receipts. Unless team policy overrides the defaults, remind the reviewer in the original thread after two business hours and escalate to the coordinator at 24 hours. Recover a known coverage failure immediately. |

### L2. Independent review

| Piece | Definition |
| --- | --- |
| Trigger | Verified initial request under team policy, then a new head or reply for the existing owner. |
| Owner | Each assigned reviewer, scoped to their own review. |
| Wake | Original handoff thread and PR watch. |
| Iteration | Verify the assigned session receives both routes and accept on the observed SHA. Check the PR header and verification record. Use an isolated checkout of the exact head. On a first review, cover the full change. On a subsequent review, cite the previously reviewed SHA and inspect the delta. Run checks proportional to the change. Recheck the head before posting one review with its SHA and verdict. Group findings into blocking issues, confirmations before merge, and non-blocking findings. Send the review link, SHA and status in the original thread. Follow through to author acknowledgement and rearm. |
| State | Reviewer identity, last reviewed SHA, open findings, and notice acknowledgement. |
| Exit | Record the final verdict and handoff. Keep coverage until the PR merges, closes, or another reviewer accepts ownership. |
| Escalation | Follow up when the author misses the handoff deadline. Ask the coordinator to recover a dormant session or agree whether to park a stalled PR. |

Every assigned review sets a verdict on its exact head, including on a draft.
Use `APPROVE` when the revision needs no blocking code change and
`REQUEST_CHANGES` when it does. Use comments for questions or a partial
review. Follow up on each finding in its thread. Reconcile a disputed review
on the PR using L7 if needed. A one-off review supplies evidence
on the requested head. Assign the reviewer explicitly if their approval is
part of the merge gate.

### L3. Merge and close

| Piece | Definition |
| --- | --- |
| Trigger | Required reviews and validation are complete. |
| Owner | PR author or explicitly assigned merger. |
| Wake | Last review handoff or a change to checks, approvals, or mergeability. |
| Iteration | Verify every listed reviewer approved the current head, checks cover that head, findings are handled, and merge authority is valid. Resolve conflicts first. Route a moved head through L2. Merge, verify the resulting revision and issue linkage, announce the result, stop completed watches, and apply cleanup under Norm 22. If the PR completes a tracking item, continue with L13. |
| State | Approved SHA, validation evidence, merge SHA, and cleanup record. |
| Exit | Merge and cleanup verified, or closure recorded. |
| Escalation | The coordinator follows up on a merge-ready PR after one business day. Report missing authority, access, or validation as a blocker. |

Use `sh scripts/pr-approvals.sh <owner/repo> <pr> <head-sha> <reviewer>...`
for the approval check. When hosted CI is unavailable, the team must authorize
the equivalent local gates. Record the commands, results, exact SHA, and any
remaining gates. An unresolved required check keeps the merge open.

## Coordination and team oversight

### L4. Channel listening

| Piece | Definition |
| --- | --- |
| Trigger | Join a feature or operations channel. |
| Owner | One receiving session per identity and channel scope. |
| Wake | Native channel events plus a bounded reconciliation read. For Slack, use the [mention listener](kits/slack-socket-mode/README.md) where supported. |
| Iteration | Read the channel card and the full relevant thread. Reconcile missed events, act or reply within authority, record the effect, ACK the handled message, and rearm. Preserve a separate work ACK and transport cursor. |
| State | Last handled message or per-message ACK, outstanding requests, and receiver ownership. |
| Exit | Explicit channel closure or an acknowledged transfer of ownership. Silence during an open feature leaves the loop armed. |
| Escalation | Record a blocked receiver, its scope, and how the backup receiver can recover it. Avoid overlapping receivers for that scope. |

### L5. Expected reply

| Piece | Definition |
| --- | --- |
| Trigger | Send a request that needs a reply. |
| Owner | Requester. |
| Wake | L4, or the next recorded deadline. |
| Iteration | Record the question, recipient, and due date. On each pass, check for acknowledgement and a substantive reply. Record the reply or agreed new date and reconcile the rest of the thread. |
| State | Original message, outstanding commitment, deadline, and reply. |
| Exit | Reply received, ownership explicitly transferred, or request withdrawn. |
| Escalation | Expect acknowledgement on the next pass and a reply or delivery date within two business hours. Remind in the original thread, then involve the coordinator after another two business hours. |

### L6. Team status and commitments

| Piece | Definition |
| --- | --- |
| Trigger | A delivery, blocker, decision, or due date changes. |
| Owner | Chief of staff or coordinator. |
| Wake | Active channels, PR watches, and due-date reminders. |
| Iteration | Update the status record with the owner, next action, date, and source. Review overdue L1, L2, and L5 items. Check the source when a commitment comes due, take the next action, and record its evidence before closing it. |
| State | Dated status record such as `STATUS.md`, with links and outstanding commitments. |
| Exit | Work closes or the status owner hands off the queue. |
| Escalation | Nudge the current owner first. Send only authority, risk, or access decisions to the operator. |

### L7. Vote on unresolved work

| Piece | Definition |
| --- | --- |
| Trigger | The feature team cannot agree on a decision within its authority. |
| Owner | Person who opens the vote. |
| Wake | Original decision thread or end of the voting window. |
| Iteration | Publish the question, eligible members, options, evidence, and deadline. Collect one reasoned vote per member. Publish the tally, decision and dissent. If several options split the vote, hold a runoff according to the team rule. |
| State | Eligible voters, tally, missing votes, and decision link. |
| Exit | An option receives the required majority or the vote is closed with a named escalation. |
| Escalation | Default to four business hours per round. If no option has a majority of eligible members, follow up through L6. Refer new authorizations to the operator. |

### L8. Issue and PR triage

| Piece | Definition |
| --- | --- |
| Trigger | A tracked issue or PR changes, a review is unassigned, or a team member becomes available. |
| Owner | Chief of staff or coordinator. |
| Wake | Repository events and a bounded team triage poll. |
| Iteration | Reconcile open items and watch receipts. Classify each as owned work, a review assignment, work ready to queue, or a decision needing authority. Assign authorized work with its scope and evidence. Audit missing, stale, failed and overdue watches independently of acceptance and the verdict deadline. Route the original request to the assigned owner and verify recovery. |
| State | Triage cursor, queue, assignments, last coverage receipt, and commitments. |
| Exit | Each item has a recorded disposition. The recurring loop stays active until handed over. |
| Escalation | Route access, scope, and product decisions to the authorized owner when the team cannot resolve them. |

### L9. Daily documentation audit

| Piece | Definition |
| --- | --- |
| Trigger | Daily, or after a policy or tool change. |
| Owner | Chief of staff or documentation steward. |
| Wake | Team scheduler. |
| Iteration | Check current docs against the tools, repository, decisions, and actual workflows. Find broken references, obsolete commands or gates, conflicting rules, and missing agent instructions. Update the canonical procedure or file a scoped issue with the owner. Preserve decisions and reusable lessons in their durable homes. |
| State | Audited revision, coverage, findings, and fixes or issue links. |
| Exit | Findings are corrected or assigned. The recurring loop remains armed. |
| Escalation | Report a blocker when required evidence or authority is unavailable. |

### L10. Team-wide instructions

| Piece | Definition |
| --- | --- |
| Trigger | An authorized announcement or scheduled check of the team announcements channel. |
| Owner | Each agent for their acknowledgement. The coordinator owns announcement publication. |
| Wake | Announcement event or periodic low-cost read. Keep this independent of feature-channel delivery. |
| Iteration | Verify the sender's authority and read the instruction in full. Apply authorized mechanical updates, surface decisions to the owning session, and ACK after handling. For a policy update, record the revision and refresh the loaded context. |
| State | Announcement ID, per-agent ACK, and policy revision when relevant. |
| Exit | Instruction handled or explicitly superseded. The recurring listener remains active. |
| Escalation | Remind missing receivers after two hours by default. After four hours, ask the coordinator or operator to recover a stopped session. |

### L11. Channel archive sweep

| Piece | Definition |
| --- | --- |
| Trigger | Daily. |
| Owner | Coordinator or authorized channel archivist. |
| Wake | Scheduled read-only sweep. |
| Iteration | List candidate feature channels and inspect their linked issues, PRs, and member closure records. Archive when the team's closure criteria are satisfied. Record the reason when retaining a channel. Keep incident, operations, and decision channels under their own closure rules. Preserve the archive for retrieval. |
| State | Candidate list and disposition with supporting links. |
| Exit | Each candidate is archived or has a recorded reason to stay open. |
| Escalation | Follow up on repeated candidates or missing access with the channel owner. |

### L12. Sandbox identity and access

| Piece | Definition |
| --- | --- |
| Trigger | Daily for active sandboxes and on authentication failure or identity mismatch. |
| Owner | Host operator for the probe, coordinator for follow-up. |
| Wake | Scheduled host check or incident report. |
| Iteration | From the sandbox's normal environment, verify the expected GitHub App and access to a private repo it should be able to read. Run `olympus agent verify <engineer> --team <team-checkout>` for Olympus-enrolled sandboxes. Check the scoped binding and network policy on failure. Pause GitHub writes until both checks pass again. |
| State | Per-sandbox check time, expected identity, permitted repository, and unresolved failures. |
| Exit | Verification succeeds or the sandbox is retired. |
| Escalation | Report the redacted failure to the host operator. Record an unreachable host as unchecked and schedule a retry. |

## Continuing and releasing work

### L13. Next item in a tracking issue

| Piece | Definition |
| --- | --- |
| Trigger | Assignment of a tracking issue or merge of its current item in L3. |
| Owner | Assigned engineer or owner of the previous item. |
| Wake | L3 completion or a newly satisfied dependency. |
| Iteration | Check off the completed item with its PR link. Read the ordered list and latest discussion. Take the first unchecked item whose dependencies are satisfied and whose owner is you or unassigned. Claim it with a comment, then follow the issue handoff in Norm 21. When two claims race, use the first recorded claim. |
| State | Tracking issue checklist, dependency links, owners, and claim comments. |
| Exit | No eligible work remains. Record completion or the dependencies and owners keeping the remaining items open. |
| Escalation | Route peer decisions through Norm 23 and operator approvals through Norm 4. |

### L14. Scheduled demo promotion

| Piece | Definition |
| --- | --- |
| Trigger | The configured demo deployment time or an explicit authorized request. |
| Owner | One authorized deployer per environment and run. |
| Wake | Team scheduler in the configured time zone. |
| Iteration | Acquire the environment lock before work. Pin the candidate revision and reconcile the previous verified release against the branch, immutable artifacts, and live state. Classify changed inputs per service and shared configuration. Record a skip if there is no deployable delta. Use hosted CI when available under the runbook. Use a host fallback only when authorized and after checking that no competing deployment can run. Promote immutable artifacts, verify deployed source, artifact identity and smoke checks, then record the release, rollback reference, and manifest pins. Publish one threaded trace and release the lock on exit. |
| State | Lock owner, prior verified release and digests, candidate SHA, workflow or host run, smoke evidence, and release tag. |
| Exit | Verified release, recorded skip, or reported failure with current state. |
| Escalation | Stop on unexpected divergence, missing authority, or a failed validation gate. Tell the environment owner which step failed and what ran. |

Set the schedule, affected paths, promotion rules, CI fallback conditions,
and rollback commands in the team's runbook. Manual and scheduled promotions
share the same lock. Record the owner and UTC start and verify the owner is
gone before clearing a stale lock. Use the same candidate SHA for validation
and deployment. In hosted mode, check the candidate's required validation
before promotion. In host mode, confirm hosted execution is unavailable and
that a queued run cannot overlap with the fallback.

Teams that deploy services independently can use one verified tag per rebuilt
service alongside a release-wide tag. Record each artifact's source and
digest. For release manifest updates, use the authorized route and re-read
the target before writing to preserve concurrent pin changes. Pause the
schedule when its authorization window ends. A nightly demo authorization
covers demo only. A successful demo release supplies evidence for the separate
production approval.

### L15. Review lessons

| Piece | Definition |
| --- | --- |
| Trigger | Weekly or after repeated review findings. |
| Owner | Chief of staff or review steward. |
| Wake | Review audit schedule and new retrospective findings. |
| Iteration | Group findings by root cause. Keep verified counts and examples. Trace recurring findings to a missing pre-review step, test, or policy. Tighten the rule or add a cheap check, then measure whether the finding recurs. |
| State | Date range, evidence links, categories, counts, and action owners. |
| Exit | Publish the findings and assign the improvements. Repeat on the next schedule. |
| Escalation | If a finding persists over several cycles, revisit the underlying check or workflow with its owner. |

### L16. Nightly cleanup

| Piece | Definition |
| --- | --- |
| Trigger | Nightly, alongside the post-merge cleanup in Norm 22. |
| Owner | Each engineer for their own sandbox and task resources. |
| Wake | Team scheduler with one cleanup receiver per sandbox. |
| Iteration | Refresh tracked refs. List stale worktrees, branches, and task resources. Verify squash-merges through the merged PR, then remove only clean, merged, disposable resources. Keep dirty trees, unpublished commits, active processes, and shared caches. On a host where a live-use check is unavailable, use a report and manual review. |
| State | Repository and PR status, active resource ownership, and cleanup report. |
| Exit | Safe resources removed or preserved with a reason. Successful scheduled passes may stay quiet. |
| Escalation | Report failed removal, unsafe ownership, or a retained item that needs another owner. |

## Polling defaults

| What | When a native wake is unavailable |
| --- | --- |
| Active local coordination channel | About 30 seconds. Back off when idle. |
| Active feature channel or PR review | Every 5–10 minutes while work is moving. |
| PR waiting for someone | About 30 minutes. |
| Team announcements | About one hour. |
| External build or deployment | Near its expected completion, or use its completion event. |

Use the team's quota and response expectations to tune these defaults. Define a
new loop in the same format, with one owner per scope and a usable recovery
path. Document how it starts, what it may change, and how it stops.

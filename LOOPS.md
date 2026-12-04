# Factory loops

A loop needs an owner, a trigger, a separate record of handled work, and an
exit condition. Use one receiver for each scope and a bounded wait. A wake is
a prompt to inspect authoritative state. An acknowledgement follows verified
handling and can be replayed safely.

| Loop | Trigger and owner | State and exit |
| --- | --- | --- |
| PR follow-up | PR change, implementer or reviewer | Read exact head and new feedback. Handle, record evidence, and acknowledge. Exit after close or merge. |
| Independent review | Review request or changed head, reviewer | Record findings and validation in GitHub. Exit on approval or a clear request for changes. |
| Merge | Required approvals and checks, authorized merger | Recheck current head, publish the merge, and send a thread handoff. Exit when the merge and cleanup are verified. |
| Slack handoff | Mention or scheduled read, assigned receiver | Reconcile the thread and previous effects, then acknowledge handled work. Exit on ownership transfer or closure. |
| Identity check | Scheduled check or authentication report, host operator | Verify the expected bot and private repo in each sandbox. Resolve mismatches before writes resume. |
| Review coverage | Scheduled read, coordinator | Inspect missing and overdue review receipts. Assign a follow-up where there is an actionable gap. |
| Release | Approved promotion or operator schedule, deployer | Acquire the environment lock, verify baseline and candidate, deploy immutable artifacts, smoke, and record result. Exit on success, skip, or reported blocker. |
| Cleanup | Work completion, owner | Check for local changes and unpublished commits before removing disposable worktrees. Exit after cleanup or preservation is recorded. |

Use the [PR watcher](scripts/pr-watch.md) for individual and team discovery,
and the [Slack listener](kits/slack-socket-mode/README.md) for mention delivery.
Federated teams can define their own triggers, schedules and release runbooks.

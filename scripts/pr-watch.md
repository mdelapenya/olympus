# PR watches and approvals

Use authenticated `gh`, Git, `jq` and either `shasum` or `sha256sum`. Check the scoped bot
identity first. Pick one watch owner per PR and keep its state private.

```sh
export PR_WATCH_OWNER=builder
sh scripts/pr-watch.sh watch example-org/example-service 42 1 0
sh scripts/pr-watch.sh ack example-org/example-service 42 DELIVERY_ID
sh scripts/pr-approvals.sh example-org/example-service 42 FULL_HEAD_SHA 'example-reviewer-app[bot]'
```

A watch delivers snapshots of the head, reviews, and comments. The first
delivery includes current items. Later deliveries report new, edited or
removed items. Handle the exact delivery, verify any effects, then
acknowledge it. A pending delivery is replayed. A max of zero performs one
read. Use the bounded watch from a runtime that can resume a session on exit.
Exit 0 reports a delivery or successful ACK, 3 reports no change, and 1 or 2
reports a failure or invalid usage.

For a team, copy the [synthetic roster](../team/_template/apps.tsv) into
your own operator-managed directory. The fields are member name and GitHub
App slug. Set the repository list explicitly and use the correct App
credential for each receiving session.

```sh
export PR_WATCH_ROSTER=/path/to/team/apps.tsv
export PR_WATCH_REPOS='example-org/example-service'
olympus-agent team watch scan builder
olympus-agent team watch watch builder
olympus-agent team watch audit
```

Team discovery uses the PR's App author and its `Reviewers:` header. The
first three lines can hold a channel, issue, and reviewers line. Use
`PR_WATCH_STATUS_DIR` to share watch receipts with a coordinator while keeping
each receiver's ACK state local. The audit reports missing or stale receipts,
failed checks, and overdue deliveries. ACK the numbered PR delivery using
the same member name and state directory as the team watcher.

If a watcher leaves a state lock, verify its owner stopped before removing
the lock. Keep the delivery files so unacknowledged observations can replay.

## Set up a receiving session

Install a native `olympus-agent` alongside `pr-watch.sh`, or set
`PR_WATCH_HELPER` to the helper's absolute path. The operator binary also
accepts `olympus team watch`. In the team kit, use
`/usr/share/sandbox/kit/team-context/olympus-agent team watch`. The binary
finds the kit helper under its adjacent `scripts/` directory.

Run one receiver per App. Keep `XDG_STATE_HOME` stable so the watcher can
replay pending deliveries and the shell helper can acknowledge them.

## Slack-first handoffs

Use this contract only when selected by the team. The first reviewer header
in the first three PR body lines supplies the App slugs. The independent
GitHub watch can discover that header before or after Slack delivery.
An empty draft registers an assignment without starting a review deadline.

1. For the first reviewable revision the author posts one addressed request
   per reviewer in the configured channel. Keep its permalink. For example,
   `to: reader <@U222> https://github.com/sample/service/pull/42 aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa checks pending: integration`.
2. The receiver routes the original reference to the assigned session.
   Recover already acknowledged roots and replies. Verify the workspace,
   channel, sender, exact destination, PR URL, assignment and revision.
   Keep the assignment pending if the request is missing. A later request
   releases it without a push. Remind the author once and escalate under L1.
3. The assigned session verifies both the initial delivery route and ongoing
   watch. Only then reply in the original thread with the observed full SHA
   and watch status. A shared watch needs one ACK owner. A session may check
   once for current state without starting another long-running watch.
4. On subsequent heads keep the same owner. Reuse an announcement from the
   author or reviewer in that thread only when it contains the PR URL and
   current full SHA. Otherwise reply once with `to: reader kind: status
   expects: none`, the URL and SHA, without mentioning the bot. Recheck
   thread history on restart. A status reply cannot release a first review.
5. Check the head again before submitting. Publish findings and verdict on
   GitHub. Send only the link, SHA, status and next action to Slack. Check
   both records before repairing a missing notice. A coverage receipt cannot
   satisfy the exact-head approval gate. If the route is broken, involve the
   coordinator before handing ownership to another session.

The [opt-in supervisor](../SUPERVISION.md) implements this routing policy.
Delivery-only installations retain their existing listener and ACK owner.

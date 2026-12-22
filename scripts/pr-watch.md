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

## Upgrade a receiving session

Install a native `olympus-agent` alongside `pr-watch.sh`, or set
`PR_WATCH_HELPER` to the helper's absolute path. The operator binary also
accepts `olympus team watch`. In the team kit, use
`/usr/share/sandbox/kit/team-context/olympus-agent team watch`. The binary
finds the kit helper under its adjacent `scripts/` directory.

Keep the existing roster, repository list, shared status directory and
`XDG_STATE_HOME` settings so the new command replays pending deliveries and
the shell helper continues to handle ACKs. Stop the old receiving command
before starting its replacement to keep one receiver per App. To upgrade a
kit, rerun its preparation script and compose it with the new binary.

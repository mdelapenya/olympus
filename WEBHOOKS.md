# GitHub wake relay

The relay records hints about changed issues and pull requests. A consumer still needs current repository evidence and local permission before acting. Keep scheduled scans running during rollout, outages and recovery. See [SUPERVISION.md](SUPERVISION.md) for host setup.

## Provision before enabling notifications

Use one always-on relay process per isolated deployment. Give it a dedicated, existing, empty database on a private Dolt SQL server. The integration fixture in `integration/supervisor/doltstore_test.go` uses Dolt 2.9.1. Keep normal autocommit enabled. Restrict the relay account to CREATE, SELECT, INSERT, UPDATE and DELETE in this database. Startup creates the tables in [schema.sql](internal/doltstore/schema.sql). Restrict server, version history and backup access to approved operators. Require encrypted disks, encrypted backups and verified transport for network connections. Block rollout until isolation, retention, region and access controls have been checked.

Install `./cmd/olympus-relay` and start `olympus-relay -config PATH`. Use a private directory with absolute file paths. Set mode 0600 for the configuration, server key and secret files. Supply one JSON object with the following fields.

| Field | Provisioning |
| --- | --- |
| `dsn` | Private go-sql-driver/mysql DSN selecting the database. For remote TCP require verified TLS with `?tls=true`. Leave session variables unset. |
| `webhook_addr`, `consumer_addr` | Distinct listen addresses including ports. Expose only the GitHub listener publicly. Bind the consumer listener on a private network behind a firewall. |
| `cert_file`, `key_file`, `client_ca_file` | PEM server chain valid for both listener names, matching private key and trusted host client CA bundle. Both listeners require TLS 1.3. |
| `digest_key_file` | Independent, stable random key for receipt comparison. Preserve through webhook secret rotation and restore. |
| `observers` | Array of objects with `name`, `secret_file` and optional `previous_secret_file` during brief dual-secret rotation. Remove the previous secret after cutover. |
| `hosts` | Array of objects with `name`, `fingerprint`, `epoch` and nonempty `routes`. The fingerprint is lowercase hex SHA-256 over client leaf DER. Generate each epoch independently from 32 random bytes encoded as lowercase hex. |
| `hosts[].routes[]` | Exact `observer` name and positive numeric `installation_id` and `repository_id` for the observer installation. Each combination may occur once per host. |

Use stable unique names matching `[a-z0-9_-]{1,48}`. Never recycle a name. Use distinct random secrets of at least 32 bytes. One trailing LF is stripped from secret files. Keep App signing keys, provider tokens and guest credentials off the relay. At the edge disable body buffering to disk, request logging and payload traces. Forward the original body and headers over verified HTTPS.

## Delivery and consumption

Configure a dedicated observer App per trust domain with read access to metadata, issues and pull requests on selected repositories. Send JSON by HTTPS POST to `/github/{observer}`. Subscribe to `issues`, `issue_comment`, `pull_request`, `pull_request_review` and `pull_request_review_comment`. All actions signal a change. The relay authenticates the untouched body with `X-Hub-Signature-256`, validates the signed installation, repository and object and distinguishes PR comments through `issue.pull_request`. Event and delivery headers grant no route access.

- A 202 means the store accepted the receipt and fan-out to every matching host, or recognized a retry with identical body under the same observer and normalized delivery GUID. Conflicting reuse returns 409. Distinct deliveries replace each host’s pending generation while retaining the first pending time. Hourly pruning removes receipts older than seven days. Dirty rows have no time expiry.
- Signed pings and ignored events return 204. Malformed requests return 400, invalid signatures 401 and bodies over 25 MiB 413. Expect 429 above four concurrent requests, 1,200 requests per minute globally or 600 routed deliveries per observer installation per minute. Missing destinations and storage failures return 503. Reconcile after failures and arrange manual redelivery when needed.
- The private listener requires a verified client certificate and an enrolled fingerprint. GET `/v1/dirty` returns JSON with `version` 1, `epoch`, `items` and `next`. Each item carries `observer`, `installation_id`, `repository_id`, `kind` (issue or pr), `number`, `generation` and UTC `first_pending`. Persist all items durably before acknowledging. URL-escape the opaque nonempty continuation as `?after=...`. Start from the beginning on reconnect or empty continuation. An empty tail wraps immediately. An empty initial page waits up to five seconds.
- POST the entire received batch of at most 100 items to `/v1/ack`. The relay checks the current binding and every route before deleting by host, object key and exact generation. A stale generation or duplicate ACK is harmless and returns 204. Retry after uncertain commits. Stop and investigate 403 for denied credentials, epoch or route. Check the batch on 400 and retry storage failures on 503. There is no host selector.

In selected reconciliation mode the supervisor store is separate from this
relay database and from Beads. The host commits recipient fan-out before ACK.
At activation, pending legacy entries must match the frozen count, routes and
recorded members, and repository and reader pins must match selected enrollment.
An unresolved mismatch blocks activation. Startup restores the recorded
recipients durably before selected loops or relay ACK; it does not add current
route members to an old event. A failed restore is retried.
A crash before ACK can redeliver the generation and must converge on the same
dispositions. A hint triggers a fresh authorized object read. Partial or failed
reads do not prove closure. Duplicate hints do not authorize a second review
of the same eligible head. First learning the base of a migrated completed
review does not replay its recorded head; eligible same-head discussion
follow-up is a separate event. A verified new head can queue one re-review, including
after a reviewer contribution. A hint or head change proves neither push
attribution nor approval. The isolated reconciliation shadow issues no relay
ACK or other outbound effect. Relay restore and credential fencing below still
apply independently.

## Rotation, restore and removal


1. Generate client keys on each host outside guest mounts. Verify enrollment through an authenticated operator channel. Issue 30-day certificates and renew on day 20. Maintain an independent enrollment register to detect reuse.
2. Before changing configuration, stop ingress, send SIGTERM and wait for complete process exit. Never overlap relay processes. Shutdown fences waiting polls and further ACKs. Replace configuration atomically. Issue a new certificate, fingerprint and epoch on re-enrollment, ACL changes or certificate rotation. Preserve host names and unchanged routes so pending work carries forward.
3. For a database restore, quarantine both listeners. Restore the database and digest key, review routes and pending rows, then issue fresh bindings for **all** hosts before reconnecting. The relay cannot detect rollback or compare epochs against previous configurations. Operators must fence old credentials even when restoring the same routes. Force full scans on enrollment, disk loss, epoch changes and recovery.
4. Removing a route can leave pending rows whose presence blocks an entire page. Keep them quarantined. Require an explicit operator decision after reconciliation to retain or retire the affected backlog before decommissioning. Never reassign it to another host.

## Pilot and rollback

Start with synthetic signed fixtures, then shadow one repository before enabling one host. Exercise retry, reordering, sleep, crashes around commit and ACK, ACL removal and stale credentials. Require no unauthorized release or duplicate publication before expansion. Verify baseline quota can pay for scheduled discovery and fresh author verification even with zero optional wake allowance. Measure API usage against polling before adding a second host or repository.

Track response counts and latency at the edge, route misses, receipt conflicts, pruning failures and oldest pending age (`wake_dirty.first_pending_ns` in Unix nanoseconds). Track local backlog, last complete scans and remaining provider quota on hosts. Alert after five minutes of online lag. Target p95 ingress under two seconds and idle scan start within ten seconds. To disable, turn off host wakes, unsubscribe the App, drain the service, preserve journals and reconcile before retiring any backlog. Scans can recover visible state, but deleted intermediate events may be lost.

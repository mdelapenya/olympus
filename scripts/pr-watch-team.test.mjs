import assert from 'node:assert/strict';
import { execFileSync } from 'node:child_process';
import { mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { test } from 'node:test';
import { fileURLToPath } from 'node:url';

const scripts = fileURLToPath(new URL('.', import.meta.url));
const repo = 'example-org/example-service';
const sha = 'a'.repeat(40);

test('discovers assignments, replays a missed review, alerts and retires after merge ACK', (t) => {
  const directory = mkdtempSync(join(tmpdir(), 'pr-watch-team-'));
  t.after(() => rmSync(directory, { recursive: true, force: true }));
  const bin = join(directory, 'bin');
  mkdirSync(bin);
  const roster = join(directory, 'apps.tsv');
  writeFileSync(roster, 'member\tapp\nbuilder\texample-builder-app\nreviewer\texample-reviewer-app\nthird\texample-third-app\n');
  const env = { ...process.env, PATH: bin + ':' + process.env.PATH, PR_WATCH_ROSTER: roster, PR_WATCH_REPOS: repo,
    XDG_STATE_HOME: join(directory, 'state'), PR_WATCH_STATUS_DIR: join(directory, 'receipts'),
    PR_WATCH_OWNER: 'builder', PR_WATCH_FIXTURE: directory };
  writeFileSync(join(bin, 'gh'), `#!/bin/sh
case "$*" in
  *'state=open&per_page=100'*) cat "$PR_WATCH_FIXTURE/open";;
  *'/pulls/213/reviews'*) cat "$PR_WATCH_FIXTURE/reviews";;
  *'/comments'*) ;;
  'pr view 213 '*) cat "$PR_WATCH_FIXTURE/summary";;
  *) exit 99;;
esac
`, { mode: 0o700 });
  const run = (...args) => execFileSync(process.execPath, [join(scripts, 'pr-watch-team.mjs'), ...args], { env, encoding: 'utf8' });
  const fixture = (file, content) => writeFileSync(join(directory, file), content);
  const ack = (token) => execFileSync('sh', [join(scripts, 'pr-watch.sh'), 'ack', repo, '213', token], { env });
  const delivery = (output) => {
    const match = output.match(/delivery (prw\.[a-z\d]+)/i);
    assert.ok(match, output);
    return match[1];
  };
  const summary = (state) => fixture('summary', `head ${sha}\nstate ${state}\nmergeable MERGEABLE\n`);
  const receiptPath = join(env.PR_WATCH_STATUS_DIR, 'builder.json');
  fixture('open', JSON.stringify([213, 'example-builder-app[bot]',
    'Channel: Slack #team\nIssue: none\nReviewers: @example-reviewer-app\n\nReviewers: @example-third-app']) + '\n');
  fixture('reviews', '');
  summary('OPEN');

  const missing = run('audit');
  assert.match(missing, /213 builder missing watch receipt/);
  assert.match(missing, /213 reviewer missing watch receipt/);
  assert.doesNotMatch(missing, /third/);
  ack(delivery(run('scan', 'builder')));
  assert.equal(run('scan', 'builder'), '');
  assert.doesNotMatch(run('audit'), /builder/);

  // No watch process is running when the GitHub review arrives.
  fixture('reviews', '[123,"head","APPROVED"]\n');
  const review = delivery(run('scan', 'builder'));
  assert.equal(delivery(run('scan', 'builder')), review);
  const receipt = JSON.parse(readFileSync(receiptPath, 'utf8'));
  receipt.updatedAt -= 21 * 60 * 1000;
  receipt.entries[repo + '#213'].pendingSince -= 3 * 60 * 60 * 1000;
  writeFileSync(receiptPath, JSON.stringify(receipt));
  const alerts = run('audit');
  assert.match(alerts, /213 builder watch receipt stale/);
  assert.match(alerts, /213 builder overdue delivery/);

  fixture('open', 'malformed GitHub response');
  assert.match(run('scan', 'builder'), /open PR discovery failed/);
  fixture('open', '');
  summary('MERGED');
  assert.equal(delivery(run('scan', 'builder')), review);
  ack(review);
  const final = run('scan', 'builder');
  assert.match(final, /213 MERGED/);
  ack(delivery(final));
  assert.equal(run('scan', 'builder'), '');
  assert.deepEqual(JSON.parse(readFileSync(receiptPath, 'utf8')).entries, {});
});

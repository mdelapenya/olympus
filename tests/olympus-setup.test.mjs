import assert from 'node:assert/strict';
import { execFileSync } from 'node:child_process';
import { mkdtempSync, realpathSync, readdirSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import test from 'node:test';

const skill = 'skills/olympus-setup';

test('both project skill directories resolve to one entry point', () => {
  for (const client of ['.agents', '.claude']) {
    assert.equal(realpathSync(join(client, skill, 'SKILL.md')), realpathSync(join(skill, 'SKILL.md')));
  }
});

test('preview plans a fictional agent without provisioning or leaving a team behind', (t) => {
  const temp = mkdtempSync(join(tmpdir(), 'olympus onboarding '));
  t.after(() => rmSync(temp, { recursive: true, force: true }));
  const env = { ...process.env, TMPDIR: temp, PATH: temp + ':' + process.env.PATH };
  for (const tool of ['gh', 'sbx']) {
    writeFileSync(join(temp, tool), '#!/bin/sh\ntouch "$TMPDIR/unexpected-call"\nexit 1\n', { mode: 0o700 });
  }
  const run = (...args) => execFileSync('sh', [join(skill, 'scripts/preview.sh'), ...args],
    { env, encoding: 'utf8', stdio: 'pipe' });
  assert.throws(() => run('--apply'), { status: 2 });
  const result = run();
  const plan = JSON.parse(result.slice(result.indexOf('{'), result.lastIndexOf('}') + 1));
  assert.equal(plan.name, 'builder');
  assert.equal(plan.repository, 'example-org/example-service');
  assert.equal(plan.slackChannel, 'CEXAMPLE');
  assert.ok(plan.slackManifest.oauth_config.scopes.bot.includes('app_mentions:read'));
  assert.match(result, /Run go test \.\/\.\.\. before requesting review\./);
  writeFileSync(join(temp, 'go'), '#!/bin/sh\nexit 42\n', { mode: 0o700 });
  assert.throws(() => run(), { status: 42 });
  assert.deepEqual(readdirSync(temp).sort(), ['gh', 'go', 'sbx']);
});

import test from 'node:test';
import assert from 'node:assert/strict';
import { execFileSync, spawn } from 'node:child_process';
import { mkdtempSync, writeFileSync, rmSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { once } from 'node:events';
import { collector, changes, inspect, inventory } from '../observatory/collector.mjs';

const record = { sandbox: 'builder', sandboxId: 'instance-1' };
test('private overrides are explicit and identities cannot overlap', () => {
  assert.equal(inventory({ builder: record })[0].sandbox, 'builder');
  for (const bad of [
    null,
    [],
    { x: { host: '/tmp' } },
    { x: record, y: record },
    { x: record, y: { ...record, sandbox: 'other' } },
    { x: { ...record, sandbox: '-oFoo' } },
    { x: { ...record, island: 6 } },
  ])
    assert.throws(() => inventory(bad));
  assert.throws(() => inventory({ x: { host: 'relative' } }, true));
});
test('stopped, missing or replaced sandboxes are never probed', async () => {
  const agent = inventory({ builder: record })[0];
  const box = { name: 'builder', id: 'instance-1', status: 'stopped' };
  const no = () => assert.fail('transport called');
  assert.equal((await inspect(agent, [box], no)).status, 'Stopped');
  assert.equal((await inspect(agent, [], no)).status, 'Unavailable');
  assert.equal(
    (await inspect(agent, [{ ...box, id: 'new', status: 'running' }], no)).status,
    'Identity changed',
  );
  await assert.rejects(inspect(agent, [{ ...box, status: 'running' }], () => ({ trees: [{}] })));
});
test('checkout and reconnect do not create commit events', () => {
  const tree = { id: 'a', head: 1, fingerprint: 'a', commit: true };
  assert.deepEqual(changes(null, [tree]), []);
  assert.deepEqual(changes([tree], [{ ...tree, head: 2, commit: false, fingerprint: 'b' }]), []);
  assert.deepEqual(changes([tree], [tree]), []);
});
function fixture(t) {
  const root = mkdtempSync(join(tmpdir(), 'observatory-'));
  t.after(() => rmSync(root, { recursive: true, force: true }));
  return root;
}
test(
  'real linked worktrees, redaction, same-count edits, commits and runtime inventory',
  { timeout: 20000 },
  async (t) => {
    const root = fixture(t);
    const repo = join(root, 'private-project');
    const linked = join(root, 'private-linked');
    const mapping = join(root, 'members.json');
    function git(cwd, ...args) {
      execFileSync(
        'git',
        [
          '-c',
          'user.name=Fixture',
          '-c',
          'user.email=test@example.invalid',
          '-c',
          'commit.gpgsign=false',
          '-c',
          'core.hooksPath=/dev/null',
          ...args,
        ],
        { cwd, stdio: 'pipe' },
      );
    }
    git(root, 'init', repo);
    git(repo, 'commit', '--allow-empty', '-m', 'private-subject');
    git(repo, 'worktree', 'add', '--detach', linked);
    const file = join(linked, 'private-name');
    writeFileSync(file, 'private-content');
    const roster = { One: { host: repo } };
    const save = () => writeFileSync(mapping, JSON.stringify(roster));
    save();
    let resolve;
    const wait = (predicate) =>
      new Promise((done) => {
        resolve = (snapshot) => {
          if (predicate(snapshot)) done(snapshot);
        };
      });
    const first = wait((s) => s.agents[0]?.files === 1);
    const stop = collector({ mapping, period: 600, publish: (s) => resolve(structuredClone(s)) });
    t.after(stop);
    const baseline = await first;
    assert.equal(baseline.agents[0].checked, 2);
    assert.deepEqual(baseline.events, []);
    writeFileSync(file, 'private-updated');
    await wait((s) => s.events[0]?.kind === 'Workspace edited');
    git(linked, 'add', '.');
    git(linked, 'commit', '-m', 'private-commit');
    const result = await wait((s) => s.events[0]?.kind === 'Local commit');
    assert.doesNotMatch(JSON.stringify(result), /private|fingerprint|\.git/);
    roster.Two = { host: linked };
    save();
    await wait((s) => s.agents.length === 2);
    delete roster.One;
    save();
    const last = await wait((s) => s.agents.length === 1 && s.agents[0].name === 'Two');
    assert.deepEqual(last.events, []);
  },
);
test('loopback server restricts origins, methods, hosts and asset paths', async (t) => {
  const child = spawn(process.execPath, ['scripts/observatory.mjs', '--demo'], {
    env: { ...process.env, PORT: '0' },
  });
  t.after(() => child.kill());
  const url = String((await once(child.stdout, 'data'))[0])
    .trim()
    .split(' ')
    .at(-1);
  assert.equal((await fetch(url)).status, 200);
  assert.equal((await fetch(url + '/probe.cjs')).status, 404);
  assert.equal((await fetch(url, { method: 'POST' })).status, 403);
  assert.equal(
    (await fetch(url + '/events', { headers: { Origin: 'https://example.org' } })).status,
    403,
  );
  const { get } = await import('node:http');
  const [res] = await once(get(url, { headers: { Host: 'example.org' } }), 'response');
  assert.equal(res.statusCode, 403);
  res.resume();
});

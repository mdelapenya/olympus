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
  const local = 'localhost:' + new URL(url).port;
  for (const [Host, Origin, expected] of [
    [local, 'http://' + local, 200],
    [local, url, 403],
    ['localhost:1', 'http://localhost:1', 403],
    ['example.org', 'http://example.org', 403],
  ]) {
    const [res] = await once(get(url, { headers: { Host, Origin } }), 'response');
    assert.equal(res.statusCode, expected);
    res.resume();
  }
});

test(
  'a seventh island joins without waiting another cycle, with at most six probes',
  { timeout: 5000 },
  async (t) => {
    const mapping = join(fixture(t), 'mapping.json');
    writeFileSync(
      mapping,
      JSON.stringify(
        Object.fromEntries(
          Array.from({ length: 9 }, (_, i) => ['Agent' + i, { host: '/fixture/' + i }]),
        ),
      ),
    );
    let active = 0,
      peak = 0;
    const sample = async () => {
      peak = Math.max(peak, ++active);
      await new Promise((done) => setTimeout(done, 15));
      active--;
      return { status: 'Connected', trees: [{ files: 0 }], total: 1 };
    };
    await new Promise((done) => {
      const stop = collector({
        mapping,
        period: 10000,
        sample,
        publish: ({ agents }) => {
          if (agents.length === 9 && agents.every((a) => a.at)) done();
        },
      });
      t.after(stop);
    });
    assert.equal(peak, 6);
  },
);

test(
  'one broken probe leaves neighbors live and recovers without replay',
  { timeout: 5000 },
  async (t) => {
    const mapping = join(fixture(t), 'mapping.json');
    writeFileSync(mapping, JSON.stringify({ Alpha: { host: '/alpha' }, Beta: { host: '/beta' } }));
    const counts = { Alpha: 0, Beta: 0 };
    let failed = false;
    await new Promise((done) => {
      const stop = collector({
        mapping,
        period: 50,
        sample: async ({ name }) => {
          const n = ++counts[name];
          if (name === 'Alpha' && n === 2) throw Error('private');
          return {
            status: 'Connected',
            trees: [{ id: name, files: 1, head: n > 1 ? 2 : 1, commit: true }],
            total: 1,
          };
        },
        publish: ({ agents, events }) => {
          if (agents[0]?.status === 'Probe failed') failed = true;
          if (failed && agents[0].status === 'Connected' && counts.Beta >= 3) done(events);
        },
      });
      t.after(stop);
    }).then((events) =>
      assert.deepEqual(
        events.map((e) => e.name),
        ['Beta'],
      ),
    );
  },
);

test('soul viewer serves only enrolled local profiles and keeps the feed private', async (t) => {
  const { mkdirSync, symlinkSync } = await import('node:fs');
  const root = fixture(t);
  const mapping = join(root, 'roster.json');
  writeFileSync(mapping, JSON.stringify({ Alpha: { host: root }, Link: { host: join(root, 'team') } }));
  mkdirSync(join(root, 'team/alpha'), { recursive: true });
  const profile = join(root, 'team/alpha/soul.md');
  writeFileSync(profile, '# private-marker\n<script>alert(1)</script>');
  symlinkSync(join(root, 'team/alpha'), join(root, 'team/link'));
  const child = spawn(
    process.execPath,
    ['scripts/observatory.mjs', '--mapping', mapping, '--profiles', root],
    { env: { ...process.env, PORT: '0' } },
  );
  t.after(() => child.kill());
  const url = String((await once(child.stdout, 'data'))[0])
    .trim()
    .split(' ')
    .at(-1);
  const feed = await fetch(url + '/events');
  const reader = feed.body.getReader();
  let data = '';
  while (!data.includes('Alpha')) data += new TextDecoder().decode((await reader.read()).value);
  await reader.cancel();
  assert.doesNotMatch(data, /private-marker/);
  const get = async (name, kind = 'soul') => {
    const http = await import('node:http');
    const [res] = await once(
      http.get(url + '/' + kind + '/' + name, { headers: { 'Sec-Fetch-Site': 'same-origin' } }),
      'response',
    );
    let body = '';
    for await (const part of res) body += part;
    return { status: res.statusCode, type: res.headers['content-type'], body };
  };
  const image = join(root, 'team/alpha/portrait.png');
  const photo = () => get('Alpha', 'portrait');
  assert.equal((await photo()).status, 404);
  writeFileSync(image, 'invalid');
  assert.equal((await photo()).status, 404);
  writeFileSync(image, Buffer.from('89504e470d0a1a0a', 'hex'));
  assert.equal((await photo()).type, 'image/png');
  assert.equal((await get('Link', 'portrait')).status, 404);
  assert.equal((await get('alpha', 'portrait')).status, 404);
  assert.equal((await fetch(url + '/portrait/Alpha')).status, 404);
  rmSync(image);
  symlinkSync(mapping, image);
  assert.equal((await photo()).status, 404);
  assert.equal((await fetch(url + '/read/Alpha/threads/0/0')).status, 403);
  const page = await get('Alpha');
  assert.match(page.type, /text\/plain/);
  assert.match(page.body, /private-marker/);
  for (const name of ['alpha', 'Link', '../Alpha', 'Unknown'])
    assert.equal((await get(name)).status, 404);
  rmSync(profile);
  symlinkSync(mapping, profile);
  assert.equal((await get('Alpha')).status, 404);
});

test('runtime history is opt-in and accepts only known event types, timestamps and opaque subagent labels', async () => {
  const agent = inventory({ One: { host: '/fixture', t3: true } }, true)[0];
  const at = Date.now() - 1000;
  let args;
  const sample = async (_, argv) => {
    args = argv;
    return {
      trees: [],
      total: 0,
      activity: [
        { type: 'session', status: 'ready', at },
        { type: 'subagent', status: 'started', at, child: 'abc123' },
        { type: 'subagent', status: 'completed', at, child: 'abc123' },
        { type: 'command_execution', status: 'completed', at, command: 'private' },
        { type: 'dynamic_tool', status: 'failed', at, output: 'private' },
        { type: 'turn', status: 'running', at },
        { type: 'run', status: 'completed', at },
        { type: 'private', status: 'completed', at },
        { type: 'session', status: 'ready', at: at - 86400000 },
      ],
    };
  };
  const result = await inspect(agent, [], sample);
  assert.equal(args.at(-1), 't3');
  assert.equal(result.activity.at(-1).group, 'turn');
  assert.deepEqual(
    result.activity.map((e) => e.kind),
    [
      'Session ready',
      'Subagent abc123 started',
      'Subagent abc123 completed',
      'Command completed',
      'Tool call failed',
      'Turn started',
    ],
  );
  assert.doesNotMatch(JSON.stringify(result), /private/);
  await assert.rejects(inspect({ ...agent, t3: false }, [], sample));
  assert.equal(args.at(-1), 'git');
});

test('the read-only runtime query isolates projects and pairs subagent events', async (t) => {
  const root = fixture(t);
  const { mkdirSync, realpathSync } = await import('node:fs');
  const dbDir = join(root, '.t3/userdata');
  mkdirSync(dbDir, { recursive: true });
  const cwd = realpathSync(root);
  const setup = `
    const { DatabaseSync } = require('node:sqlite');
    const db = new DatabaseSync('.t3/userdata/statev2.sqlite');
    db.exec(\`
      CREATE TABLE projection_projects(project_id,workspace_root,deleted_at);
      CREATE TABLE orchestration_v2_projection_threads(thread_id,project_id,updated_at,deleted_at,title);
      CREATE TABLE orchestration_v2_projection_turn_items(thread_id,ordinal,type,status,updated_at,payload_json);
      CREATE TABLE orchestration_v2_projection_provider_turns(thread_id,run_attempt_id,status,completed_at,started_at);
      CREATE TABLE orchestration_v2_projection_provider_sessions(thread_id,status,updated_at);
      CREATE TABLE orchestration_v2_projection_subagents(thread_id,status,started_at,completed_at,updated_at,subagent_id,payload_json,child_thread_id);
      INSERT INTO orchestration_v2_projection_threads VALUES(1,1,1,NULL,'Fixture'),(2,2,2,NULL,'Other');
    \`);
    const now=new Date().toISOString();
    const earlier=new Date(Date.now()-10000).toISOString();
    db.prepare("INSERT INTO orchestration_v2_projection_provider_turns VALUES(1,1,'completed',?,?),(1,1,'running',NULL,?),(2,2,'failed',?,?)").run(now,earlier,now,now,now);
    db.prepare('INSERT INTO projection_projects VALUES(1,?,NULL),(2,?,NULL)').run(process.cwd(),process.cwd()+'/other');
    db.prepare("INSERT INTO orchestration_v2_projection_turn_items VALUES(1,1,'dynamic_tool','completed',?,json_object('toolName','read_file','input','private-id')),(2,1,'command_execution','failed',?,NULL)").run(now,now);
    db.prepare("INSERT INTO orchestration_v2_projection_subagents VALUES(1,'completed',?,?,?,'private-id',json_object('prompt','exercise','result','verification'),2)").run(now,now,now);
    db.close();`;
  const [major, minor] = process.versions.node.split('.').map(Number);
  const old = major === 22 && minor < 13;
  if (
    old &&
    (minor < 5 || (await import('node:child_process')).spawnSync('sqlite3', ['-version']).status !== 0)
  ) {
    return t.skip('SQLite unavailable on this Node release');
  }
  execFileSync(process.execPath, [...(old ? ['--experimental-sqlite'] : []), '-e', setup], { cwd });
  const result = JSON.parse(
    execFileSync(process.execPath, [join(process.cwd(), 'observatory/probe.cjs'), '0', 't3'], {
      cwd,
      env: { ...process.env, HOME: cwd },
    }),
  );
  assert.deepEqual(result.activity.map((e) => e.type).sort(), [
    'dynamic_tool',
    'subagent',
    'subagent',
    'turn',
    'turn',
  ]);
  assert.equal(result.activity.find((e) => e.type === 'dynamic_tool').tool, 'read_file');
  const turns = result.activity.filter((e) => e.type === 'turn');
  assert.deepEqual(turns.map((e) => e.status).sort(), ['completed', 'running']);
  assert.equal(turns[0].at, turns[1].at);
  const children = result.activity.filter((e) => e.type === 'subagent');
  assert.match(children[0].child, /^[a-f0-9]{6}$/);
  assert.equal(children[0].child, children[1].child);
  assert.doesNotMatch(JSON.stringify(result), /private-id|exercise|verification/);
  const { readFileSync } = await import('node:fs');
  const input = ['probe', 'reader']
    .map((name) => readFileSync('observatory/' + name + '.cjs', 'utf8'))
    .join('\n');
  const browse = (kind, ref) =>
    JSON.parse(
      execFileSync(process.execPath, ['-', 'read', kind, String(ref), '0'], {
        input,
        cwd,
        env: { ...process.env, HOME: cwd },
      }),
    );
  const child = browse('subagent', 1);
  assert.equal(child.rows[0].text, 'exercise');
  assert.equal(child.rows[1].text, 'verification');
  assert.equal(child.links.length, 1);
  assert.equal(browse('threads', 0).rows.length, 1);
  const row = browse('thread', 1).rows[0];
  assert.equal(row.title, 'read_file');
  assert.equal(row.kind, 'tool');
  assert.equal(row.text, null);
  assert.match(browse(row.kind, row.ref).rows[0].text, /private-id/);
  assert.throws(() => browse('thread', 2));
});

test('village history starts full, advances, and leads to nested errands', async () => {
  const { createVillage } = await import('../observatory/web/demo.js');
  const village = createVillage(100000000);
  const { agents, events } = village.snapshot();
  assert.deepEqual(agents.map(({ art, name, place }) => [art, name, place]), [
    [0, 'Astreo', 'Star observatory'],
    [1, 'Atenea', 'Temple of counsel'],
    [2, 'Hermes', 'Hall of maps'],
    [3, 'Hefesto', 'Forge by the spring'],
    [4, 'Erato', 'Hillside theatre'],
    [5, 'Zeus', 'Throne of Olympus'],
  ]);
  const forge = village.read('Hefesto', 'session', 1, 0);
  assert.ok(forge.rows.some(({ title, text }) => title === 'Hefesto' && text.includes('hammer')));
  assert.equal(events.length, 360);
  for (const event of events) assert.ok(village.read(event.name, event.group, event.ref, 0).rows.length);
  const errand = events.find((e) => e.group === 'subagent');
  const step = village
    .read(errand.name, errand.group, errand.ref, 0)
    .rows.find((r) => r.kind === 'children');
  assert.ok(village.read(errand.name, step.kind, step.ref, 0).rows.length);
  const before = events[0].id;
  village.advance(100004000);
  assert.equal(village.snapshot().events[0].id, before + 1);
  assert.equal(events.length, 360);
});

test('macOS reader requires the exact client socket under the server account', async () => {
  const { sameLogin } = await import('../observatory/local-reader.mjs');
  const socket = {
    localPort: 7777,
    remotePort: 51000,
    localAddress: '127.0.0.1',
    remoteAddress: '127.0.0.1',
  };
  const server = 'n127.0.0.1:7777->127.0.0.1:51000';
  const client = 'n127.0.0.1:51000->127.0.0.1:7777';
  const lookup = (stdout) => async (bin, args) => {
    assert.equal(bin, '/usr/sbin/lsof');
    assert.ok(args.includes('-a'));
    assert.equal(args[args.indexOf('-u') + 1], String(process.getuid()));
    return { stdout };
  };
  assert.equal(await sameLogin(socket, lookup(server)), false);
  assert.equal(await sameLogin(socket, lookup(server + '\n' + client)), true);
  assert.equal(await sameLogin({ ...socket, remotePort: 51001 }, lookup(client)), false);
  assert.equal(await sameLogin({ ...socket, destroyed: true }, lookup(client)), false);
  assert.equal(
    await sameLogin(socket, async () => {
      throw Error();
    }),
    false,
  );
});

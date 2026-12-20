import { readFile } from 'node:fs/promises';
import { execFile } from 'node:child_process';
import { join, isAbsolute } from 'node:path';

const probe = await readFile(new URL('probe.cjs', import.meta.url), 'utf8');
const validName = /^[a-zA-Z0-9][a-zA-Z0-9_-]{0,62}$/;
const check = (ok) => {
  if (!ok) throw Error('Invalid observation');
};

export function inventory(data, local = false) {
  check(data && typeof data === 'object' && !Array.isArray(data));
  const seen = new Set();
  return Object.entries(data).map(([name, row]) => {
    check(validName.test(name) && row && typeof row === 'object');
    const { sandbox, sandboxId } = row;
    const host = (local && row.host) || null;
    const limit = local ? (row.limit ?? 0) : 0;
    const art = row.island ?? [...name].reduce((n, c) => (31 * n + c.charCodeAt(0)) % 6, 0);
    check(Number.isInteger(art) && art >= 0 && art < 6);
    check(Number.isSafeInteger(limit) && limit >= 0);
    if (host) check(isAbsolute(host) && !sandbox && !sandboxId);
    else
      check(
        typeof sandbox === 'string' &&
          validName.test(sandbox) &&
          typeof sandboxId === 'string' &&
          validName.test(sandboxId),
      );
    for (const key of host ? [host] : ['name:' + sandbox, 'id:' + sandboxId]) {
      check(!seen.has(key));
      seen.add(key);
    }
    return { name, sandbox, sandboxId, host, limit, art };
  });
}

function command(bin, args, input, cwd, timeout = 12000) {
  return new Promise((resolve, reject) => {
    const child = execFile(bin, args, { timeout, cwd }, (err, stdout) => {
      if (err) return reject(err);
      try {
        resolve(JSON.parse(stdout));
      } catch (e) {
        reject(e);
      }
    });
    child.stdin.on('error', () => {});
    child.stdin.end(input);
  });
}

export async function inspect(agent, boxes, run = command) {
  const { sandbox, sandboxId, host, limit } = agent;
  if (!host) {
    const box = boxes.find((b) => b.name === sandbox);
    if (!box || box.id !== sandboxId) return { status: box ? 'Identity changed' : 'Unavailable' };
    if (box.status !== 'running')
      return { status: box.status === 'stopped' ? 'Stopped' : 'Unavailable' };
  }
  const args = ['-', String(limit)];
  const result = host
    ? await run(process.execPath, args, probe, host)
    : await run(
        'ssh',
        [
          '-T',
          '-oBatchMode=yes',
          '-oStrictHostKeyChecking=yes',
          '-oConnectTimeout=3',
          sandbox + '.sbx',
          'node',
          ...args,
        ],
        probe,
      );
  check(
    Array.isArray(result.trees) &&
      result.trees.length &&
      Number.isSafeInteger(result.total) &&
      result.total >= result.trees.length,
  );
  for (const t of result.trees) {
    check([t.id, t.head, t.fingerprint].every((s) => typeof s === 'string' && /^[a-f0-9]{64}$/.test(s)));
    check(Number.isSafeInteger(t.files) && t.files >= 0 && typeof t.commit === 'boolean');
  }
  return { status: 'Connected', trees: result.trees, total: result.total };
}

export function changes(previous, trees) {
  const events = new Set();
  for (const t of trees) {
    const before = previous?.find((old) => old.id === t.id);
    if (!before) continue;
    if (before.head !== t.head) {
      if (t.commit) events.add('Local commit');
    } else if (t.fingerprint !== before.fingerprint) {
      events.add(t.files ? 'Workspace edited' : 'Workspace cleared');
    }
  }
  return [...events];
}

export function collector({ root, mapping, publish, period = 5000, sample = inspect }) {
  const states = new Map();
  let active = 0;
  let queue = [];
  function drain() {
    while (!closed && active < 6 && queue.length) {
      const { state, boxes } = queue.shift();
      active++;
      state.busy = true;
      void poll(state, boxes);
    }
  }
  let events = [],
    problem = '',
    sequence = 0,
    closed = false,
    timer;
  function send() {
    const agents = [...states.values()].map(({ view }) => view);
    publish({ agents, events, problem, period });
  }
  async function poll(state, boxes) {
    const { agent, view } = state;
    const start = Date.now();
    state.started = start;
    try {
      const result = await sample(agent, boxes);
      if (states.get(agent.name) !== state) return;
      view.status = result.status;
      if (result.trees) {
        const at = Date.now();
        for (const kind of changes(state.trees, result.trees)) {
          events.unshift({ name: agent.name, kind, at, id: ++sequence });
          events.length = Math.min(60, events.length);
        }
        Object.assign(view, {
          at,
          duration: at - start,
          checked: result.trees.length,
          total: result.total,
          files: result.trees.reduce((n, t) => n + t.files, 0),
        });
      }
      state.trees = result.trees;
    } catch {
      view.status = 'Probe failed';
      state.trees = null;
    } finally {
      active--;
      state.busy = false;
      state.failures = view.status === 'Probe failed' ? Math.min(3, state.failures + 1) : 0;
      state.next = state.failures ? start + period * 2 ** state.failures : 0;
      drain();
      send();
    }
  }
  async function tick() {
    queue = [];
    try {
      const agents = inventory(
        JSON.parse(await readFile(mapping || join(root, 'team/agents.json'), 'utf8')),
        !!mapping,
      );
      problem = '';
      for (const [name, old] of states) {
        if (!agents.some((a) => JSON.stringify(a) === JSON.stringify(old.agent))) {
          states.delete(name);
          events = events.filter((e) => e.name !== name);
        }
      }
      for (const agent of agents) {
        const { name, art, host } = agent;
        if (!states.has(name))
          states.set(name, {
            agent,
            failures: 0,
            next: 0,
            view: { name, art, source: host ? 'Host' : 'Sandbox', status: 'Connecting' },
          });
      }
      let boxes = [];
      if (agents.some((a) => !a.host)) {
        try {
          boxes = await command('sbx', ['ls', '--json'], null, undefined, 3000);
        } catch {
          problem = 'Sandbox inventory unavailable';
        }
      }
      // Dispatch the next island as soon as a slot frees up. Oldest first
      // keeps large teams progressing even when a cycle exceeds the period.
      queue = [...states.values()]
        .filter((state) => !state.busy && state.next <= Date.now())
        .sort((a, b) => (a.started || 0) - (b.started || 0))
        .map((state) => ({ state, boxes }));
      drain();
    } catch {
      problem = 'Cannot read team inventory';
      for (const state of states.values()) state.trees = null;
    }
    send();
    if (!closed) timer = setTimeout(tick, period);
  }
  void tick();
  return () => {
    closed = true;
    clearTimeout(timer);
  };
}

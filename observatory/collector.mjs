import { readFile } from 'node:fs/promises';
import { execFile } from 'node:child_process';
import { join, isAbsolute } from 'node:path';

const probe = await readFile(new URL('probe.cjs', import.meta.url), 'utf8');
const reader = probe + '\n' + (await readFile(new URL('reader.cjs', import.meta.url), 'utf8'));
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
    return { name, sandbox, sandboxId, host, limit, art, t3: local && row.t3 === true };
  });
}

function command(bin, args, input, cwd, timeout = 12000) {
  return new Promise((resolve, reject) => {
    const child = execFile(bin, args, { timeout, cwd, maxBuffer: 8 * 1024 * 1024 }, (err, stdout) => {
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

const kinds = new Map([
  ['session', 'Session'],
  ['turn', 'Turn'],
  ['subagent', 'Subagent'],
  ['command_execution', 'Command'],
  ['dynamic_tool', 'Tool call'],
  ['mcp_tool_call', 'MCP call'],
  ['todo_list', 'Plan'],
  ['web_search', 'Search'],
  ['file_change', 'File change'],
]);
const outcomes = new Set([
  'completed',
  'running',
  'failed',
  'waiting',
  'cancelled',
  'started',
  'ready',
  'stopped',
  'interrupted',
  'queued',
  'starting',
]);

function timeline(rows) {
  if (!Array.isArray(rows)) return null;
  const now = Date.now();
  return rows.slice(0, 108).flatMap(({ type, status, at, child, tool, ref }) => {
    if (
      !kinds.has(type) ||
      !outcomes.has(status) ||
      !Number.isSafeInteger(at) ||
      at < now - 86400000 ||
      at > now + 60000
    )
      return [];
    const group = ['session', 'turn', 'subagent'].includes(type) ? type : 'tool';
    const label =
      type === 'subagent' && typeof child === 'string' && /^[a-f0-9]{6}$/.test(child)
        ? 'Subagent ' + child
        : kinds.get(type);
    const named = group === 'tool' && typeof tool === 'string' && /^[a-zA-Z0-9._:/-]{1,160}$/.test(tool);
    const kind = (named ? tool : label) + ' ' + (status === 'running' ? 'started' : status);
    return [{ at, kind, group, ref: Number.isSafeInteger(ref) && ref > 0 ? ref : undefined }];
  });
}

async function execute(agent, boxes, run, script, params) {
  const { sandbox, sandboxId, host } = agent;
  if (!host) {
    const box = boxes.find((b) => b.name === sandbox);
    if (!box || box.id !== sandboxId) return { status: box ? 'Identity changed' : 'Unavailable' };
    if (box.status !== 'running')
      return { status: box.status === 'stopped' ? 'Stopped' : 'Unavailable' };
  }
  const args = ['-', ...params];
  const result = host
    ? await run(process.execPath, args, script, host)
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
        script,
      );
  return result;
}

export async function readActivity(mapping, name, kind, ref, page) {
  check(['threads', 'thread', 'session', 'turn', 'subagent', 'tool', 'children'].includes(kind));
  check([ref, page].every((n) => Number.isSafeInteger(n) && n >= 0));
  const agent = inventory(JSON.parse(await readFile(mapping, 'utf8')), true).find(
    (a) => a.name === name,
  );
  check(agent?.t3);
  const boxes = agent.host ? [] : await command('sbx', ['ls', '--json'], null, undefined, 3000);
  const result = await execute(agent, boxes, command, reader, ['read', kind, String(ref), String(page)]);
  check(Array.isArray(result.rows));
  return result;
}

export async function inspect(agent, boxes, run = command) {
  const result = await execute(agent, boxes, run, probe, [String(agent.limit), agent.t3 ? 't3' : 'git']);
  if (result.status && !result.trees)
    return {
      status: ['Unavailable', 'Stopped', 'Identity changed'].includes(result.status)
        ? result.status
        : 'Unavailable',
    };
  const activity = agent.t3 ? timeline(result.activity) : undefined;
  check(
    Array.isArray(result.trees) &&
      (result.trees.length || activity?.length) &&
      Number.isSafeInteger(result.total) &&
      result.total >= result.trees.length,
  );
  for (const t of result.trees) {
    check([t.id, t.head, t.fingerprint].every((s) => typeof s === 'string' && /^[a-f0-9]{64}$/.test(s)));
    check(Number.isSafeInteger(t.files) && t.files >= 0 && typeof t.commit === 'boolean');
  }
  return { status: 'Connected', trees: result.trees, total: result.total, activity };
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
    const runtime = [...states.values()].flatMap(({ agent, activity }) =>
      (activity || []).map((e) => ({ ...e, name: agent.name, id: e.kind + '-' + e.at })),
    );
    const cutoff = Date.now() - 86400000;
    const combined = [...events, ...runtime.filter((e) => e.at >= cutoff)].sort((a, b) => b.at - a.at);
    publish({ agents, events: combined, problem, period });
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
        if (agent.t3) {
          view.runtime = result.activity ? 'T3' : 'T3 unavailable';
          if (result.activity) state.activity = result.activity;
        }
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

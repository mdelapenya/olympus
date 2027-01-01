import test from 'node:test';
import assert from 'node:assert/strict';
import { setImmediate } from 'node:timers/promises';

test('reader follows only the visible island, respects history and stops when locked', async (t) => {
  class Element {
    children = [];
    append(...nodes) { this.children.push(...nodes); }
    replaceChildren(...nodes) { this.children = nodes; }
    isEqualNode(other) { return this === other; }
    showModal() { this.open = true; }
    close() { this.open = false; this.onclose(); }
  }
  const elements = new Map();
  const select = (name) => {
    if (!elements.has(name)) elements.set(name, new Element());
    return elements.get(name);
  };
  select('#reader').querySelector = select;
  const original = globalThis.fetch;
  t.after(() => {
    delete globalThis.document;
    globalThis.fetch = original;
  });
  globalThis.document = { querySelector: select, createElement: () => new Element() };
  const requests = [];
  let forbidden = false;
  let rows = [];
  globalThis.fetch = async (url, options) => {
    if (url === '/login') {
      assert.equal(options.method, 'POST');
      assert.equal(options.headers.Authorization, 'Bearer ' + 'a'.repeat(64));
      return { ok: true, text: async () => 'b'.repeat(64) };
    }
    requests.push({ url, options });
    if (forbidden) return { status: 403 };
    return { ok: true, json: async () => ({ title: 'Session', rows, more: true }) };
  };
  const { browse, follow, login } = await import('../observatory/web/browse.js');
  const sample = (at, other = 1) => follow([
    { name: 'A', at, status: 'Connected' },
    { name: 'B', at: other, status: 'Connected' },
  ]);
  sample(1);
  assert.ok(await login('a'.repeat(64)));
  browse('A', 'session', 7, null);
  await setImmediate();
  const first = select('section').children;
  sample(1, 2);
  assert.equal(requests.length, 1);
  sample(2);
  sample(3);
  await setImmediate();
  assert.equal(requests.length, 2);
  assert.equal(requests[1].url, '/read/A/session/7/0');
  assert.equal(requests[1].options.headers.Authorization, 'Bearer ' + 'b'.repeat(64));
  assert.equal(select('section').children, first);
  rows = [{ title: 'Assistant', text: 'New message' }];
  sample(4);
  await setImmediate();
  assert.equal(select('section').children[1].children[1].textContent, 'New message');
  select('section').children.at(-1).onclick();
  await setImmediate();
  sample(5);
  assert.equal(requests.length, 4);
  assert.equal(select('.follow').textContent, 'History');
  select('section').children.at(-2).onclick();
  await setImmediate();
  follow(null);
  assert.equal(select('.follow').textContent, 'Reconnecting');
  forbidden = true;
  sample(5);
  await setImmediate();
  assert.equal(select('section').children.length, 0);
  assert.equal(select('.unlock').hidden, false);
  sample(5);
  assert.equal(requests.length, 6);
  select('#reader').close();
  sample(6);
  assert.equal(requests.length, 6);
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

test('the simulated review keeps the PR and recovers without a third launch', async () => {
  const { reviewFrame, reviewStory } = await import('../observatory/web/demo.js');
  const frames = reviewStory.map((_, i) => reviewFrame(i, 100000000));
  const rows = frames.map((frame) => frame.work[0]);
  assert.deepEqual(rows.map((row) => row.attempts), [0, 1, 1, 2, 2, 2, 2]);
  assert.ok(rows.every((row) => row.owner === 'Atenea' && row.pr === 42 && row.issue === 17));
  assert.notEqual(rows[1].head, rows[2].head);
  assert.equal(rows[3].phase, 'blocked');
  assert.equal(rows[4].head, rows[3].head);
  assert.equal(rows[4].phase, 'running');
  assert.equal(frames[5].reconciliation.WorkAcks, 1);
  assert.equal(frames.at(-1).reconciliation.Retired, 1);
});

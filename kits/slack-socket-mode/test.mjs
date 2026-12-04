import test from 'node:test';
import assert from 'node:assert/strict';
import { spawnSync } from 'node:child_process';
import { mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { isAbsolute, join } from 'node:path';
import { fileState, runListener } from './slack-listen.mjs';

// All values are synthetic. Filesystem tests use isolated, cleaned OS temp directories.
// No network, real tokens, or Slack writes.
const env = { SLACK_APP_TOKEN: 'xapp-fixture-secret', SLACK_BOT_TOKEN: 'xoxb-fixture-secret' };
const event = (changes = {}) => ({ type: 'app_mention', channel: 'C1', ts: '110.000001', user: 'UOTHER', text: '<@UBOT> hello', ...changes });
const envelope = (changes = {}) => ({ envelope_id: 'envelope-fixture', type: 'events_api', payload: { event: event() }, ...changes });
const json = (data) => ({ ok: true, status: 200, json: async () => data });

function harness({ saved = { UBOT: { C1: '100', C2: '100' } }, api, connected, send, persistence, bot = 'UBOT', overrides = {} } = {}) {
  const trace = [], calls = [], sockets = [], output = [], errors = [];
  let stored = structuredClone(saved);
  const state = { read: () => structuredClone(stored), write: (value) => { stored = structuredClone(value); } };
  class MockSocket {
    constructor(url) {
      assert.match(url, /^wss:\/\/wss-(primary|backup)\.slack\.com\//);
      sockets.push(this); this.number = sockets.length;
      queueMicrotask(() => {
        this.onopen?.();
        setTimeout(() => { if (!this.closed) connected?.(this, this.number); }, 0);
      });
    }
    emit(value) { if (!this.closed) this.onmessage?.({ data: typeof value === 'string' ? value : JSON.stringify(value) }); }
    send(value) { trace.push('ack'); send?.(value, this); }
    close() { if (!this.closed) { this.closed = true; this.onclose?.(); } }
  }
  const dependencies = {
    env, state: persistence || state, WebSocket: MockSocket, retryMs: 1, ackMs: 1,
    out: (line) => { trace.push('report'); output.push(line); }, err: (line) => errors.push(line),
    fetch: async (url, options) => {
      const method = url.split('/').at(-1), params = Object.fromEntries(options.body);
      calls.push({ method, params, options });
      assert.equal(options.method, 'POST');
      assert.equal(options.redirect, 'error');
      assert.equal(options.headers.Authorization, 'Bearer ' + (method === 'apps.connections.open' ? env.SLACK_APP_TOKEN : env.SLACK_BOT_TOKEN));
      const custom = await api?.(method, params, options);
      if (custom !== undefined) return custom;
      if (method === 'auth.test') return json({ ok: true, user_id: bot, bot_id: 'BBOT' });
      if (method === 'apps.connections.open') return json({ ok: true, url: 'wss://wss-primary.slack.com/link?ticket=fixture-private-ticket' });
      if (method === 'conversations.history') return json({ ok: true, messages: [] });
      throw new Error('unexpected request');
    },
  };
  Object.assign(dependencies, overrides);
  return { trace, calls, sockets, output, errors, dependencies, state: () => stored,
    run: (channels = ['C1'], max = '0.5') => runListener([max, ...channels], dependencies) };
}

test('dispatcher wake-only mode reports a live wake without reading history or cursor state', async () => {
  const h = harness({
    persistence: {
      read() { assert.fail('wake-only must not read durable state'); },
      write() { assert.fail('wake-only must not write durable state'); },
    },
    api(method) { if (method === 'conversations.history') assert.fail('wake-only must not read history'); },
    connected(ws) {
      ws.emit(envelope({ payload: { event: event({ channel: 'C2' }) } }));
      ws.emit(envelope());
    },
    overrides: { env: { ...env, SLACK_LISTENER_WAKE_ONLY: '1' }, now: () => 110000 },
  });
  assert.equal(await h.run(), 0);
  assert.deepEqual(h.output, ['wake']);
  assert.deepEqual(h.calls.map(call => call.method), ['auth.test', 'apps.connections.open']);
  assert.deepEqual(h.trace, ['ack', 'ack', 'report']);
});

test('never connecting is an error, not a healthy idle timeout', async () => {
  const h = harness({
    api: (method) => method === 'apps.connections.open' ? json({ ok: false, error: 'ratelimited' }) : undefined,
    overrides: { retryMs: 1000 },
  });
  assert.equal(await h.run(['C1'], '0.02'), 1);
  assert.deepEqual(h.output, []);
  assert.match(h.errors.at(-1), /deadline.*unhealthy/);
});

test('rapid disconnects exhaust five failures despite successful handshakes', async () => {
  const h = harness({ connected(ws) { ws.close(); } });
  assert.equal(await h.run(['C1'], '0.1'), 1);
  assert.equal(h.sockets.length, 5);
  assert.match(h.errors.at(-1), /5 consecutive failures/);
});

test('a live mention from another bot wakes the listener as context', async () => {
  const h = harness({ connected(ws) { ws.emit(envelope({ payload: { event: event({ bot_id: 'BOTHER' }) } })); } });
  assert.equal(await h.run(['C1'], '0.02'), 0);
  assert.deepEqual(h.trace, ['ack', 'report']);
});

test('transient Slack errors retry at every API stage without leaking unknown errors', async () => {
  for (const method of ['auth.test', 'apps.connections.open', 'conversations.history']) {
    for (const code of ['internal_error', 'service_unavailable', 'request_timeout', 'fatal_error', env.SLACK_BOT_TOKEN]) {
      let failed = false;
      const h = harness({
        api(name) {
          if (name === method && !failed) { failed = true; return json({ ok: false, error: code }); }
        },
        connected(ws) { ws.emit(envelope()); },
        overrides: { delay: async () => {}, random: () => 0 },
      });
      assert.equal(await h.run(), 0, `${method}: ${code === env.SLACK_BOT_TOKEN ? 'unknown' : code}`);
      assert.equal(h.calls.filter(call => call.method === method).length, 2);
      assert.equal(h.output.length, 1);
      assert.doesNotMatch(h.errors.join('\n'), /fixture-secret|fixture-private-ticket/);
    }
  }
});

test('permanent Slack errors and HTTP 4xx except 429 fail without retrying', async () => {
  for (const method of ['auth.test', 'apps.connections.open', 'conversations.history']) {
    for (const response of [
      ...['invalid_auth', 'link_disabled', 'channel_not_found', 'not_in_channel'].map(error => json({ ok: false, error })),
      ...[400, 403, 404].map(status => ({ ok: false, status })),
    ]) {
      const h = harness({ api: name => name === method ? response : undefined, overrides: { delay: async () => {} } });
      assert.equal(await h.run(), 1);
      assert.equal(h.calls.filter(call => call.method === method).length, 1);
      assert.deepEqual(h.output, []);
    }
  }
});

test('own bot_id is ignored even when a live mention has no user', async () => {
  const h = harness({ connected(ws) {
    ws.emit(envelope({ payload: { event: event({ user: undefined, bot_id: 'BBOT' }) } }));
    ws.emit(envelope({ payload: { event: event({ ts: '111', bot_id: 'BOTHER' }) } }));
  } });
  assert.equal(await h.run(), 0);
  assert.deepEqual(h.trace, ['ack', 'ack', 'report']);
  assert.match(h.output[0], /ts=111 .*user=UOTHER /);
});

test('invalid channel IDs are rejected before network or state access', async () => {
  const h = harness();
  assert.equal(await h.run(['DINVALID'], '0.02'), 2);
  assert.equal(h.calls.length, 0);
});

test('missing configuration points to the absolute adjacent README', async () => {
  const h = harness({ overrides: { env: {} } });
  assert.equal(await h.run(), 1);
  const path = h.errors[0].split('see ')[1];
  assert.ok(isAbsolute(path));
  assert.equal(path, new URL('./README.md', import.meta.url).pathname);
});

test('default backoff doubles from one second, adds bounded jitter and caps at 30 seconds', async () => {
  for (const fraction of [0, 0.5, 1]) {
    const waits = [];
    const h = harness({
      api: (method) => method === 'apps.connections.open' ? json({ ok: false, error: 'ratelimited' }) : undefined,
      overrides: { retryMs: 1000, maxFailures: 8, random: () => fraction, delay: async (ms) => { waits.push(ms); } },
    });
    assert.equal(await h.run(), 1);
    assert.deepEqual(waits, [1000, 2000, 4000, 8000, 16000, 30000, 30000].map((base) => Math.min(30000, base + 250 * fraction)));
    assert.equal(h.calls.filter(({ method }) => method === 'apps.connections.open').length, 8);
    assert.match(h.errors.at(-1), /8 consecutive failures \(apps.connections.open ratelimited\)/);
    assert.equal(h.errors.length, 8);
    assert.ok(h.calls.every(({ options }) => options.signal.aborted));
  }
});

test('Retry-After is a minimum for HTTP 429 and Slack ratelimited responses, including HTTP dates', async () => {
  const fixedNow = Date.parse('2026-11-18T12:00:00Z');
  for (const [http, header, minimum] of [
    [true, '42', 42000], [false, '42', 42000],
    [true, 'Wed, 18 Nov 2026 12:00:43 GMT', 43000], [false, 'Wed, 18 Nov 2026 12:00:43 GMT', 43000],
    [true, 'nonsense-fixture-secret', 1000], [false, '-2', 1000],
  ]) {
    const waits = [];
    let opens = 0;
    const h = harness({
      api(method) {
        if (method !== 'apps.connections.open' || ++opens > 1) return;
        return { ...(http ? { ok: false, status: 429 } : json({ ok: false, error: 'ratelimited' })), headers: { get: () => header } };
      },
      connected(ws) { ws.emit(envelope()); },
      overrides: { retryMs: 1000, random: () => 0, now: () => fixedNow, delay: async (ms) => { waits.push(ms); } },
    });
    assert.equal(await h.run(), 0);
    assert.deepEqual(waits, [minimum]);
    assert.doesNotMatch(h.errors.join('\n'), /fixture-secret|Wed,/);
  }
});

test('a long Retry-After cannot overflow the timer or extend the total deadline', async () => {
  const h = harness({ api(method) {
    if (method === 'apps.connections.open') return { ok: false, status: 429, headers: { get: () => '1e30' } };
  } });
  assert.equal(await h.run(['C1'], '0.02'), 1);
  assert.equal(h.calls.filter(({ method }) => method === 'apps.connections.open').length, 1);
  assert.match(h.errors.at(-1), /deadline reached while unhealthy \(apps.connections.open HTTP 429\)/);
});

test('link_disabled is fatal in API and socket disconnect paths and still ACKs the envelope', async () => {
  for (const path of ['api', 'socket']) {
    const h = harness({
      api: (method) => path === 'api' && method === 'apps.connections.open' ? json({ ok: false, error: 'link_disabled' }) : undefined,
      connected(ws) { ws.emit({ type: 'disconnect', reason: 'link_disabled', envelope_id: 'disabled-envelope' }); },
    });
    assert.equal(await h.run(), 1);
    assert.equal(h.calls.filter(({ method }) => method === 'apps.connections.open').length, 1);
    assert.match(h.errors[0], /link_disabled$/);
    assert.equal(h.errors.length, 1);
    assert.deepEqual(h.output, []);
    assert.deepEqual(h.trace, path === 'socket' ? ['ack'] : []);
    assert.ok(h.sockets.every((socket) => socket.closed));
  }
});

test('only a sustained healthy window resets the connection failure budget', async () => {
  let clock = 1000000;
  const waits = [];
  const h = harness({
    connected(ws, number) {
      if (number === 3) clock += 30000;
      ws.close();
    },
    overrides: { now: () => clock, retryMs: 1000, random: () => 0, delay: async (ms) => { waits.push(ms); } },
  });
  assert.equal(await h.run(), 1);
  assert.equal(h.sockets.length, 7);
  assert.deepEqual(waits, [1000, 2000, 1000, 2000, 4000, 8000]);
  assert.match(h.errors.at(-1), /5 consecutive failures/);
});

test('deadline during reconnect or unfinished history is an error and aborts all transports', async () => {
  for (const path of ['reconnect', 'history']) {
    let aborted = false;
    const h = harness({
      connected(ws) { if (path === 'reconnect') ws.close(); },
      api(method, params, options) {
        if (path === 'history' && method === 'conversations.history') return new Promise((resolve, reject) => {
          options.signal.addEventListener('abort', () => { aborted = true; reject(new Error('fixture-private-ticket')); }, { once: true });
        });
      },
      overrides: { retryMs: 1000 },
    });
    assert.equal(await h.run(['C1'], '0.02'), 1);
    assert.deepEqual(h.output, []);
    assert.match(h.errors.at(-1), /deadline reached while unhealthy/);
    assert.ok(h.sockets.every((socket) => socket.closed));
    assert.ok(h.calls.every(({ options }) => options.signal.aborted));
    assert.equal(aborted, path === 'history');
    assert.doesNotMatch(h.errors.join('\n'), /fixture-private-ticket/);
  }
});

test('history bot messages stay filtered while live bot mentions during recovery are ACKed and delivered', async () => {
  let live;
  const h = harness({
    connected(ws) { live = ws; },
    async api(method) {
      if (method !== 'conversations.history') return;
      await new Promise((resolve) => setTimeout(resolve, 5));
      live.emit(envelope({ payload: { event: event({ bot_id: 'BOTHER', ts: '130' }) } }));
      return json({ ok: true, messages: [event({ bot_id: 'BOTHER', ts: '110' }), event({ subtype: 'bot_message', ts: '120' })] });
    },
  });
  assert.equal(await h.run(), 0);
  assert.deepEqual(h.trace, ['ack', 'report']);
  assert.match(h.output[0], /ts=130 /);
  assert.equal(h.state().UBOT.C1, '130');
});

test('a history rate limit closes the socket and reconnects after Retry-After', async () => {
  let histories = 0;
  const waits = [];
  const h = harness({
    api(method) {
      if (method !== 'conversations.history') return;
      return ++histories === 1
        ? { ...json({ ok: false, error: 'ratelimited' }), headers: { get: () => '5' } }
        : json({ ok: true, messages: [event()] });
    },
    overrides: { random: () => 0, delay: async (ms) => { waits.push(ms); } },
  });
  assert.equal(await h.run(), 0);
  assert.deepEqual(waits, [5000]);
  assert.equal(h.sockets.length, 2);
  assert.ok(h.sockets.every((socket) => socket.closed));
});

test('constructor failures are bounded and never print ticket-bearing exceptions', async () => {
  let attempts = 0;
  const h = harness({ overrides: {
    WebSocket: class { constructor() { attempts += 1; throw new Error('wss://fixture/?ticket=fixture-private-ticket'); } },
    delay: async () => {},
  } });
  assert.equal(await h.run(), 1);
  assert.equal(attempts, 5);
  assert.match(h.errors.at(-1), /5 consecutive failures \(websocket constructor_error\)/);
  assert.doesNotMatch(h.errors.join('\n'), /ticket|wss:/);
});

test('disconnect cancels pending report timers before a retry and only the new socket reports', async () => {
  const h = harness({ connected(ws, number) {
    ws.emit(envelope({ payload: { event: event({ ts: number === 1 ? '110' : '120' }) } }));
    if (number === 1) ws.close();
  }, overrides: { ackMs: 10 } });
  assert.equal(await h.run(), 0);
  assert.deepEqual(h.trace, ['ack', 'ack', 'report']);
  assert.match(h.output[0], /ts=120 /);
  assert.equal(h.state().UBOT.C1, '120');
});

test('an ACKed mention awaiting the report grace period cannot become an idle timeout', async () => {
  const h = harness({ connected(ws) { ws.emit(envelope()); }, overrides: { ackMs: 150 } });
  assert.equal(await h.run(['C1'], '0.02'), 0);
  assert.deepEqual(h.trace, ['ack', 'report']);
  assert.match(h.output[0], /^mention /);
});

test('ACK precedes a single clipped report; channel, self, duplicates and malformed packets are filtered', async () => {
  const h = harness({ connected(ws) {
    ws.emit('not json'); ws.emit('null');
    ws.emit(envelope({ payload: { event: event({ channel: 'COTHER' }) } }));
    ws.emit(envelope({ payload: { event: event({ bot_id: 'BSELF', user: 'UBOT' }) } }));
    ws.emit(envelope({ payload: { event: event({ user: 'UBOT' }) } }));
    ws.emit(envelope({ payload: { event: event({ ts: '99' }) } }));
    const mention = envelope({ payload: { event: event({ thread_ts: '105.1', text: 'hello\n' + 'a'.repeat(400) }) } });
    ws.emit(mention); ws.emit(mention);
  } });
  assert.equal(await h.run(), 0);
  assert.deepEqual(h.trace, ['ack', 'ack', 'ack', 'ack', 'ack', 'ack', 'report']);
  assert.equal(h.output.length, 1);
  assert.match(h.output[0], /^mention channel=C1 ts=110.000001 thread=105.1 user=UOTHER text=hello a+$/);
  assert.equal(h.output[0].split('text=')[1].length, 300);
  assert.equal(h.state().UBOT.C1, '110.000001');
});

test('connects before history and ACKs events received during recovery', async () => {
  let live;
  const h = harness({
    connected(ws) { live = ws; },
    async api(method) {
      if (method === 'conversations.history') {
        await new Promise((resolve) => setTimeout(resolve, 5));
        live.emit(envelope());
        return json({ ok: true, messages: [] });
      }
    },
  });
  assert.equal(await h.run(), 0);
  assert.deepEqual(h.calls.map(({ method }) => method), ['auth.test', 'apps.connections.open', 'conversations.history']);
  assert.deepEqual(h.trace, ['ack', 'report']);
});

test('history paginates and delivers oldest mention across pages', async () => {
  const h = harness({ api(method, params) {
    if (method === 'conversations.history') return json(params.cursor
      ? { ok: true, messages: [event({ ts: '110' })], response_metadata: { next_cursor: '' } }
      : { ok: true, messages: [event({ ts: '150' })], has_more: true, response_metadata: { next_cursor: 'page2' } });
  } });
  assert.equal(await h.run(), 0);
  assert.match(h.output[0], /ts=110 /);
  assert.deepEqual(h.calls.filter(({ method }) => method === 'conversations.history').map(({ params }) => params.cursor || ''), ['', 'page2']);
});

test('per-channel cursors preserve an older undelivered mention in another channel on rearm', async () => {
  const h = harness({ api(method, { channel }) {
    if (method === 'conversations.history') return json({ ok: true, messages: [event({ ts: channel === 'C1' ? '150' : '110' })] });
  } });
  assert.equal(await h.run(['C1', 'C2']), 0);
  assert.match(h.output[0], /channel=C2 ts=110 /);
  assert.equal(h.state().UBOT.C1, '100');
  assert.equal(await h.run(['C1', 'C2']), 0);
  assert.match(h.output[1], /channel=C1 ts=150 /);
  assert.equal(h.state().UBOT.C2, '110');
});

test('Slack disconnect reconnects and recovers history again', async () => {
  let histories = 0;
  const h = harness({
    connected(ws, n) { if (n === 1) ws.emit({ type: 'disconnect', reason: 'refresh_requested' }); },
    api(method) {
      if (method === 'conversations.history') return json({ ok: true, messages: ++histories === 2 ? [event()] : [] });
    },
  });
  assert.equal(await h.run(), 0);
  assert.equal(h.sockets.length, 2);
  assert.equal(histories, 2);
});

test('failed ACK reconnects without reporting unacknowledged event', async () => {
  const h = harness({
    connected(ws) { ws.emit(envelope()); },
    send(value, ws) { if (ws.number === 1) throw new Error('fixture-private-ticket'); },
  });
  assert.equal(await h.run(), 0);
  assert.equal(h.sockets.length, 2);
  assert.deepEqual(h.trace, ['ack', 'ack', 'report']);
});

test('deadline covers a hung auth request and aborts transport', async () => {
  let aborted = false;
  const h = harness({ api(method, params, options) {
    return new Promise((resolve, reject) => options.signal.addEventListener('abort', () => { aborted = true; reject(new Error('fixture-private-ticket')); }, { once: true }));
  } });
  assert.equal(await h.run(['C1'], '0.02'), 1);
  assert.equal(aborted, true);
  assert.deepEqual(h.output, []);
  assert.deepEqual(h.errors, ['slack-listen: deadline reached while unhealthy (setup_incomplete)']);
});

test('idle timeout closes the WebSocket', async () => {
  const h = harness();
  assert.equal(await h.run(['C1'], '0.02'), 3);
  assert.equal(h.sockets[0].closed, true);
  assert.deepEqual(h.output, ['timeout']);
});

test('fatal auth, missing history permission and HTTP policy failures are explicit and secret-safe', async () => {
  for (const [method, response, expected] of [
    ['auth.test', json({ ok: false, error: 'invalid_auth' }), /auth.test invalid_auth/],
    ['conversations.history', json({ ok: false, error: 'missing_scope' }), /conversations.history missing_scope/],
    ['apps.connections.open', { ok: false, status: 403 }, /apps.connections.open HTTP 403/],
    ['auth.test', json({ ok: false, error: env.SLACK_BOT_TOKEN }), /auth.test slack_api_error/],
  ]) {
    const h = harness({ api: (name) => name === method ? response : undefined });
    assert.equal(await h.run(), 1);
    assert.match(h.errors.join('\n'), expected);
    assert.doesNotMatch(h.errors.join('\n'), /fixture-secret|fixture-private-ticket/);
  }
});

test('transport errors and signed URL validation never disclose exceptions or tickets', async () => {
  for (const api of [
    () => { throw new Error(env.SLACK_APP_TOKEN + ' wss://wss-primary.slack.com/?ticket=fixture-private-ticket'); },
    (method) => method === 'apps.connections.open' ? json({ ok: true, url: 'wss://evil.example/?ticket=fixture-private-ticket' }) : undefined,
  ]) {
    const h = harness({ api });
    assert.equal(await h.run(), 1);
    assert.doesNotMatch([...h.errors, ...h.output].join('\n'), /fixture-secret|fixture-private-ticket|evil.example/);
    assert.equal(h.sockets.length, 0);
  }
});

test('transient connection-open failure retries inside the same deadline', async () => {
  let opens = 0;
  const h = harness({
    api(method) { if (method === 'apps.connections.open' && ++opens === 1) throw new Error('fixture-private-ticket'); },
    connected(ws) { ws.emit(envelope()); },
  });
  assert.equal(await h.run(), 0);
  assert.equal(opens, 2);
  assert.equal(h.errors.length, 1);
  assert.match(h.errors[0], /^slack-listen: apps.connections.open transport_or_response_error; retry 1\/5 in 2ms$/);
});

test('incomplete history pagination fails instead of silently skipping pages', async () => {
  for (const response of [
    { ok: true, messages: [], has_more: true },
    { ok: true, messages: [], response_metadata: { next_cursor: 'repeated' } },
  ]) {
    const h = harness({ api: (method) => method === 'conversations.history' ? json(response) : undefined });
    assert.equal(await h.run(), 1);
    assert.match(h.errors[0], /conversations.history incomplete_pagination/);
    assert.equal(h.state().UBOT.C1, '100');
  }
});

test('text redacts both credentials, other Slack tokens, and signed socket URLs', async () => {
  const h = harness({ connected(ws) { ws.emit(envelope({ payload: { event: event({ text: `${env.SLACK_APP_TOKEN} ${env.SLACK_BOT_TOKEN} xapp-other-secret wss://wss-primary.slack.com/?ticket=fixture-private-ticket` }) } })); } });
  assert.equal(await h.run(), 0);
  assert.match(h.output[0], /text=\[redacted\] \[redacted\] \[redacted\] \[redacted\]$/);
});

test('first-run cursors are separate for each bot and channel; corrupt state fails safely', async () => {
  const h = harness({ saved: { UANOTHERBOT: { C1: '900' } } });
  assert.equal(await h.run(['C1', 'C2'], '0.02'), 3);
  assert.equal(h.state().UANOTHERBOT.C1, '900');
  assert.ok(Number(h.state().UBOT.C1) < Date.now() / 1000 - 590);
  assert.ok(h.state().UBOT.C2);
  const invalid = harness({ saved: { UBOT: { C1: 'malformed' } } });
  assert.equal(await invalid.run(), 1);
  assert.equal(invalid.errors[0], 'slack-listen: state or runtime failure');
});

test('listener CLI preflight needs no network and writes no state', () => {
  const child = spawnSync(process.execPath, ['slack-listen.mjs', '10', 'C1'], { cwd: new URL('.', import.meta.url), env: {}, encoding: 'utf8' });
  assert.equal(child.status, 1);
  assert.match(child.stderr, /missing SLACK_APP_TOKEN or SLACK_BOT_TOKEN/);
  assert.equal(child.stdout, '');
  const usage = spawnSync(process.execPath, ['slack-listen.mjs', '-1', 'C1'], { cwd: new URL('.', import.meta.url), env: {}, encoding: 'utf8' });
  assert.equal(usage.status, 2);
  assert.match(usage.stderr, /^usage: slack-listen.mjs /);
});

for (const value of [null, false, 0, '']) {
  test(`filesystem state rejects falsy JSON ${JSON.stringify(value)} without overwriting it`, async (t) => {
    const root = mkdtempSync(join(tmpdir(), 'slack-listener-corrupt-'));
    t.after(() => rmSync(root, { recursive: true, force: true }));
    const directory = join(root, 'software-factory', 'slack-listen.v3');
    mkdirSync(directory, { recursive: true });
    const path = join(directory, 'UBOT.json');
    const original = JSON.stringify(value) + '\n';
    writeFileSync(path, original);
    const h = harness({ persistence: fileState({ XDG_STATE_HOME: root }) });
    assert.equal(await h.run(), 1);
    assert.equal(h.errors[0], 'slack-listen: state or runtime failure');
    assert.equal(readFileSync(path, 'utf8'), original);
  });
}

for (const initialized of [true, false]) {
  test(`filesystem cursors retain concurrent distinct-app deliveries (${initialized ? 'existing cursors' : 'first initialization'})`, async (t) => {
    const root = mkdtempSync(join(tmpdir(), 'slack-listener-state-'));
    t.after(() => rmSync(root, { recursive: true, force: true }));
    const sharedEnv = { XDG_STATE_HOME: root };
    const stateA = fileState(sharedEnv), stateB = fileState(sharedEnv);
    if (initialized) {
      const saved = { UA: { C1: '100' }, UB: { C1: '200' } };
      stateA.write(saved, 'UA');
      stateB.write(saved, 'UB');
    }
    const mentions = initialized ? ['110', '210'] : [String(Date.now() / 1000), String(Date.now() / 1000 + 1)];
    let readyA, readyB;
    const socketA = new Promise((resolve) => { readyA = resolve; });
    const socketB = new Promise((resolve) => { readyB = resolve; });
    const a = harness({ bot: 'UA', persistence: stateA, connected: readyA });
    const b = harness({ bot: 'UB', persistence: stateB, connected: readyB });
    // Both listeners have read and initialized state before either delivery advances it.
    const runA = a.run();
    const runB = b.run();
    const [wsA, wsB] = await Promise.all([socketA, socketB]);
    const initialB = stateB.read('UB').UB.C1;
    wsA.emit(envelope({ payload: { event: event({ ts: mentions[0], text: '<@UA> first' }) } }));
    assert.equal(await runA, 0);
    assert.equal(stateB.read('UB').UB.C1, initialB);
    wsB.emit(envelope({ payload: { event: event({ ts: mentions[1], text: '<@UB> second' }) } }));
    assert.equal(await runB, 0);
    assert.equal(stateA.read('UA').UA.C1, mentions[0]);
    assert.equal(stateB.read('UB').UB.C1, mentions[1]);
  });
}

test('a configured private channel can deliver a Socket Mode mention', async () => {
  const h = harness({
    saved: { UBOT: { GEXAMPLE: '100' } },
    connected(ws) {
      ws.emit(envelope({ payload: { event: event({ channel: 'GEXAMPLE' }) } }));
    },
  });
  assert.equal(await h.run(['GEXAMPLE']), 0);
  assert.match(h.output[0], /channel=GEXAMPLE /);
});

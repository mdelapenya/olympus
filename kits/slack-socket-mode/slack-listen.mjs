#!/usr/bin/env node
// One session-owned Slack wake command. No daemon, routing, or Slack writes beyond ACKs.
import { mkdirSync, readFileSync, renameSync, writeFileSync } from 'node:fs';
import { homedir } from 'node:os';
import { dirname, join } from 'node:path';
import { fileURLToPath, pathToFileURL } from 'node:url';

const validTs = (ts) => typeof ts === 'string' && /^\d+(\.\d+)?$/.test(ts);
const authErrors = new Set(['invalid_auth', 'not_authed', 'token_revoked', 'account_inactive', 'missing_scope', 'not_allowed_token_type', 'link_disabled']);
const fatalErrors = new Set([...authErrors, 'channel_not_found', 'not_in_channel']);
const publicErrors = new Set([...fatalErrors, 'ratelimited', 'restricted_action', 'request_timeout', 'internal_error', 'service_unavailable', 'fatal_error']);
const socketHosts = new Set(['wss-primary.slack.com', 'wss-backup.slack.com']);

export function fileState(env = process.env) {
  const directory = join(env.XDG_STATE_HOME || join(homedir(), '.local/state'), 'software-factory', 'slack-listen.v3');
  const pathFor = (bot) => {
    if (!/^U[A-Z0-9]+$/.test(bot || '')) throw new Error('state');
    return join(directory, `${bot}.json`);
  };
  return {
    read(bot) {
      const path = pathFor(bot);
      try { return { [bot]: JSON.parse(readFileSync(path, 'utf8')) }; }
      catch (error) { if (error.code === 'ENOENT') return {}; throw new Error('state'); }
    },
    write(value, bot) {
      // One receiver per app owns this file; distinct bots never replace each other's state.
      const path = pathFor(bot);
      mkdirSync(dirname(path), { recursive: true, mode: 0o700 });
      const temporary = `${path}.${process.pid}.tmp`;
      writeFileSync(temporary, JSON.stringify(value[bot]) + '\n', { mode: 0o600 });
      renameSync(temporary, path);
    },
  };
}

// Transports/state are injectable so offline tests exercise the actual event loop.
export async function runListener(args, {
  env = process.env, fetch = globalThis.fetch, WebSocket = globalThis.WebSocket,
  state = fileState(env), out = (line) => console.log(line), err = (line) => console.error(line),
  retryMs = 1000, retryMaxMs = 30000, maxFailures = 5, healthyMs = 30000,
  ackMs = 150, random = Math.random, now = Date.now, delay,
} = {}) {
  const [maxArg, ...requestedChannels] = args;
  const max = Number(maxArg);
  if (!Number.isFinite(max) || max <= 0 || max > 7200 || !requestedChannels.length || requestedChannels.some((ch) => !/^[CG][A-Z0-9]+$/.test(ch))) {
    err('usage: slack-listen.mjs <seconds: >0..7200> <channel-id>...'); return 2;
  }
  const appToken = env.SLACK_APP_TOKEN, botToken = env.SLACK_BOT_TOKEN;
  if (!appToken || !botToken) { err(`slack-listen: missing SLACK_APP_TOKEN or SLACK_BOT_TOKEN; see ${fileURLToPath(new URL('./README.md', import.meta.url))}`); return 1; }
  if (typeof fetch !== 'function' || typeof WebSocket !== 'function') { err('slack-listen: requires Node 22+ with fetch and WebSocket'); return 1; }
  // The dispatcher uses live wake signals while its registry read is unavailable.
  const wakeOnly = env.SLACK_LISTENER_WAKE_ONLY === '1';
  const channels = [...new Set(requestedChannels)];
  const controller = new AbortController();
  const { signal } = controller;
  let socket, ackTimer, timeoutTimer, finish, reportPending;
  const result = new Promise((resolve) => { finish = resolve; });
  let finished = false, healthy = false, failures = 0, lastFailure = 'setup_incomplete';
  const stop = (code, line, error = false) => {
    if (finished) return;
    finished = true;
    if (line) (error ? err : out)(line);
    finish(code);
    controller.abort();
    clearTimeout(ackTimer);
    reportPending = undefined;
    clearTimeout(timeoutTimer);
    try { socket?.close(); } catch { /* Never print transport errors or the ticket URL. */ }
  };
  timeoutTimer = setTimeout(() => {
    // ACK has already been sent; the reporting grace period must not hide a received mention.
    if (healthy && reportPending) reportPending();
    if (finished) return;
    if (healthy) stop(3, 'timeout');
    else stop(1, `slack-listen: deadline reached while unhealthy (${lastFailure})`, true);
  }, max * 1000);
  const retryAfter = (response) => {
    const value = response?.headers?.get?.('retry-after');
    if (typeof value !== 'string' || !value.trim()) return 0;
    const seconds = Number(value);
    const milliseconds = Number.isFinite(seconds) ? seconds * 1000 : Date.parse(value) - now();
    return Number.isFinite(milliseconds) && milliseconds > 0 ? milliseconds : 0;
  };
  const failure = (method, reason, response) => Object.assign(new Error(`${method} ${reason}`), {
    retryAfterMs: retryAfter(response),
    retryable: !fatalErrors.has(reason) && !/^HTTP 4(?!29)\d{2}$/.test(reason),
  });
  const api = async (method, token, params = {}) => {
    let response, data;
    try {
      response = await fetch('https://slack.com/api/' + method, {
        method: 'POST', redirect: 'error', signal,
        headers: { Authorization: 'Bearer ' + token, 'Content-Type': 'application/x-www-form-urlencoded' },
        body: new URLSearchParams(params),
      });
      if (!response.ok) throw new Error('http');
      data = await response.json();
      if (!data || typeof data.ok !== 'boolean') throw new Error('response');
    } catch {
      const status = Number.isInteger(response?.status) && response.status >= 100 && response.status <= 599 ? response.status : 0;
      throw failure(method, status && !response.ok ? 'HTTP ' + status : 'transport_or_response_error', response);
    }
    if (!data.ok) throw failure(method, publicErrors.has(data.error) ? data.error : 'slack_api_error', response);
    return data;
  };
  const pause = (milliseconds) => new Promise((resolve, reject) => {
    if (signal.aborted) return resolve();
    let timer;
    const cleanup = () => { clearTimeout(timer); signal.removeEventListener('abort', done); };
    const done = () => { cleanup(); resolve(); };
    signal.addEventListener('abort', done, { once: true });
    if (delay) Promise.resolve().then(() => delay(milliseconds, signal)).then(done, (error) => { cleanup(); reject(error); });
    // A Retry-After longer than this run must wait for the deadline, never overflow Node's timer.
    else timer = setTimeout(done, Math.min(milliseconds, max * 1000));
  });
  const retry = async (error) => {
    if (signal.aborted) return;
    healthy = false;
    lastFailure = error.message;
    failures += 1;
    if (failures >= maxFailures) {
      stop(1, `slack-listen: ${failures} consecutive failures (${lastFailure})`, true);
      return;
    }
    const base = Math.min(retryMaxMs, retryMs * 2 ** Math.min(failures - 1, 30));
    const jitter = Math.min(250, base / 4) * Math.max(0, Math.min(1, random()));
    const milliseconds = Math.max(Math.min(retryMaxMs, base + jitter), error.retryAfterMs || 0);
    err(`slack-listen: ${lastFailure}; retry ${failures}/${maxFailures} in ${Math.ceil(milliseconds)}ms`);
    await pause(milliseconds);
  };
  const redact = (text) => {
    let value = String(text || '');
    for (const token of [appToken, botToken]) value = value.replaceAll(token, '[redacted]');
    return value.replace(/\b(?:xapp|xox[baprs])-\S+|sbx-cs-\S+|wss:\/\/\S+/g, '[redacted]').replace(/[\s\x00-\x1f\x7f]+/g, ' ').slice(0, 300);
  };
  const work = async () => {
    let me;
    while (!signal.aborted) {
      try { me = await api('auth.test', botToken); break; }
      catch (error) {
        if (!error.retryable) throw error;
        await retry(error);
      }
    }
    if (signal.aborted) return;
    if (!/^U[A-Z0-9]+$/.test(me.user_id || '')) throw new Error('auth.test invalid_bot_identity');
    const mention = `<@${me.user_id}>`;
    const saved = wakeOnly ? {} : state.read(me.user_id);
    if (!saved || typeof saved !== 'object' || Array.isArray(saved)) throw new Error('state');
    const cursors = saved[me.user_id] === undefined ? {} : saved[me.user_id];
    if (!cursors || typeof cursors !== 'object' || Array.isArray(cursors)) throw new Error('state');
    for (const ch of channels) {
      if (cursors[ch] !== undefined && !validTs(cursors[ch])) throw new Error('state');
      cursors[ch] ||= String(now() / 1000 - 600);
    }
    saved[me.user_id] = cursors;
    if (!wakeOnly) state.write(saved, me.user_id);
    const eligible = (event) => event && channels.includes(event.channel) && validTs(event.ts) &&
      Number(event.ts) > Number(cursors[event.channel]) && event.user !== me.user_id &&
      (!me.bot_id || event.bot_id !== me.bot_id);
    const report = (event) => {
      if (finished || !eligible(event)) return;
      cursors[event.channel] = event.ts;
      if (wakeOnly) { stop(0, 'wake'); return; }
      state.write(saved, me.user_id);
      stop(0, `mention channel=${event.channel} ts=${event.ts} thread=${validTs(event.thread_ts) ? event.thread_ts : event.ts} user=${/^[UW][A-Z0-9]+$/.test(event.user || '') ? event.user : '?'} text=${redact(event.text)}`);
    };
    const scheduleReport = (event) => {
      reportPending = () => { try { report(event); } catch { stop(1, 'slack-listen: state write failed', true); } };
      ackTimer = setTimeout(reportPending, ackMs);
    };
    const history = async () => {
      const hits = [];
      const latest = String(now() / 1000);
      for (const channel of channels) {
        let cursor = '';
        const visited = new Set();
        do {
          const page = await api('conversations.history', botToken, { channel, oldest: cursors[channel], latest, limit: '200', ...(cursor ? { cursor } : {}) });
          if (signal.aborted) return [];
          if (!Array.isArray(page.messages)) throw new Error('conversations.history invalid_messages');
          for (const message of page.messages) {
            const event = { ...message, channel };
            if (eligible(event) && !event.bot_id && event.subtype !== 'bot_message' && String(message.text || '').includes(mention)) hits.push(event);
          }
          cursor = page.response_metadata?.next_cursor?.trim() || '';
          if ((page.has_more && !cursor) || (cursor && visited.has(cursor))) throw new Error('conversations.history incomplete_pagination');
          if (cursor) visited.add(cursor);
        } while (cursor && !signal.aborted);
      }
      return hits;
    };
    while (!signal.aborted) {
      let opened;
      try { opened = await api('apps.connections.open', appToken); }
      catch (error) {
        if (!error.retryable) throw error;
        await retry(error); continue;
      }
      if (signal.aborted) return;
      let url;
      try { url = new URL(opened.url); } catch { throw new Error('apps.connections.open invalid_socket_url'); }
      if (url.protocol !== 'wss:' || !socketHosts.has(url.hostname) || url.username || url.password || (url.port && url.port !== '443')) throw new Error('apps.connections.open invalid_socket_url');
      const disconnect = await new Promise((resolve) => {
        let closed = false, recovering = true, healthySince;
        const pending = [];
        let current;
        const close = (error = new Error('websocket disconnected')) => {
          if (closed) return;
          closed = true;
          if (healthySince !== undefined && now() - healthySince >= healthyMs) failures = 0;
          healthy = false;
          lastFailure = error.message;
          signal.removeEventListener('abort', abort);
          clearTimeout(ackTimer);
          ackTimer = undefined;
          reportPending = undefined;
          try { current?.close(); } catch { /* Signed URL must not reach stderr. */ }
          resolve(error);
        };
        const abort = () => close();
        try { current = socket = new WebSocket(url.href); } catch { close(new Error('websocket constructor_error')); return; }
        signal.addEventListener('abort', abort, { once: true });
        current.onclose = () => close();
        current.onerror = () => close(new Error('websocket transport_error'));
        current.onmessage = ({ data }) => {
          if (closed || finished) return;
          let envelope;
          try { envelope = JSON.parse(data); } catch { return; }
          if (!envelope || typeof envelope !== 'object') return;
          try {
            if (envelope.envelope_id) current.send(JSON.stringify({ envelope_id: envelope.envelope_id }));
          } catch { close(); return; }
          if (envelope.type === 'disconnect') {
            close(Object.assign(new Error(envelope.reason === 'link_disabled' ? 'websocket link_disabled' : 'websocket disconnected'), { fatal: envelope.reason === 'link_disabled' }));
            return;
          }
          const event = envelope.type === 'events_api' && envelope.payload?.event;
          if (event?.type !== 'app_mention' || !eligible(event)) return;
          if (recovering) pending.push(event);
          else if (!ackTimer) scheduleReport(event);
        };
        current.onopen = async () => {
          if (closed || finished) return;
          try {
            const hits = wakeOnly ? [] : await history();
            if (closed || finished) return;
            const candidates = [...hits, ...pending].filter(eligible).sort((a, b) => Number(a.ts) - Number(b.ts));
            recovering = false;
            healthy = true;
            healthySince = now();
            if (candidates.length) scheduleReport(candidates[0]);
          } catch (error) { if (!closed && !finished) close(Object.assign(error, { fatal: !error.retryable })); }
        };
      });
      if (disconnect.fatal) throw disconnect;
      await retry(disconnect);
    }
  };
  work().catch((error) => {
    const message = /^(auth.test|conversations.history|apps.connections.open|websocket) [a-z_]+$|^(auth.test|conversations.history|apps.connections.open) HTTP \d{3}$/.test(error.message) ? error.message : 'state or runtime failure';
    stop(1, 'slack-listen: ' + message, true);
  });
  return result;
}

export async function main(args = process.argv.slice(2)) {
  process.exitCode = await runListener(args);
}
if (process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href) await main();

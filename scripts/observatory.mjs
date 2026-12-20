import { createServer } from 'node:http';
import { readFile } from 'node:fs/promises';
import { resolve } from 'node:path';
import { collector } from '../observatory/collector.mjs';

import { soul, portrait } from '../observatory/soul.mjs';

const [mode, file, profilesFlag, profilesRoot] = process.argv.slice(2);
const profiles =
  mode === '--mapping'
    ? profilesFlag === '--profiles'
      ? profilesRoot
      : null
    : mode === '--demo'
      ? null
      : mode;
let members = new Set();
if (!mode || (mode === '--mapping' && !file)) {
  console.error(
    'Usage: node scripts/observatory.mjs <team-root> | --mapping <private.json> [--profiles <team-root>] | --demo',
  );
  process.exit(1);
}
const assets = new Map();
for (const [path, type] of Object.entries({
  'index.html': 'text/html',
  'app.js': 'text/javascript',
  'style.css': 'text/css',
  'islands.png': 'image/png',
  'sky.png': 'image/png',
})) {
  assets.set('/' + path, [type, await readFile(new URL('../observatory/web/' + path, import.meta.url))]);
}
const clients = new Set();
let latest = '';
function publish(snapshot) {
  members = new Set(snapshot.agents.map((a) => a.name));
  latest = 'data: ' + JSON.stringify(snapshot) + '\n\n';
  for (const client of clients) if (!client.write(latest)) client.destroy();
}
const server = createServer(async (req, res) => {
  const host = req.headers.host;
  const port = server.address().port;
  res.setHeader(
    'Content-Security-Policy',
    "default-src 'self'; frame-ancestors 'none'; base-uri 'none'",
  );
  res.setHeader('X-Content-Type-Options', 'nosniff');
  res.setHeader('Cache-Control', 'no-store');
  if (
    req.method !== 'GET' ||
    (host !== '127.0.0.1:' + port && host !== 'localhost:' + port) ||
    (req.headers.origin && req.headers.origin !== 'http://' + host) ||
    (req.headers['sec-fetch-site'] === 'cross-site' && req.url !== '/')
  )
    return res.writeHead(403).end();
  const profile = /^\/(soul|portrait)\/([^/]+)$/.exec(req.url);
  if (profile) {
    const [, kind, name] = profile;
    if (!members.has(name) || req.headers['sec-fetch-site'] !== 'same-origin')
      return res.writeHead(404).end();
    const image = kind === 'portrait';
    const content = await (image ? portrait : soul)(profiles, name);
    if (!content || !members.has(name)) return res.writeHead(404).end();
    res.writeHead(200, { 'Content-Type': image ? 'image/png' : 'text/plain; charset=utf-8' });
    return res.end(content);
  }
  if (req.url === '/events') {
    res.writeHead(200, { 'Content-Type': 'text/event-stream' });
    clients.add(res);
    res.on('close', () => clients.delete(res));
    return res.write(latest || ': starting\n\n');
  }
  const asset = assets.get(req.url === '/' ? '/index.html' : req.url);
  if (!asset) return res.writeHead(404).end();
  res.writeHead(200, { 'Content-Type': asset[0] });
  res.end(asset[1]);
});
server.listen(Number(process.env.PORT ?? 7777), '127.0.0.1', () => {
  console.log('Olympus Observatory · http://127.0.0.1:' + server.address().port);
  if (mode !== '--demo') {
    collector({ root: resolve(mode), mapping: mode === '--mapping' && resolve(file), publish });
    return;
  }
  const agents = ['Luna', 'Iris', 'Atlas', 'Helios', 'Lyra'].map((name, art) => ({
    name,
    art,
    source: 'Demo',
    checked: 2,
    total: 2,
    files: art,
    status: 'Connected',
  }));
  const events = [];
  let id = 0;
  function simulate() {
    const at = Date.now();
    for (const agent of agents) agent.at = at;
    const agent = agents[id % agents.length];
    agent.files = agent.files ? 0 : 2;
    events.unshift({
      name: agent.name,
      at,
      id: ++id,
      kind: agent.files ? 'Workspace edited' : 'Local commit',
    });
    publish({ demo: true, agents, events: events.slice(0, 60), period: 5000 });
    events.length = Math.min(events.length, 60);
  }
  simulate();
  setInterval(simulate, 5000);
});

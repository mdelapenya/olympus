import { randomBytes, timingSafeEqual } from 'node:crypto';
import { writeFile, stat } from 'node:fs/promises';
import { createServer } from 'node:http';
import { readFile } from 'node:fs/promises';
import { resolve } from 'node:path';
import { collector, readActivity } from '../observatory/collector.mjs';

import { sameLogin } from '../observatory/local-reader.mjs';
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
const keyFile = mode === '--mapping' && process.env.OLYMPUS_READER_KEY_FILE;
const macReader = !!keyFile && process.platform === 'darwin' && process.env.OLYMPUS_MAC_READER === '1';
let secret;
if (keyFile) {
  try {
    await writeFile(keyFile, randomBytes(32).toString('hex'), { flag: 'wx', mode: 0o600 });
  } catch (error) {
    if (error.code !== 'EEXIST') throw error;
  }
  if ((await stat(keyFile)).mode & 0o077) throw Error('Reader key must be owner-only');
  secret = (await readFile(keyFile, 'utf8')).trim();
  if (!/^[a-f0-9]{64}$/.test(secret)) throw Error('Invalid reader key');
}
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
  'demo.js': 'text/javascript',
  'browse.js': 'text/javascript',
  'app.js': 'text/javascript',
  'style.css': 'text/css',
  'islands.png': 'image/png',
  'sky.png': 'image/png',
})) {
  assets.set('/' + path, [type, await readFile(new URL('../observatory/web/' + path, import.meta.url))]);
}
if (mode === '--demo') {
  const html = assets.get('/index.html');
  html[1] = Buffer.from(html[1].toString().replace('<html lang="en">', '<html lang="en" data-demo>'));
}
const clients = new Set();
let latest = '';
function publish(snapshot) {
  members = new Set(snapshot.agents.map((a) => a.name));
  latest = 'data: ' + JSON.stringify({ ...snapshot, reader: !!secret, macReader }) + '\n\n';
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
  if (req.url.startsWith('/read/')) {
    const match = /^\/read\/([A-Za-z0-9_-]+)\/([a-z]+)\/(\d+)\/(\d+)$/.exec(req.url);
    const auth = Buffer.from(req.headers.authorization || '');
    const expected = Buffer.from('Bearer ' + secret);
    if (!secret || !match || req.headers['sec-fetch-site'] !== 'same-origin' || !members.has(match[1]))
      return res.writeHead(403).end();
    const authenticated = auth.length === expected.length && timingSafeEqual(auth, expected);
    if (
      !authenticated &&
      !(
        macReader &&
        !auth.length &&
        req.headers['x-olympus-reader'] === 'local' &&
        (await sameLogin(req.socket))
      )
    ) {
      return res.writeHead(403).end();
    }
    try {
      const data = await readActivity(file, match[1], match[2], Number(match[3]), Number(match[4]));
      res.writeHead(200, { 'Content-Type': 'application/json' });
      return res.end(JSON.stringify(data));
    } catch {
      return res.writeHead(404).end();
    }
  }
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
});

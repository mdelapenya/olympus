import { randomBytes } from 'node:crypto';
import { mkdirSync, readFileSync, writeFileSync, existsSync, linkSync, lstatSync, renameSync, rmdirSync, unlinkSync } from 'node:fs';
import { createServer } from 'node:http';
import { join } from 'node:path';
import { checkPrivateFile } from '../../github/provider.mjs';
import { factoryRoot, privateCredentialDirectory, privateInput } from './enrollment.mjs';

export function githubManifest(plan, callback) {
  const template = JSON.parse(readFileSync(join(factoryRoot, 'github/manifests/example.json'), 'utf8'));
  const repoURL = 'https://github.com/' + plan.repository;
  return { ...template, name: plan.githubApp, url: repoURL, hook_attributes: { url: repoURL, active: false },
    redirect_url: callback };
}

function provisionDirectory(plan, directory) {
  const credentials = privateCredentialDirectory(directory, plan);
  const state = join(credentials, plan.name + '-apps');
  try { mkdirSync(state, { mode: 0o700 }); }
  catch (error) { if (error.code !== 'EEXIST') throw error; }
  if (privateCredentialDirectory(state, plan) !== state) throw new Error('Provisioning state must use a regular directory.');
  return state;
}

function store(path, value) {
  writeFileSync(path, value, { mode: 0o600, flag: 'wx' });
}

function saved(path) {
  checkPrivateFile(path);
  return JSON.parse(readFileSync(path, 'utf8'));
}

async function lock(state, platform, work) {
  const path = join(state, platform + '.lock');
  try { mkdirSync(path, { mode: 0o700 }); }
  catch { throw new Error('App provisioning is locked. Inspect the active operator session before clearing the lock.'); }
  try { return await work(); }
  finally { rmdirSync(path); }
}

export async function provisionGitHub(plan, directory, announce = console.log, request = fetch) {
  const stateDir = provisionDirectory(plan, directory);
  return lock(stateDir, 'github', () => registerGitHub(plan, stateDir, announce, request));
}

async function registerGitHub(plan, stateDir, announce, request) {
  const key = join(stateDir, 'github.pem');
  const metadata = join(stateDir, 'github.json');
  if (existsSync(metadata)) {
    const app = saved(metadata);
    checkPrivateFile(key);
    if (app.slug !== plan.githubApp || app.repository !== plan.repository) throw new Error('GitHub enrollment does not match the saved app.');
    return app;
  }
  if (existsSync(key)) throw new Error('A GitHub key exists without app metadata. Inspect the incomplete registration.');
  const nonce = randomBytes(32).toString('hex');
  let base;
  let handled = false;
  let finish;
  let fail;
  const result = new Promise((resolve, reject) => { finish = resolve; fail = reject; });
  const server = createServer(async (req, res) => {
    res.setHeader('Cache-Control', 'no-store');
    res.setHeader('Referrer-Policy', 'no-referrer');
    res.setHeader('X-Content-Type-Options', 'nosniff');
    if (req.method !== 'GET' || req.headers.host !== new URL(base).host || !URL.canParse(req.url, base)) {
      res.writeHead(404).end();
      return;
    }
    const address = new URL(req.url, base);
    if (address.origin !== base || address.searchParams.get('state') !== nonce) {
      res.writeHead(404).end();
      return;
    }
    if (address.pathname === '/start') {
      const action = new URL('/organizations/' + plan.organization + '/settings/apps/new', 'https://github.com');
      action.searchParams.set('state', nonce);
      const manifest = JSON.stringify(githubManifest(plan, base + '/callback')).replaceAll('&', '&amp;')
        .replaceAll('"', '&quot;').replaceAll('<', '&lt;').replaceAll('>', '&gt;');
      res.writeHead(200, { 'Content-Type': 'text/html; charset=utf-8' }).end(
        '<!doctype html><title>Register GitHub App</title><form method="post" action="' +
        action.href + '"><input type="hidden" name="manifest" value="' + manifest +
        '"><button>Register GitHub App</button></form>');
      return;
    }
    const code = address.searchParams.get('code');
    if (address.pathname !== '/callback' || handled || !code || !/^[A-Za-z0-9_-]+$/.test(code)) {
      res.writeHead(404).end();
      return;
    }
    handled = true;
    try {
      const response = await request('https://api.github.com/app-manifests/' + code + '/conversions', {
        method: 'POST', redirect: 'error', signal: AbortSignal.timeout(15000),
        headers: { Accept: 'application/vnd.github+json', 'User-Agent': 'olympus' },
      });
      if (!response.ok) throw new Error('GitHub rejected the manifest exchange.');
      const reply = await response.json();
      if (reply.slug !== plan.githubApp || reply.owner?.login?.toLowerCase() !== plan.organization.toLowerCase() ||
          !Number.isSafeInteger(reply.id) || reply.id <= 0 ||
          typeof reply.pem !== 'string' || !/^-----BEGIN (RSA )?PRIVATE KEY-----/.test(reply.pem)) {
        throw new Error('GitHub returned an unexpected app or invalid signing key.');
      }
      const app = { appId: reply.id, slug: reply.slug, repository: plan.repository };
      store(key, reply.pem);
      store(metadata, JSON.stringify(app) + '\n');
      res.writeHead(200, { 'Content-Type': 'text/plain; charset=utf-8' }).end('GitHub App registered. Return to the CLI to install it.');
      finish(app);
    } catch (error) {
      res.writeHead(502).end('GitHub App registration failed. Check the CLI.');
      fail(new Error('GitHub registration did not finish. Check app settings before retrying.'));
    }
  });
  const timer = setTimeout(() => fail(new Error('GitHub approval timed out. Check app settings before retrying.')), 600_000);
  try {
    await new Promise((resolve, reject) => {
      server.once('error', reject);
      server.listen(0, '127.0.0.1', resolve);
    });
    base = 'http://127.0.0.1:' + server.address().port;
    announce(base + '/start?state=' + nonce);
    return await result;
  } finally {
    clearTimeout(timer);
    server.closeIdleConnections();
    server.close();
  }
}

export async function provisionSlack(plan, directory, configFile, request = fetch) {
  const state = provisionDirectory(plan, directory);
  return lock(state, 'slack', () => registerSlack(plan, state, configFile, request));
}

async function registerSlack(plan, state, configFile, request) {
  const file = join(state, 'slack.json');
  if (existsSync(file)) {
    const app = saved(file);
    if (app.workspace !== plan.slackWorkspace || app.repository !== plan.repository) throw new Error('Slack enrollment does not match the saved app.');
    return app;
  }
  const pending = join(state, 'slack.pending.json');
  let marker;
  try { marker = lstatSync(pending); }
  catch (error) { if (error.code !== 'ENOENT') throw error; }
  if (marker) {
    let appId;
    try {
      if (marker.isFile() && marker.size <= 256 * 1024) appId = saved(pending)?.appId;
    } catch {
      // Invalid pending state still blocks another Slack create request.
    }
    throw slackReconciliationError(appId);
  }
  if (!configFile) return undefined;
  const tokenPath = privateInput(configFile, [plan.root, plan.workspace, factoryRoot]);
  const headers = { Authorization: 'Bearer ' + readFileSync(tokenPath, 'utf8').trim(), 'Content-Type': 'application/json' };
  const body = JSON.stringify({ manifest: JSON.stringify(plan.slackManifest) });
  const app = { appId: '', workspace: plan.slackWorkspace, repository: plan.repository };
  try { store(pending, JSON.stringify(app) + '\n'); }
  catch { throw new Error('Could not save pending Slack registration.'); }
  let response, reply;
  try {
    response = await request('https://slack.com/api/apps.manifest.create', {
      method: 'POST', redirect: 'error', signal: AbortSignal.timeout(15000), headers, body,
    });
    reply = await response.json();
  } catch {
    throw slackReconciliationError();
  }
  if (response.ok && reply?.ok === false && (reply.app_id === undefined || reply.app_id === null || reply.app_id === '')) {
    try { unlinkSync(pending); }
    catch { throw slackReconciliationError(); }
    throw new Error('Slack app creation did not finish. Check the configuration token and workspace app list before retrying.');
  }
  if (!response.ok || reply?.ok !== true || !validSlackAppID(reply.app_id)) {
    throw slackReconciliationError();
  }
  app.appId = reply.app_id;
  const metadata = JSON.stringify(app) + '\n';
  try { publishSlackState(file, metadata, linkSync); }
  catch {
    try { publishSlackState(pending, metadata, renameSync); }
    catch { /* The original marker still protects retries. */ }
    throw slackReconciliationError(app.appId);
  }
  try { unlinkSync(pending); }
  catch { /* Saved metadata takes precedence on retry. */ }
  return app;
}

function publishSlackState(path, metadata, publish) {
  const stage = path + '.' + randomBytes(16).toString('hex');
  try {
    store(stage, metadata);
    publish(stage, path);
  } finally {
    try { unlinkSync(stage); }
    catch { /* The private stage may already have been renamed. */ }
  }
}

function validSlackAppID(value) {
  return typeof value === 'string' && /^A[A-Z0-9]+$/.test(value);
}

function slackReconciliationError(appId) {
  const detail = validSlackAppID(appId) ? 'Slack created app ' + appId : 'Slack app creation did not finish';
  return new Error(detail + '. Reconcile slack.pending.json with the workspace app list before retrying.');
}

export function githubCredentials(plan, directory) {
  const state = provisionDirectory(plan, directory);
  const file = join(state, 'github.json');
  if (!existsSync(file)) return {};
  const app = saved(file);
  if (app.slug !== plan.githubApp || app.repository !== plan.repository) throw new Error('Saved GitHub App belongs to a different enrollment.');
  return { appId: app.appId, key: join(state, 'github.pem') };
}

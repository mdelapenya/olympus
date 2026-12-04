import { createPrivateKey, sign } from 'node:crypto';
import { lstatSync, readFileSync, realpathSync } from 'node:fs';
import { dirname } from 'node:path';
import { pathToFileURL } from 'node:url';

const accountName = /^[A-Za-z0-9][A-Za-z0-9-]*$/;
const repositoryName = /^[A-Za-z0-9_.-]+$/;
const accessLevels = {
  actions: ['read'],
  checks: ['read'],
  contents: ['read', 'write'],
  issues: ['read', 'write'],
  pull_requests: ['read', 'write'],
  statuses: ['read'],
};

function requireState(condition, message) {
  if (!condition) throw new Error(message);
}

export function validateConfig(config) {
  requireState(config && typeof config === 'object', 'invalid configuration');
  const { organization, appId, installationId, slug, repositories, permissions } = config;
  requireState(accountName.test(organization ?? '') && accountName.test(slug ?? ''), 'invalid organization or app slug');
  requireState([appId, installationId].every(id => Number.isSafeInteger(id) && id > 0), 'invalid app or installation ID');
  requireState(Array.isArray(repositories) && repositories.length > 0 && repositories.length <= 100
    && repositories.every(name => typeof name === 'string' && repositoryName.test(name) && name !== '.' && name !== '..')
    && new Set(repositories.map(name => name.toLowerCase())).size === repositories.length, 'invalid repository allowlist');
  requireState(permissions && typeof permissions === 'object' && !Array.isArray(permissions)
    && permissions.metadata === 'read'
    && Object.entries(permissions).every(([key, value]) => key === 'metadata'
      || (Object.hasOwn(accessLevels, key) && accessLevels[key].includes(value))), 'invalid permission profile');
  return config;
}

export function checkPrivateFile(path) {
  requireState(realpathSync(path) === path, 'private files must use canonical paths');
  const file = lstatSync(path);
  requireState(file.isFile() && file.uid === process.getuid() && (file.mode & 0o077) === 0, 'file must be owner-only');
  for (let parent = dirname(path); ; parent = dirname(parent)) {
    const stat = lstatSync(parent);
    requireState(stat.isDirectory() && ((stat.mode & 0o022) === 0 || (stat.mode & 0o1000) !== 0), 'writable ancestor');
    if (parent === dirname(parent)) break;
  }
}

function jwtFor(appId, pem, now) {
  const key = createPrivateKey(pem);
  requireState(key.asymmetricKeyType === 'rsa' && key.asymmetricKeyDetails.modulusLength >= 2048, 'invalid private key');
  const encode = value => Buffer.from(JSON.stringify(value)).toString('base64url');
  const seconds = Math.floor(now / 1000);
  const unsigned = [encode({ alg: 'RS256', typ: 'JWT' }), encode({ iat: seconds - 60, exp: seconds + 540, iss: String(appId) })].join('.');
  return unsigned + '.' + sign('RSA-SHA256', Buffer.from(unsigned), key).toString('base64url');
}

async function github(path, token, body) {
  const response = await fetch('https://api.github.com' + path, {
    method: body === undefined ? 'GET' : 'POST',
    redirect: 'error',
    signal: AbortSignal.timeout(10_000),
    headers: {
      Authorization: 'Bearer ' + token,
      Accept: 'application/vnd.github+json',
      'Content-Type': 'application/json',
      'User-Agent': 'software-factory-provider',
      'X-GitHub-Api-Version': '2022-11-28',
    },
    body: body === undefined ? undefined : JSON.stringify(body),
  });
  if (!response.ok) throw Object.assign(new Error('GitHub request failed'), { status: response.status });
  return response.json();
}

export async function discoverInstallation({ appId, repository }, pem, { request = github, clock = Date.now } = {}) {
  requireState(Number.isSafeInteger(appId) && appId > 0 && /^[A-Za-z0-9-]+\/[A-Za-z0-9_.-]+$/.test(repository),
    'invalid GitHub App or repository');
  const installation = await request('/repos/' + repository + '/installation', jwtFor(appId, pem, clock()));
  requireState(installation.app_id === appId && Number.isSafeInteger(installation.id) && installation.id > 0,
    'installation identity mismatch');
  return installation.id;
}

export async function issueToken(config, pem, { request = github, clock = Date.now } = {}) {
  const { organization, appId, installationId, slug, repositories, permissions } = validateConfig(config);
  const jwt = jwtFor(appId, pem, clock());

  const app = await request('/app', jwt);
  requireState(app.id === appId && app.slug === slug, 'app identity mismatch');

  const endpoint = '/app/installations/' + installationId;
  const installation = await request(endpoint, jwt);
  requireState(installation.id === installationId && installation.app_id === appId
    && installation.app_slug === slug && installation.account?.login?.toLowerCase() === organization.toLowerCase()
    && installation.account?.type === 'Organization' && installation.repository_selection === 'selected'
    && installation.suspended_at === null, 'installation identity or scope mismatch');

  // Metadata is implicit on installation tokens. Ask for the other permissions explicitly.
  const { metadata, ...requested } = permissions;
  const minted = await request(endpoint + '/access_tokens', jwt, { repositories, permissions: requested });
  requireState(Object.keys(minted.permissions ?? {}).length === Object.keys(permissions).length
    && Object.entries(permissions).every(([key, value]) => minted.permissions?.[key] === value), 'token permission mismatch');
  requireState(typeof minted.token === 'string' && /^[A-Za-z0-9_.-]{20,}$/.test(minted.token), 'invalid token');
  const expiry = Date.parse(minted.expires_at) - clock();
  requireState(expiry >= 600_000 && expiry <= 3_660_000, 'invalid token expiry');

  const accessible = await request('/installation/repositories?per_page=100', minted.token);
  const expected = new Set(repositories.map(name => (organization + '/' + name).toLowerCase()));
  requireState(accessible.total_count === expected.size && Array.isArray(accessible.repositories)
    && accessible.repositories.length === expected.size
    && accessible.repositories.every(repo => typeof repo.full_name === 'string' && expected.delete(repo.full_name.toLowerCase()))
    && expected.size === 0, 'token repository mismatch');
  return minted.token;
}

if (process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href) {
  try {
    const [configPath, keyPath] = process.argv.slice(2);
    checkPrivateFile(configPath);
    checkPrivateFile(keyPath);
    process.stdout.write(await issueToken(JSON.parse(readFileSync(configPath, 'utf8')), readFileSync(keyPath)) + '\n');
  } catch {
    // This command is a credential resolver. Never log upstream bodies, token material, or file contents.
    process.stderr.write('GitHub App credential verification failed. Check the private files, installation, and grants.\n');
    process.exitCode = 1;
  }
}

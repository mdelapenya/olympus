import { generateKeyPairSync, verify } from 'node:crypto';
import { spawnSync } from 'node:child_process';
import { chmodSync, mkdtempSync, realpathSync, rmSync, statSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import assert from 'node:assert/strict';
import test from 'node:test';
import { checkPrivateFile, issueToken, validateConfig } from '../github/provider.mjs';

const { privateKey, publicKey } = generateKeyPairSync('rsa', { modulusLength: 2048 });
const pem = privateKey.export({ type: 'pkcs8', format: 'pem' });
const clock = () => Date.UTC(2025, 0, 1);
const config = {
  organization: 'example-org',
  appId: 1,
  installationId: 2,
  slug: 'example-bot',
  repositories: ['example-service'],
  permissions: { contents: 'read', metadata: 'read' },
};
const installation = {
  id: 2, app_id: 1, app_slug: 'example-bot', account: { login: 'example-org', type: 'Organization' },
  repository_selection: 'selected', suspended_at: null,
};
const minted = {
  token: 'fixture-only-not-a-real-token',
  expires_at: new Date(clock() + 3_600_000).toISOString(),
  permissions: config.permissions,
};
const repositories = { total_count: 1, repositories: [{ full_name: 'example-org/example-service' }] };
const happy = {
  '/app': { id: 1, slug: 'example-bot' },
  '/app/installations/2': installation,
  '/app/installations/2/access_tokens': minted,
  '/installation/repositories?per_page=100': repositories,
};

test('requests and verifies a repository-scoped installation token', async () => {
  const calls = [];
  const request = async (path, token, body) => {
    calls.push(path);
    if (path === '/app') {
      const [header, claims, signature] = token.split('.');
      assert.equal(JSON.parse(Buffer.from(claims, 'base64url')).iss, '1');
      assert.ok(verify('RSA-SHA256', Buffer.from(header + '.' + claims), publicKey, Buffer.from(signature, 'base64url')));
    }
    if (path === '/app/installations/2/access_tokens') {
      assert.deepEqual(body, { repositories: ['example-service'], permissions: { contents: 'read' } });
    }
    if (path === '/installation/repositories?per_page=100') assert.equal(token, minted.token);
    return happy[path];
  };
  assert.equal(await issueToken(config, pem, { request, clock }), minted.token);
  assert.deepEqual(calls, Object.keys(happy));
});

for (const [name, path, value] of [
  ['wrong App', '/app', { id: 12, slug: 'different-app' }],
  ['all-repo installation', '/app/installations/2', { ...installation, repository_selection: 'all' }],
  ['suspended installation', '/app/installations/2', { ...installation, suspended_at: '2025-01-01' }],
  ['unexpected write permission', '/app/installations/2/access_tokens', { ...minted, permissions: { ...minted.permissions, contents: 'write' } }],
  ['stale token', '/app/installations/2/access_tokens', { ...minted, expires_at: new Date(clock()).toISOString() }],
  ['wrong token repository', '/installation/repositories?per_page=100', { ...repositories, repositories: [{ full_name: 'other-org/example-service' }] }],
]) {
  test('refuses ' + name, async () => {
    await assert.rejects(issueToken(config, pem, {
      request: async endpoint => endpoint === path ? value : happy[endpoint], clock,
    }));
  });
}

test('operator configuration refuses extra privilege and duplicate repositories', () => {
  assert.throws(() => validateConfig({ ...config, permissions: { ...config.permissions, administration: 'write' } }));
  assert.throws(() => validateConfig({ ...config, repositories: ['Example-service', 'example-service'] }));
});

test('installer produces an owner-only runnable launcher and refuses reuse', t => {
  const root = mkdtempSync(join(realpathSync(tmpdir()), 'factory-provider-'));
  t.after(() => rmSync(root, { recursive: true, force: true }));
  const key = join(root, 'test.pem');
  const input = join(root, 'test.json');
  const output = join(root, 'private-provider');
  writeFileSync(key, pem, { mode: 0o600 });
  writeFileSync(input, JSON.stringify(config), { mode: 0o600 });
  const script = new URL('../github/install-provider.mjs', import.meta.url);
  const install = () => spawnSync(process.execPath, [script.pathname, input, key, output], { encoding: 'utf8' });
  assert.equal(install().status, 0);
  assert.equal(statSync(join(output, 'provider')).mode & 0o777, 0o700);
  assert.equal(statSync(join(output, 'app.pem')).mode & 0o777, 0o600);
  assert.equal(install().status, 1);
  chmodSync(key, 0o644);
  assert.throws(() => checkPrivateFile(key));
});

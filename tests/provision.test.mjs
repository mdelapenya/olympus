import assert from 'node:assert/strict';
import { lstatSync, mkdtempSync, realpathSync, readFileSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import test from 'node:test';
import { githubCredentials, provisionGitHub, provisionSlack } from '../scripts/factory/provision.mjs';

const plan = {
  root: '/example/team', workspace: '/example/product', name: 'builder', organization: 'example-org',
  githubApp: 'example-org-builder', repository: 'example-org/pilot', slackWorkspace: 'TEXAMPLE',
  slackManifest: { display_information: { name: 'builder' } },
};

function fixture(t) {
  const root = mkdtempSync(join(realpathSync(tmpdir()), 'factory-provision-'));
  t.after(() => rmSync(root, { force: true, recursive: true }));
  return root;
}

test('GitHub manifest requires the matching callback state and saves only the App PEM and metadata', async t => {
  const root = fixture(t);
  let deliver;
  const started = new Promise(resolve => { deliver = resolve; });
  let calls = 0;
  const pending = provisionGitHub(plan, root, deliver, async (url, options) => {
    calls++;
    assert.equal(url, 'https://api.github.com/app-manifests/fixture-code/conversions');
    assert.equal(options.method, 'POST');
    return Response.json({ id: 123, slug: plan.githubApp, owner: { login: plan.organization },
      pem: '-----BEGIN RSA PRIVATE KEY-----\nfixture', webhook_secret: 'discarded-webhook', client_secret: 'discarded-client-secret' });
  });
  const start = new URL(await started);
  assert.equal(start.hostname, '127.0.0.1');
  const form = await fetch(start).then(response => response.text());
  assert.match(form, /https:\/\/github.com\/organizations\/example-org\/settings\/apps\/new\?state=/);
  const callback = new URL('/callback?code=fixture-code&state=wrong', start);
  assert.equal((await fetch(callback)).status, 404);
  assert.equal(calls, 0);
  callback.searchParams.set('state', start.searchParams.get('state'));
  assert.equal((await fetch(callback)).status, 200);
  assert.deepEqual(await pending, { appId: 123, slug: plan.githubApp, repository: plan.repository });
  const { key } = githubCredentials(plan, root);
  assert.equal(lstatSync(key).mode & 0o777, 0o600);
  assert.equal(lstatSync(join(root, 'builder-apps')).mode & 0o777, 0o700);
  assert.doesNotMatch(readFileSync(join(root, 'builder-apps', 'github.json'), 'utf8'), /discarded|fixture-code/);
  assert.equal((await provisionGitHub(plan, root)).appId, 123);
});

test('Slack provisioning uses the configuration token and reuses a saved app', async t => {
  const root = fixture(t);
  const configFile = join(root, 'operator.token');
  writeFileSync(configFile, 'fixture-config-token', { mode: 0o600 });
  const app = await provisionSlack(plan, root, configFile, async (url, options) => {
    assert.equal(url, 'https://slack.com/api/apps.manifest.create');
    assert.equal(options.headers.Authorization, 'Bearer fixture-config-token');
    assert.deepEqual(JSON.parse(JSON.parse(options.body).manifest), plan.slackManifest);
    return Response.json({ ok: true, app_id: 'AEXAMPLE', credentials: { client_secret: 'discarded' } });
  });
  assert.equal(app.appId, 'AEXAMPLE');
  assert.deepEqual(await provisionSlack(plan, root, configFile, () => assert.fail('must reuse saved app')), app);
  assert.doesNotMatch(readFileSync(join(root, 'builder-apps', 'slack.json'), 'utf8'), /discarded|fixture-config-token/);
});

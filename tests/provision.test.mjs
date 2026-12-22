import assert from 'node:assert/strict';
import { lstatSync, mkdirSync, mkdtempSync, realpathSync, readFileSync, rmSync, writeFileSync } from 'node:fs';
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

test('Node Slack provisioning blocks retries of Go pending registrations', async t => {
  const root = fixture(t);
  const state = join(root, 'builder-apps');
  mkdirSync(state, { mode: 0o700 });
  const pending = join(state, 'slack.pending.json');
  const configFile = join(root, 'operator.token');
  writeFileSync(configFile, 'fixture-config-token', { mode: 0o600 });
  const request = () => assert.fail('pending Go registration must block a second create request');

  // Native provision-slack publishes this marker before sending the request.
  writeFileSync(pending, '{"appId":"","workspace":"TEXAMPLE","repository":"example-org/pilot"}\n', { mode: 0o600 });
  await assert.rejects(provisionSlack(plan, root, configFile, request),
    /Slack app creation did not finish\. Reconcile slack\.pending\.json/);
  await assert.rejects(provisionSlack(plan, root, undefined, request),
    /Slack app creation did not finish\. Reconcile slack\.pending\.json/);

  // The native command records a confirmed ID when publishing slack.json fails.
  const app = { appId: 'AEXAMPLE', workspace: plan.slackWorkspace, repository: plan.repository };
  writeFileSync(pending, JSON.stringify(app, null, 2) + '\n');
  await assert.rejects(provisionSlack(plan, root, configFile, request),
    /Slack created app AEXAMPLE\. Reconcile slack\.pending\.json/);

  writeFileSync(join(state, 'slack.json'), JSON.stringify(app) + '\n', { mode: 0o600 });
  assert.deepEqual(await provisionSlack(plan, root, configFile, request), app);
});

test('Node Slack provisioning retains pending state after a lost response', async t => {
  const root = fixture(t);
  const configFile = join(root, 'operator.token');
  writeFileSync(configFile, 'fixture-config-token', { mode: 0o600 });
  const pending = join(root, 'builder-apps', 'slack.pending.json');
  const app = { appId: 'AEXAMPLE', workspace: plan.slackWorkspace, repository: plan.repository };
  await assert.rejects(provisionSlack(plan, root, configFile, async () => {
    assert.equal(lstatSync(pending).mode & 0o777, 0o600);
    assert.deepEqual(JSON.parse(readFileSync(pending)), { ...app, appId: '' });
    throw new Error('lost response containing fixture-config-token');
  }), { message: 'Slack app creation did not finish. Reconcile slack.pending.json with the workspace app list before retrying.' });
  const request = () => assert.fail('must not retry an uncertain create');
  await assert.rejects(provisionSlack(plan, root, configFile, request), /Reconcile slack\.pending\.json/);
  writeFileSync(join(root, 'builder-apps', 'slack.json'), JSON.stringify(app) + '\n', { mode: 0o600 });
  assert.deepEqual(await provisionSlack(plan, root, configFile, request), app);
});

test('Node Slack provisioning clears the marker on definitive rejection and success', async t => {
  const root = fixture(t);
  const configFile = join(root, 'operator.token');
  writeFileSync(configFile, 'fixture-config-token', { mode: 0o600 });
  const pending = join(root, 'builder-apps', 'slack.pending.json');
  await assert.rejects(provisionSlack(plan, root, configFile,
    async () => Response.json({ ok: false, error: 'invalid_auth' })), /Check the configuration token/);
  assert.throws(() => lstatSync(pending), { code: 'ENOENT' });
  assert.equal((await provisionSlack(plan, root, configFile,
    async () => Response.json({ ok: true, app_id: 'AEXAMPLE' }))).appId, 'AEXAMPLE');
  assert.throws(() => lstatSync(pending), { code: 'ENOENT' });
});

test('Node Slack provisioning retains the confirmed ID after metadata publication fails', async t => {
  const root = fixture(t);
  const configFile = join(root, 'operator.token');
  writeFileSync(configFile, 'fixture-config-token', { mode: 0o600 });
  const state = join(root, 'builder-apps');
  const metadata = join(state, 'slack.json');
  await assert.rejects(provisionSlack(plan, root, configFile, async () => {
    mkdirSync(metadata, { mode: 0o700 });
    return Response.json({ ok: true, app_id: 'AEXAMPLE' });
  }), /Slack created app AEXAMPLE/);
  rmSync(metadata, { recursive: true });
  assert.deepEqual(JSON.parse(readFileSync(join(state, 'slack.pending.json'))),
    { appId: 'AEXAMPLE', workspace: plan.slackWorkspace, repository: plan.repository });
  await assert.rejects(provisionSlack(plan, root, configFile,
    () => assert.fail('must not retry a confirmed create')), /Slack created app AEXAMPLE/);
});

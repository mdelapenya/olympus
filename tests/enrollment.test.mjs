import assert from 'node:assert/strict';
import { execFileSync } from 'node:child_process';
import { existsSync, mkdirSync, mkdtempSync, realpathSync, readFileSync, rmSync, statSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { basename, dirname, join } from 'node:path';
import test from 'node:test';
import { command, enroll, enrollmentPlan, factoryRoot, roster, setup, verify, writeSandboxEnvironment } from '../scripts/factory/enrollment.mjs';

function fixture(t, { initializeGit = true } = {}) {
  const root = mkdtempSync(join(realpathSync(tmpdir()), 'factory-enroll-'));
  t.after(() => rmSync(root, { recursive: true, force: true }));
  const team = join(root, 'team');
  const workspace = join(root, 'product');
  const credentialsDir = join(root, 'private');
  for (const dir of [team, workspace, credentialsDir]) mkdirSync(dir, { mode: 0o700 });
  if (initializeGit) {
    for (const dir of [team, workspace]) command('git', ['init', '-q', dir]);
    command('git', ['-C', workspace, 'remote', 'add', 'origin', 'git@github.com:example-org/example-service.git']);
  }
  const input = {
    credentialsDir, appId: 123, installationId: 456, slackBotUser: 'UEXAMPLE',
    key: join(credentialsDir, 'key.pem'), slackAppTokenFile: join(credentialsDir, 'app.token'),
    slackBotTokenFile: join(credentialsDir, 'bot.token'),
  };
  writeFileSync(input.key, 'test-private-key', { mode: 0o600 });
  writeFileSync(input.slackAppTokenFile, 'xapp-fixture', { mode: 0o600 });
  writeFileSync(input.slackBotTokenFile, 'xoxb-fixture', { mode: 0o600 });
  return { team, workspace, input, inventory: join(team, 'team', 'agents.json') };
}

const teamInput = { organization: 'example-org', slackWorkspace: 'TEXAMPLE', slackChannel: 'CEXAMPLE' };
const fakeBot = { team_id: 'TEXAMPLE', bot_id: 'BEXAMPLE', user_id: 'UEXAMPLE' };

test('guided provisioning asks for a coding agent before writing team configuration', t => {
  const { team, input } = fixture(t);
  const file = join(input.credentialsDir, 'enrollment.env');
  writeFileSync(file, 'FACTORY_RUNTIME=\n', { mode: 0o600 });
  assert.throws(() => execFileSync(process.execPath, [join(factoryRoot, 'scripts/factory.mjs'),
    'provision', team, 'builder', '--env-file', file], { stdio: 'pipe' }),
  /Choose a coding agent in the env file/);
  assert.equal(existsSync(join(team, 'factory.json')), false);
});

test('setup keeps the pin, and onboard without apply emits an approval plan without creating metadata', async t => {
  const { team, workspace, inventory } = fixture(t);
  const cli = (args) => execFileSync(process.execPath, [join(factoryRoot, 'scripts/factory.mjs'), ...args], { encoding: 'utf8' });
  cli(['setup', team, '--github-org', 'example-org', '--slack-workspace', 'TEXAMPLE', '--slack-channel', 'CEXAMPLE']);
  const file = join(team, 'factory.json');
  const original = JSON.parse(readFileSync(file, 'utf8'));
  const config = await setup(team, { ...teamInput, slackChannel: 'CUPDATED' });
  assert.equal(config.upstreamCommit, original.upstreamCommit);
  const plan = JSON.parse(cli(['onboard', team, 'builder', '--repo', 'example-service', '--workspace', workspace]));
  const registration = new URL(plan.githubRegistration);
  assert.equal(registration.pathname, '/organizations/example-org/settings/apps/new');
  assert.equal(registration.searchParams.get('public'), 'false');
  assert.equal(registration.searchParams.get('contents'), 'write');
  assert.equal(plan.slackManifest.features.bot_user.display_name, 'builder');
  assert.equal(plan.slackChannel, 'CUPDATED');
  assert.equal(existsSync(inventory), false);
  assert.throws(() => enrollmentPlan(team, 'builder', { workspace, repo: 'other-repo' }), /workspace origin/);
});

function sandboxFixture({ git = command, beforeCreate = () => {} } = {}) {
  let instance;
  let guestSlackFails = true;
  const calls = [];
  return {
    calls,
    replace(id) { instance = { name: 'builder', id }; },
    allowSlack() { guestSlackFails = false; },
    run(binary, args) {
      if (binary === 'git') return git(binary, args);
      calls.push([binary, ...args]);
      if (binary === 'sbx' && args[0] === 'secret') {
        return JSON.stringify({ custom_secrets: [
          { env: 'SLACK_BOT_TOKEN', placeholder: 'sbx-cs-bot-fixture' },
          { env: 'SLACK_APP_TOKEN', placeholder: 'sbx-cs-app-fixture' },
        ] });
      }
      if (binary === 'sbx' && args[0] === 'ls') return JSON.stringify(instance ? [instance] : []);
      if (binary === 'sbx' && args[0] === 'env' && args[1] === 'create') {
        beforeCreate(args.at(-1));
        const template = JSON.parse(readFileSync(args.at(-1), 'utf8'));
        assert.equal(template.agent, 'codex');
        assert.deepEqual(template.additionalWorkspaces.map(mount => [mount.target, mount.readOnly]),
          [['/workspace/factory-team', true], ['/workspace/factory-base', true]]);
        assert.deepEqual(Object.keys(template.env).sort(), ['FACTORY_MEMBER', 'FACTORY_ROLE', 'FACTORY_SLACK_CHANNEL', 'FACTORY_UPSTREAM']);
        instance = { name: template.name, id: 'sandbox-fixture' };
      }
      if (binary === process.execPath && basename(args[0]) === 'install-provider.mjs') {
        mkdirSync(args[3], { mode: 0o700 });
        writeFileSync(join(args[3], 'provider'), '', { mode: 0o700 });
      }
      if (binary === 'sbx' && args.includes('--input-type=module') && guestSlackFails) throw new Error('guest Slack check failed');
      return '';
    },
  };
}

test('failed sandbox verification keeps inventory empty, then the same sandbox resumes', async t => {
  const { team, workspace, input, inventory } = fixture(t);
  await setup(team, teamInput);
  const plan = enrollmentPlan(team, 'builder', { workspace, repo: 'example-service' });
  const guest = sandboxFixture();
  const networkCalls = [];
  const deps = {
    run: guest.run,
    async mint(config) { assert.deepEqual(config.repositories, ['example-service']); },
    async slackApi(method) { networkCalls.push(method); return fakeBot; },
  };
  await assert.rejects(enroll(plan, input, deps), /guest Slack check failed/);
  assert.equal(existsSync(inventory), false);
  assert.deepEqual(networkCalls, ['auth.test', 'conversations.history', 'apps.connections.open']);
  guest.allowSlack();
  const record = await enroll(plan, input, deps);
  assert.equal(record.sandboxId, 'sandbox-fixture');
  assert.equal(record.githubApp, 'example-org-builder');
  assert.equal(roster(team), 'member\tapp\nbuilder\texample-org-builder');
  assert.deepEqual(JSON.parse(readFileSync(inventory, 'utf8')), { builder: record });
  assert.equal(guest.calls.filter(([cmd, group, verb]) => cmd === 'sbx' && group === 'env' && verb === 'create').length, 1);
  verify(team, 'builder', guest.run);
  guest.replace('replacement-sandbox');
  assert.throws(() => verify(team, 'builder', guest.run), /sandbox is missing or has been replaced/);
  await assert.rejects(enroll(plan, input, deps), /already enrolled/);
});

test('workspace mismatch and sandbox replacement block enrollment without writing inventory', async t => {
  const { team, workspace, input, inventory } = fixture(t);
  await setup(team, teamInput);
  const plan = enrollmentPlan(team, 'builder', { workspace, repo: 'example-service' });
  const guest = sandboxFixture();
  const deps = { run: guest.run, async mint() {}, async slackApi() { return fakeBot; } };
  await assert.rejects(enroll(plan, input, { ...deps, async slackApi() {
    return { ...fakeBot, team_id: 'TOTHER' };
  } }), /Slack bot identity or workspace mismatch/);
  assert.deepEqual(guest.calls, []);
  await assert.rejects(enroll(plan, input, deps), /guest Slack check failed/);
  guest.replace('replacement-sandbox');
  await assert.rejects(enroll(plan, input, deps), /Sandbox identity differs from the journal/);
  assert.equal(existsSync(inventory), false);
});

test('Node enrollment keeps its creation template when another operator rewrites the preview', async t => {
  const { team, workspace, input } = fixture(t, { initializeGit: false });
  const gitDir = join(team, '.git');
  mkdirSync(gitDir);
  const pin = 'a'.repeat(40);
  function git(program, args) {
    if (program === process.execPath && basename(args[0]) === 'factory-context.mjs') return '';
    assert.equal(program, 'git');
    if (args.includes('--show-toplevel')) return args[1];
    if (args.includes('--git-common-dir')) return gitDir;
    if (args.includes('remote')) return 'git@github.com:example-org/example-service.git';
    if (args.includes('HEAD')) return pin;
    assert.fail('Unexpected Git arguments: ' + args.join(' '));
  }
  await setup(team, teamInput, git);
  const plan = enrollmentPlan(team, 'builder', { workspace, repo: 'example-service' }, git);
  const otherWorkspace = join(dirname(workspace), 'other-product');
  mkdirSync(otherWorkspace);
  let attempt;
  const guest = sandboxFixture({
    git,
    beforeCreate(path) {
      attempt = path;
      const preview = writeSandboxEnvironment({ ...plan, runtime: 'claude', workspace: otherWorkspace }, input.credentialsDir);
      assert.notEqual(path, preview);
      assert.equal(dirname(path), dirname(preview));
      assert.equal(JSON.parse(readFileSync(path, 'utf8')).workspace, workspace);
      assert.equal(JSON.parse(readFileSync(preview, 'utf8')).workspace, otherWorkspace);
    },
  });
  guest.allowSlack();
  await enroll(plan, input, { run: guest.run, async mint() {}, async slackApi() { return fakeBot; } });
  assert.equal(statSync(attempt).mode & 0o777, 0o600);
});

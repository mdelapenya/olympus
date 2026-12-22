import { execFileSync, spawnSync } from 'node:child_process';
import { randomUUID } from 'node:crypto';
import { closeSync, existsSync, lstatSync, mkdirSync, mkdtempSync, openSync, readFileSync, realpathSync, renameSync, rmSync, rmdirSync, writeFileSync } from 'node:fs';
import { dirname, isAbsolute, join, relative, sep } from 'node:path';
import { fileURLToPath } from 'node:url';
import { checkPrivateFile, issueToken, validateConfig } from '../../github/provider.mjs';

export const factoryRoot = fileURLToPath(new URL('../../', import.meta.url)).replace(/\/$/, '');
const handle = /^[a-z][a-z0-9]*(?:-[a-z0-9]+)*$/;
const githubName = /^[a-zA-Z0-9][a-zA-Z0-9-]*$/;
const repository = /^[a-zA-Z0-9][a-zA-Z0-9_.-]*$/;
const workspaceId = /^T[A-Z0-9]+$/;
const channelId = /^[CG][A-Z0-9]+$/;
const commit = /^(?:[a-f0-9]{40}|[a-f0-9]{64})$/;
const permissions = JSON.parse(readFileSync(join(factoryRoot, 'github/examples/provider.json'), 'utf8')).permissions;
const slackTemplate = JSON.parse(readFileSync(join(factoryRoot, 'slack/manifests/example.json'), 'utf8'));

function requireState(condition, message) {
  if (!condition) throw new Error(message);
}

export function command(program, args, { failure, ...options } = {}) {
  try {
    return execFileSync(program, args, { encoding: 'utf8', stdio: ['ignore', 'pipe', 'pipe'], timeout: 240_000, ...options }).trim();
  } catch {
    // Child output can contain private information. Give operators a concrete command to inspect.
    throw new Error(failure ?? program + ' ' + args[0] + ' failed. Check ENROLLMENT.md for recovery.');
  }
}

// Resolve the parent first to reject symlinked metadata paths.
function readJson(file) {
  const stat = lstatSync(file);
  requireState(stat.isFile() && realpathSync(file) === file && stat.size <= 256 * 1024, 'Invalid metadata file: ' + file);
  return JSON.parse(readFileSync(file, 'utf8'));
}

function writeJson(file, data, mode = 0o600) {
  const parent = dirname(file);
  requireState(realpathSync(parent) === parent, 'Metadata directory must be a regular directory.');
  const temp = mkdtempSync(join(parent, '.factory-write-'));
  const stage = join(temp, 'data.json');
  try {
    writeFileSync(stage, JSON.stringify(data, null, 2) + '\n', { mode });
    renameSync(stage, file);
  } finally {
    rmSync(temp, { recursive: true, force: true });
  }
}

function inside(path, root) {
  const rel = relative(root, path);
  return rel === '' || !isAbsolute(rel) && rel !== '..' && !rel.startsWith('..' + sep);
}

function teamRoot(directory, run) {
  const root = realpathSync(directory);
  const upstream = realpathSync(factoryRoot);
  requireState(!inside(root, upstream) && !inside(upstream, root), 'Use a separate Git checkout for team metadata.');
  requireState(realpathSync(run('git', ['-C', root, 'rev-parse', '--show-toplevel'])) === root, 'Pass the root of the team Git checkout.');
  return root;
}

function locked(root, run, work) {
  const gitDir = run('git', ['-C', root, 'rev-parse', '--path-format=absolute', '--git-common-dir']);
  const lock = join(gitDir, 'factory-onboard.lock');
  try { mkdirSync(lock, { mode: 0o700 }); }
  catch { throw new Error('Enrollment is locked. Verify its operator has stopped before clearing the lock.'); }
  return Promise.resolve().then(work).finally(() => rmdirSync(lock));
}

export function teamSettings(settings, { allowMissingChannel = false } = {}) {
  requireState(settings?.version === 1 && typeof settings.upstreamCommit === 'string'
    && commit.test(settings.upstreamCommit), 'Set the factory upstream commit.');
  const team = settings.team;
  requireState(team && typeof team.githubOrganization === 'string' && githubName.test(team.githubOrganization)
    && typeof team.slackWorkspaceId === 'string' && workspaceId.test(team.slackWorkspaceId)
    && (allowMissingChannel && team.slackChannelId === undefined
      || typeof team.slackChannelId === 'string' && channelId.test(team.slackChannelId)),
  'Configure the team GitHub organization, Slack workspace and channel with setup.');
  return settings;
}

export async function setup(directory, { organization, slackWorkspace, slackChannel, allowMissingChannel }, run = command) {
  const root = teamRoot(directory, run);
  return locked(root, run, () => {
    const file = join(root, 'factory.json');
    const config = existsSync(file) ? readJson(file) : {
      version: 1, upstreamCommit: run('git', ['-C', factoryRoot, 'rev-parse', 'HEAD']),
    };
    const next = teamSettings({ ...config, team: { ...config.team, githubOrganization: organization,
      slackWorkspaceId: slackWorkspace, slackChannelId: slackChannel } }, { allowMissingChannel });
    writeJson(file, next);
    return next;
  });
}

function agents(root) {
  const path = join(root, 'team', 'agents.json');
  const data = existsSync(path) ? readJson(path) : {};
  requireState(data && typeof data === 'object' && !Array.isArray(data), 'Invalid team agent inventory.');
  return data;
}

export function enrolledRuntime(directory, name) {
  const inventory = agents(teamRoot(directory, command));
  return Object.hasOwn(inventory, name) ? inventory[name].runtime : undefined;
}

export function roster(directory, run = command) {
  const root = teamRoot(directory, run);
  const items = Object.entries(agents(root)).sort(([a], [b]) => a.localeCompare(b));
  requireState(items.every(([name, item]) => handle.test(name) && githubName.test(item?.githubApp ?? '')), 'Invalid GitHub roster metadata.');
  return ['member\tapp', ...items.map(([name, item]) => name + '\t' + item.githubApp)].join('\n');
}

function sandbox(name, run) {
  const list = JSON.parse(run('sbx', ['ls', '--format', 'json']));
  requireState(Array.isArray(list), 'Could not read the local sandbox inventory.');
  const item = list.find(entry => entry.name === name);
  requireState(!item || typeof item.id === 'string' && item.id.length > 0, 'Could not identify the sandbox.');
  return item;
}

export function enrollmentPlan(directory, name, { repo, workspace, runtime = 'codex', role = 'engineer', app, allowMissingChannel }, run = command) {
  const root = teamRoot(directory, run);
  const settings = teamSettings(readJson(join(root, 'factory.json')), { allowMissingChannel });
  const organization = settings.team.githubOrganization;
  const githubApp = app ?? organization.toLowerCase() + '-' + name;
  requireState(handle.test(name ?? '') && name.length <= 40
    && /^[a-z0-9][a-z0-9-]{0,33}$/.test(githubApp), 'Use a short engineer handle and lowercase GitHub App slug.');
  requireState(repository.test(repo ?? '') && /^[a-z][a-z0-9-]*$/.test(role)
    && ['claude', 'codex'].includes(runtime), 'Invalid repository, role or sandbox runtime.');
  const workspaceRoot = realpathSync(workspace);
  run(process.execPath, [join(factoryRoot, 'scripts/factory-context.mjs'), root, role, name],
    { env: { ...process.env, FACTORY_UPSTREAM: factoryRoot } });
  requireState(realpathSync(run('git', ['-C', workspaceRoot, 'rev-parse', '--show-toplevel'])) === workspaceRoot
    && !inside(workspaceRoot, root) && !inside(root, workspaceRoot)
    && !inside(workspaceRoot, realpathSync(factoryRoot)) && !inside(realpathSync(factoryRoot), workspaceRoot),
  'Use a dedicated product checkout separate from the factory and team repos.');
  const remote = run('git', ['-C', workspaceRoot, 'remote', 'get-url', 'origin']);
  const expectedRepo = organization + '/' + repo;
  requireState(['https://github.com/', 'git@github.com:', 'ssh://git@github.com/']
    .some(prefix => remote.toLowerCase().replace(/\.git$/, '') === (prefix + expectedRepo).toLowerCase()),
  'The workspace origin must match the requested repository.');
  requireState([root, workspaceRoot, factoryRoot].every(path => !path.includes(':') && !path.includes('${{')),
    'A sandbox mount path cannot contain a colon or sandbox interpolation.');

  const register = new URL('https://github.com/organizations/' + organization + '/settings/apps/new');
  const { metadata, ...grants } = permissions;
  register.search = new URLSearchParams({ name: githubApp, url: 'https://github.com/' + expectedRepo,
    description: 'Repository identity for a software factory engineer.', public: 'false', webhook_active: 'false', ...grants });
  return { root, name, workspace: workspaceRoot, repo, repository: expectedRepo, runtime, role, githubApp,
    organization, slackWorkspace: settings.team.slackWorkspaceId, slackChannel: settings.team.slackChannelId,
    githubRegistration: register.href,
    slackManifest: { ...slackTemplate, display_information: { ...slackTemplate.display_information, name },
      features: { bot_user: { display_name: name, always_online: false } } },
  };
}

export async function slack(method, token, params = {}) {
  const response = await fetch('https://slack.com/api/' + method, {
    method: 'POST', redirect: 'error', signal: AbortSignal.timeout(10_000),
    headers: { Authorization: 'Bearer ' + token, 'Content-Type': 'application/x-www-form-urlencoded' },
    body: new URLSearchParams(params),
  });
  const result = await response.json();
  requireState(response.ok && result.ok, 'Slack ' + method + ' failed. Verify the app and channel grants.');
  return result;
}

const sandboxSlackCheck = `
async function slack(method, token, params = {}) {
  const response = await fetch('https://slack.com/api/' + method, {
    method: 'POST', redirect: 'error', signal: AbortSignal.timeout(10000),
    headers: { Authorization: 'Bearer ' + token },
    body: new URLSearchParams(params)
  });
  const result = await response.json();
  if (!response.ok || !result.ok) process.exit(1);
  return result;
}
const bot = process.env.SLACK_BOT_TOKEN;
const auth = await slack('auth.test', bot);
if (auth.team_id !== process.argv[1] || auth.user_id !== process.argv[2]) process.exit(1);
await slack('conversations.history', bot, { channel: process.argv[3], limit: '1' });
await slack('apps.connections.open', process.env.SLACK_APP_TOKEN);
`;

export function privateInput(file, mounts) {
  const path = realpathSync(file);
  requireState(mounts.every(root => !inside(path, root)), 'Keep all private inputs outside sandbox workspaces.');
  checkPrivateFile(path);
  return path;
}

const contextLoader = '/usr/share/sandbox/kit/team-context/scripts/factory-context.mjs';
const teamMount = '/workspace/factory-team';
const baseMount = '/workspace/factory-base';

function slackEnv(name, run) {
  const { custom_secrets: bindings } = JSON.parse(run('sbx', ['secret', 'ls', '--sandbox', name, '--json']));
  return ['SLACK_BOT_TOKEN', 'SLACK_APP_TOKEN'].flatMap(variable => {
    const matches = bindings?.filter(binding => binding.env === variable);
    requireState(matches?.length === 1 && /^sbx-cs-[A-Za-z0-9_-]+$/.test(matches[0].placeholder),
      'Missing scoped Slack placeholder. Reapply the Slack bindings.');
    return ['--env', variable + '=' + matches[0].placeholder];
  });
}

function verifySlack(name, workspace, bot, channel, run) {
  run('sbx', ['exec', ...slackEnv(name, run), name, '--', 'node', '--input-type=module', '-e', sandboxSlackCheck, workspace, bot, channel],
    { failure: 'Slack bot verification failed inside the sandbox. Check the scoped binding and effective Slack identity.' });
}

export function verify(directory, name, run = command) {
  const root = teamRoot(directory, run);
  const settings = teamSettings(readJson(join(root, 'factory.json')));
  const inventory = agents(root);
  const record = Object.hasOwn(inventory, name) && inventory[name];
  requireState(handle.test(name ?? '') && record?.sandbox === name && githubName.test(record.githubApp)
    && /^[^/]+\/[a-zA-Z0-9_.-]+$/.test(record.repository) && record.repository.startsWith(settings.team.githubOrganization + '/')
    && /^U[A-Z0-9]+$/.test(record.slackBotUser), 'No valid enrollment for that engineer.');
  requireState(sandbox(name, run)?.id === record.sandboxId && record.sandboxId, 'The enrolled sandbox is missing or has been replaced.');
  run('sbx', ['exec', name, '--', 'sh', '/usr/share/sandbox/kit/team-context/scripts/whoami.sh', record.githubApp]);
  run('sbx', ['exec', name, '--', 'gh', 'api', 'repos/' + record.repository, '--silent']);
  verifySlack(name, settings.team.slackWorkspaceId, record.slackBotUser, settings.team.slackChannelId, run);
}

export function launch(directory, name) {
  verify(directory, name);
  const result = spawnSync('sbx', ['run', '--name', name, ...slackEnv(name, command)], { stdio: 'inherit' });
  requireState(result.status === 0, 'Could not attach to the enrolled sandbox.');
}

export function privateCredentialDirectory(directory, plan) {
  const mounts = [plan.root, plan.workspace, realpathSync(factoryRoot)];
  const credentials = realpathSync(directory);
  const stat = lstatSync(credentials);
  requireState(stat.isDirectory() && stat.uid === process.getuid() && (stat.mode & 0o077) === 0
    && mounts.every(mount => !inside(credentials, mount)), 'Use an owner-only credential directory outside sandbox workspaces.');
  requireState(/^\/[a-zA-Z0-9_./-]+$/.test(credentials), 'Use a credential directory without spaces or shell metacharacters.');
  return credentials;
}

export function writeSandboxEnvironment(plan, directory) {
  const credentials = privateCredentialDirectory(directory, plan);
  const templateDir = join(credentials, plan.name + '-sandbox');
  mkdirSync(templateDir, { mode: 0o700, recursive: true });
  requireState(privateCredentialDirectory(templateDir, plan) === templateDir, 'Use a regular sandbox template directory.');
  const template = join(templateDir, 'sbxenv.yaml');
  writeJson(template, sandboxEnvironment(plan));
  return template;
}

function writeSandboxAttempt(plan, preview) {
  // Keep the relative path base and retain the file once handed to sbx,
  // which can mount the environment file in the created sandbox.
  const path = join(dirname(preview), 'create-' + randomUUID() + '.sbxenv.yaml');
  const data = JSON.stringify(sandboxEnvironment(plan), null, 2) + '\n';
  const file = openSync(path, 'wx', 0o600);
  try {
    try {
      writeFileSync(file, data);
    } finally {
      closeSync(file);
    }
  } catch (error) {
    rmSync(path, { force: true });
    throw error;
  }
  return path;
}

function sandboxEnvironment(plan) {
  // JSON is a YAML subset. Serialize data directly to keep paths and IDs quoted.
  return {
    schemaVersion: '1',
    name: plan.name,
    agent: plan.runtime,
    workspace: plan.workspace,
    additionalWorkspaces: [
      { path: plan.root, target: teamMount, readOnly: true },
      { path: factoryRoot, target: baseMount, readOnly: true },
    ],
    kits: [join(factoryRoot, 'kits/team-context'), join(factoryRoot, 'kits/slack-socket-mode')],
    env: { FACTORY_UPSTREAM: baseMount, FACTORY_ROLE: plan.role, FACTORY_MEMBER: plan.name,
      FACTORY_SLACK_CHANNEL: plan.slackChannel },
  };
}

export async function enroll(plan, input, { run = command, mint = issueToken, slackApi = slack } = {}) {
  const { root, name, workspace, role, runtime, organization, repo, githubApp } = plan;
  const mounts = [root, workspace, realpathSync(factoryRoot)];
  const credentials = privateCredentialDirectory(input.credentialsDir, plan);
  const key = privateInput(input.key, mounts);
  const appToken = privateInput(input.slackAppTokenFile, mounts);
  const botToken = privateInput(input.slackBotTokenFile, mounts);
  const appSecret = readFileSync(appToken, 'utf8').trim();
  const botSecret = readFileSync(botToken, 'utf8').trim();
  requireState(/^xapp-[A-Za-z0-9-]+$/.test(appSecret) && /^xoxb-[A-Za-z0-9-]+$/.test(botSecret),
    'Expected private files containing the Slack app-level and bot tokens.');
  const config = validateConfig({ organization, appId: input.appId, installationId: input.installationId,
    slug: githubApp, repositories: [repo], permissions });
  return locked(root, run, async () => {
    const settings = teamSettings(readJson(join(root, 'factory.json'))).team;
    requireState(settings.githubOrganization === organization && settings.slackWorkspaceId === plan.slackWorkspace
      && settings.slackChannelId === plan.slackChannel, 'Team settings changed. Regenerate the enrollment plan.');
    const inventory = agents(root);
    requireState(!Object.hasOwn(inventory, name), 'Engineer is already enrolled.');
    requireState(!Object.values(inventory).some(record => record.githubApp === githubApp), 'GitHub App already belongs to an enrolled engineer.');
    const bot = await slackApi('auth.test', botSecret);
    requireState(bot.team_id === plan.slackWorkspace && bot.bot_id && /^U[A-Z0-9]+$/.test(bot.user_id ?? '')
      && bot.user_id === input.slackBotUser, 'Slack bot identity or workspace mismatch.');
    requireState(!Object.values(inventory).some(record => record.slackBotUser === bot.user_id), 'Slack bot already belongs to an enrolled engineer.');
    await slackApi('conversations.history', botSecret, { channel: plan.slackChannel, limit: '1' });
    await slackApi('apps.connections.open', appSecret);
    await mint(config, readFileSync(key));

    const state = join(credentials, name);
    const journal = join(state, 'enrollment.json');
    const provider = join(state, 'github', 'provider');
    const signature = { root, workspace, role, runtime, config, slackWorkspace: plan.slackWorkspace,
      slackChannel: plan.slackChannel, slackBotUser: bot.user_id };
    let instance = sandbox(name, run);
    if (!existsSync(state)) {
      requireState(!instance, 'Sandbox name already exists. Choose a new name.');
      mkdirSync(state, { mode: 0o700 });
      writeJson(journal, { signature });
    } else {
      const previous = readJson(journal);
      requireState(JSON.stringify(previous.signature) === JSON.stringify(signature), 'Existing enrollment belongs to a different configuration.');
      requireState(!instance || previous.sandboxId === instance.id, 'Sandbox identity differs from the journal. Verify and reconcile it before retrying.');
    }

    if (!existsSync(provider)) {
      const providerConfig = join(state, 'github-config.json');
      writeJson(providerConfig, config);
      run(process.execPath, [join(factoryRoot, 'github/install-provider.mjs'), providerConfig, key, dirname(provider)]);
    }
    if (!instance) {
      const preview = writeSandboxEnvironment(plan, credentials);
      const template = writeSandboxAttempt(plan, preview);
      run('sbx', ['env', 'create', '--skip-host-commands', '--force', template],
      { timeout: 900_000, failure: 'Sandbox creation failed. Check the local kit build and sandbox inventory before retrying.' });
      instance = sandbox(name, run);
      requireState(instance, 'New sandbox is missing from inventory. Inspect it before retrying.');
      writeJson(journal, { signature, sandboxId: instance.id });
    }
    run('sbx', ['exec', name, '--', 'sh', '-c',
      'for file do test ! -e "$file" && test ! -e "/mnt/host$file" || exit 1; done',
      'sh', credentials, key, appToken, botToken],
    { failure: 'Could not verify that private files are outside the sandbox. Inspect mounts before retrying.' });
    run('sbx', ['exec', name, '--', 'node', contextLoader, teamMount, role, name],
      { failure: 'Pinned team context could not load inside the sandbox. Check the team and upstream mounts.' });
    run('sbx', ['policy', 'allow', 'network', '--sandbox', name, 'github.com,api.github.com']);
    run('sh', [join(factoryRoot, 'scripts/bind-github.sh'), name, provider, githubApp, plan.repository]);
    run('sh', [join(factoryRoot, 'scripts/bind-slack.sh'), name, appToken, botToken]);
    verifySlack(name, plan.slackWorkspace, bot.user_id, plan.slackChannel, run);

    const record = { role, runtime, sandbox: name, sandboxId: instance.id, repository: plan.repository, githubApp, slackBotUser: bot.user_id };
    const team = join(root, 'team');
    mkdirSync(team, { recursive: true });
    writeJson(join(team, 'agents.json'), { ...inventory, [name]: record });
    return record;
  });
}

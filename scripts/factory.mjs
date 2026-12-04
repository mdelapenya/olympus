#!/usr/bin/env node
import { parseArgs } from 'node:util';
import { readFileSync, realpathSync } from 'node:fs';
import { command, enroll, enrollmentPlan, launch, roster, setup, verify } from './factory/enrollment.mjs';
import { checkPrivateFile, discoverInstallation } from '../github/provider.mjs';
import { githubCredentials, provisionGitHub, provisionSlack } from './factory/provision.mjs';
import { provision } from './factory/guided.mjs';

const usage = `Usage: factory COMMAND

  doctor
  setup TEAM --github-org ORG --slack-workspace T... --slack-channel C...
  onboard TEAM NAME --repo REPO --workspace CHECKOUT [--role ROLE] [--runtime codex|claude] [--github-app SLUG]
  onboard TEAM NAME ... --apply --credentials-dir DIR [--app-id ID --installation-id ID --key FILE]
                          --slack-app-token-file FILE --slack-bot-token-file FILE --slack-bot-user U...
  provision-github TEAM NAME --repo REPO --workspace CHECKOUT --credentials-dir DIR [--github-app SLUG]
  provision-slack TEAM NAME --repo REPO --workspace CHECKOUT --credentials-dir DIR --config-token-file FILE
  provision TEAM NAME --env-file FILE
  verify TEAM NAME
  run TEAM NAME
  roster TEAM

Run onboard without --apply to generate the GitHub registration link and Slack manifest.
See ENROLLMENT.md for setup and operator approval steps.`;

function parse(args, required, optional = [], flags = [], count = 0) {
  const options = Object.fromEntries([...required, ...optional].map(name => [name, { type: 'string' }]));
  for (const flag of flags) options[flag] = { type: 'boolean' };
  const { values, positionals } = parseArgs({ args, options, allowPositionals: true });
  if (positionals.length !== count) throw new Error('See factory --help for the positional arguments.');
  const missing = required.filter(name => !values[name]);
  if (missing.length) throw new Error('Missing options ' + missing.map(name => '--' + name).join(', '));
  return { values, positionals };
}

async function main([action, ...args]) {
  switch (action) {
    case undefined:
    case '--help':
    case 'help':
      console.log(usage);
      break;
    case 'doctor':
      parse(args, []);
      console.log('Node ' + process.versions.node);
      if (Number(process.versions.node.split('.')[0]) < 22) throw new Error('Install Node.js 22 or later.');
      console.log(command('git', ['--version']));
      console.log(command('sbx', ['version']));
      JSON.parse(command('sbx', ['ls', '--format', 'json']));
      command('sbx', ['secret', 'set-custom', '--help']);
      command('sbx', ['env', 'create', '--help']);
      console.log('Local sandbox inventory, environment templates and custom credential command available.');
      break;
    case 'setup': {
      const { values, positionals: [team] } = parse(args, ['github-org', 'slack-workspace', 'slack-channel'], [], [], 1);
      const result = await setup(team, { organization: values['github-org'], slackWorkspace: values['slack-workspace'],
        slackChannel: values['slack-channel'] });
      console.log('Wrote factory.json with upstream revision ' + result.upstreamCommit);
      break;
    }
    case 'provision': {
      const { values, positionals: [team, name] } = parse(args, ['env-file'], [], [], 2);
      await provision(team, name, values['env-file']);
      break;
    }
    case 'provision-github':
    case 'provision-slack': {
      const required = ['repo', 'workspace', 'credentials-dir'];
      if (action === 'provision-slack') required.push('config-token-file');
      const { values, positionals: [team, name] } = parse(args, required, ['github-app'], [], 2);
      const plan = enrollmentPlan(team, name, { repo: values.repo, workspace: values.workspace, app: values['github-app'] });
      if (action === 'provision-github') {
        const app = await provisionGitHub(plan, values['credentials-dir'], url => console.log('Approve GitHub App registration at ' + url));
        console.log('Install the GitHub App on only ' + plan.repository + ' at https://github.com/apps/' + app.slug + '/installations/new');
      } else {
        const app = await provisionSlack(plan, values['credentials-dir'], values['config-token-file']);
        console.log('Approve Slack installation and create the Socket Mode token at https://api.slack.com/apps/' + app.appId);
      }
      break;
    }
    case 'onboard': {
      const privateOptions = ['app-id', 'installation-id', 'key', 'credentials-dir',
        'slack-app-token-file', 'slack-bot-token-file', 'slack-bot-user'];
      const { values, positionals: [team, name] } = parse(args, ['repo', 'workspace'],
        ['runtime', 'role', 'github-app', ...privateOptions], ['apply'], 2);
      const plan = enrollmentPlan(team, name, { repo: values.repo, workspace: values.workspace,
        runtime: values.runtime, role: values.role, app: values['github-app'] });
      if (!values.apply) {
        console.log(JSON.stringify({ name, role: plan.role, sandbox: name, runtime: plan.runtime,
          repository: plan.repository, slackWorkspace: plan.slackWorkspace, slackChannel: plan.slackChannel,
          githubRegistration: plan.githubRegistration, slackManifest: plan.slackManifest }, null, 2));
        break;
      }
      const missing = ['credentials-dir', 'slack-app-token-file', 'slack-bot-token-file', 'slack-bot-user'].filter(option => !values[option]);
      if (missing.length) throw new Error('Missing apply options ' + missing.map(name => '--' + name).join(', '));
      const saved = values['app-id'] && values.key ? {} : githubCredentials(plan, values['credentials-dir']);
      const appId = Number(values['app-id'] ?? saved.appId);
      const key = values.key ?? saved.key;
      if (!key || !Number.isSafeInteger(appId) || appId <= 0) throw new Error('Provision a GitHub App or supply its App ID and key.');
      const privateKey = realpathSync(key);
      checkPrivateFile(privateKey);
      const installationId = values['installation-id'] ? Number(values['installation-id']) :
        await discoverInstallation({ appId, repository: plan.repository }, readFileSync(privateKey));
      const record = await enroll(plan, { appId, installationId,
        key: privateKey, credentialsDir: values['credentials-dir'], slackAppTokenFile: values['slack-app-token-file'],
        slackBotTokenFile: values['slack-bot-token-file'], slackBotUser: values['slack-bot-user'] });
      console.log('Verified GitHub and Slack in ' + record.sandbox + ' and wrote team/agents.json.');
      break;
    }
    case 'verify': {
      const { positionals: [team, name] } = parse(args, [], [], [], 2);
      verify(team, name);
      console.log('Verified GitHub and Slack in ' + name + '.');
      break;
    }
    case 'run': {
      const { positionals: [team, name] } = parse(args, [], [], [], 2);
      launch(team, name);
      break;
    }
    case 'roster': {
      const { positionals: [team] } = parse(args, [], [], [], 1);
      console.log(roster(team));
      break;
    }
    default:
      throw new Error('Unknown command. See factory --help.');
  }
}

main(process.argv.slice(2)).catch(error => {
  console.error('factory: ' + error.message);
  process.exitCode = 1;
});

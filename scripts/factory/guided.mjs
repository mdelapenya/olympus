import { readFileSync, realpathSync } from 'node:fs';
import { parseEnv } from 'node:util';
import { checkPrivateFile, discoverInstallation } from '../../github/provider.mjs';
import { enroll, enrolledRuntime, enrollmentPlan, factoryRoot, privateInput, setup, slack, verify, writeSandboxEnvironment } from './enrollment.mjs';
import { githubCredentials, provisionGitHub, provisionSlack } from './provision.mjs';

export async function provision(directory, name, envFile, announce = console.log) {
  const file = realpathSync(envFile);
  checkPrivateFile(file);
  const settings = parseEnv(readFileSync(file, 'utf8'));
  const { FACTORY_GITHUB_ORG: organization, FACTORY_REPO: repo, FACTORY_WORKSPACE: workspace,
    FACTORY_CREDENTIALS_DIR: credentialsDir, FACTORY_RUNTIME: runtime, FACTORY_ROLE: role,
    FACTORY_GITHUB_APP: app, FACTORY_SLACK_WORKSPACE: slackWorkspace, FACTORY_SLACK_CHANNEL: slackChannel,
    SLACK_CONFIG_TOKEN_FILE: slackConfig, SLACK_APP_TOKEN_FILE: slackApp, SLACK_BOT_TOKEN_FILE: slackBot } = settings;
  if (!['codex', 'claude'].includes(runtime)) throw new Error('Choose a coding agent in the env file: FACTORY_RUNTIME=codex or FACTORY_RUNTIME=claude.');
  if (![organization, repo, workspace, credentialsDir, slackWorkspace].every(Boolean)) {
    throw new Error('Fill in the GitHub organization, repository, checkout, credential directory, and Slack workspace in the env file.');
  }
  const mounts = [realpathSync(directory), realpathSync(workspace), realpathSync(factoryRoot)];
  privateInput(file, mounts);
  const currentRuntime = enrolledRuntime(directory, name);
  if (currentRuntime) {
    if (runtime !== currentRuntime) throw new Error('The engineer is already enrolled with the ' + currentRuntime + ' runtime.');
    verify(directory, name);
    const plan = enrollmentPlan(directory, name, { repo, workspace, runtime, role, app });
    announce('Sandbox template: ' + writeSandboxEnvironment(plan, credentialsDir));
    announce('Enrollment is complete and verified. Use factory run to attach to the sandbox.');
    return;
  }
  // App registration can precede channel creation. Enrollment requires the channel.
  await setup(directory, { organization, slackWorkspace, slackChannel: slackChannel || undefined, allowMissingChannel: true });
  const plan = enrollmentPlan(directory, name, { repo, workspace, runtime, role, app, allowMissingChannel: true });
  announce('Sandbox template: ' + writeSandboxEnvironment(plan, credentialsDir));
  const github = await provisionGitHub(plan, credentialsDir, url => announce('Open this link to approve GitHub App registration: ' + url));
  const saved = githubCredentials(plan, credentialsDir);
  const key = readFileSync(saved.key);
  let installationId;
  try {
    installationId = await discoverInstallation({ appId: github.appId, repository: plan.repository }, key);
  } catch (error) {
    if (error.status !== 404) throw error;
    announce('Install the GitHub App on only ' + plan.repository + ' at https://github.com/apps/' + github.slug + '/installations/new');
  }
  const slackRegistration = await provisionSlack(plan, credentialsDir, slackConfig);
  if (!slackRegistration) {
    announce('Generate a token under Your App Configuration Tokens at https://api.slack.com/apps. Save it in a mode-600 file and set SLACK_CONFIG_TOKEN_FILE.');
  } else if (!slackChannel || !slackApp || !slackBot) {
    announce('Install the Slack App in your workspace at https://api.slack.com/apps/' + slackRegistration.appId);
    announce('Create an App-Level Token with connections:write in Basic Information. Set SLACK_APP_TOKEN_FILE and SLACK_BOT_TOKEN_FILE to private mode-600 files.');
    announce('Invite the bot to the channel and set FACTORY_SLACK_CHANNEL to that channel ID.');
  }
  if (!installationId || !slackRegistration || !slackChannel || !slackApp || !slackBot) {
    announce('Run the same provision command again after completing these steps.');
    return;
  }
  const botToken = privateInput(slackBot, mounts);
  const bot = await slack('auth.test', readFileSync(botToken, 'utf8').trim());
  await enroll(plan, { appId: github.appId, installationId, key: saved.key, credentialsDir,
    slackAppTokenFile: privateInput(slackApp, mounts), slackBotTokenFile: botToken, slackBotUser: bot.user_id });
  announce('Verified GitHub and Slack in ' + name + ' (' + runtime + ') and wrote team/agents.json. Use factory run to attach.');
}

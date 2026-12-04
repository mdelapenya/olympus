import { readFileSync } from 'node:fs';

const [platform, name, homepage] = process.argv.slice(2);
const validName = /^[a-z][a-z0-9-]{1,39}$/;
function githubManifest() {
  const url = new URL(homepage);
  if (url.protocol !== 'https:' || url.username || url.password) throw new Error();
  const { permissions } = JSON.parse(readFileSync(new URL('../github/examples/provider.json', import.meta.url), 'utf8'));
  return {
    name,
    url: url.href,
    description: 'Repository identity for a software factory agent.',
    public: false,
    hook_attributes: { url: url.href, active: false },
    default_permissions: permissions,
    default_events: [],
  };
}

function slackManifest() {
  return {
    display_information: { name, description: 'Software factory coordination bot.' },
    features: { bot_user: { display_name: name, always_online: false } },
    oauth_config: { scopes: { bot: ['app_mentions:read', 'channels:history', 'groups:history', 'chat:write'] } },
    settings: {
      socket_mode_enabled: true,
      org_deploy_enabled: false,
      token_rotation_enabled: false,
      event_subscriptions: { bot_events: ['app_mention'] },
    },
  };
}

try {
  if (!validName.test(name ?? '') || !['github', 'slack'].includes(platform)) throw new Error();
  console.log(JSON.stringify(platform === 'github' ? githubManifest() : slackManifest(), null, 2));
} catch {
  console.error('usage: node scripts/manifest.mjs github APP-SLUG HTTPS-HOMEPAGE | slack BOT-NAME');
  process.exitCode = 2;
}

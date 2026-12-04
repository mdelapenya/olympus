import assert from 'node:assert/strict';
import { spawnSync } from 'node:child_process';
import test from 'node:test';

const script = new URL('../scripts/manifest.mjs', import.meta.url);
const run = (...args) => spawnSync(process.execPath, [script.pathname, ...args], { encoding: 'utf8' });

test('GitHub example generates a private app profile with no webhooks', () => {
  const output = run('github', 'example-builder', 'https://example.com/factory');
  assert.equal(output.status, 0);
  const app = JSON.parse(output.stdout);
  assert.equal(app.public, false);
  assert.equal(app.hook_attributes.active, false);
  assert.equal(app.default_permissions.actions, 'read');
  assert.equal(app.default_permissions.administration, undefined);
  assert.deepEqual(app.default_events, []);
});

test('Slack example generates a Socket Mode app mention profile', () => {
  const output = run('slack', 'example-builder');
  assert.equal(output.status, 0);
  const app = JSON.parse(output.stdout);
  assert.equal(app.settings.socket_mode_enabled, true);
  assert.deepEqual(app.settings.event_subscriptions.bot_events, ['app_mention']);
  assert.ok(app.oauth_config.scopes.bot.includes('chat:write'));
});

test('manifest generator rejects invalid names and non-HTTPS GitHub homepages', () => {
  assert.equal(run('slack', 'bad name').status, 2);
  assert.equal(run('github', 'example-builder', 'http://example.com').status, 2);
});

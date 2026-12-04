import assert from 'node:assert/strict';
import { execFileSync, spawnSync } from 'node:child_process';
import { copyFileSync, mkdirSync, mkdtempSync, rmSync, symlinkSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import test from 'node:test';

function fixture(t) {
  const root = mkdtempSync(join(tmpdir(), 'factory-federation-'));
  t.after(() => rmSync(root, { recursive: true, force: true }));
  const base = join(root, 'base');
  const extension = join(root, 'team-repo');
  mkdirSync(join(base, 'scripts'), { recursive: true });
  mkdirSync(extension);
  const loader = join(base, 'scripts', 'factory-context.mjs');
  copyFileSync(new URL('../scripts/factory-context.mjs', import.meta.url), loader);
  const git = (...args) => execFileSync('git', args, { cwd: base, encoding: 'utf8' }).trim();
  git('init', '-q');
  for (const [file, text] of [['NORMS.md', 'original factory norms'], ['LOOPS.md', 'original factory loops']]) {
    writeFileSync(join(base, file), text);
  }
  git('add', '.');
  git('-c', 'user.name=Fixture', '-c', 'user.email=fixture', '-c', 'commit.gpgsign=false', 'commit', '-qm', 'Fixture');
  const pin = git('rev-parse', 'HEAD');
  const settings = upstreamCommit => writeFileSync(join(extension, 'factory.json'), JSON.stringify({ version: 1, upstreamCommit }));
  settings(pin);
  return { base, extension, root, settings, run: () => spawnSync(process.execPath, [loader, extension, 'engineer', 'builder'],
    { encoding: 'utf8', env: { ...process.env, FACTORY_UPSTREAM: base } }) };
}

test('loads the pinned rules and the team additions without modifying either checkout', t => {
  const f = fixture(t);
  writeFileSync(join(f.base, 'NORMS.md'), 'uncommitted factory change');
  writeFileSync(join(f.extension, 'NORMS.md'), 'local team policy');
  mkdirSync(join(f.extension, 'roles'));
  writeFileSync(join(f.extension, 'roles', 'engineer.md'), 'local role policy');
  const result = f.run();
  assert.equal(result.status, 0, result.stderr);
  assert.match(result.stdout, /original factory norms[\s\S]+original factory loops[\s\S]+local team policy[\s\S]+local role policy/);
  assert.doesNotMatch(result.stdout, /uncommitted factory change/);
});

test('refuses missing pins and documents that symlink outside the extension', t => {
  const f = fixture(t);
  writeFileSync(join(f.root, 'outside.md'), 'outside content');
  symlinkSync(join(f.root, 'outside.md'), join(f.extension, 'NORMS.md'));
  assert.equal(f.run().status, 1);
  assert.doesNotMatch(f.run().stdout, /outside content/);
  f.settings('c'.repeat(40));
  assert.match(f.run().stderr, /Pinned factory commit is missing/);
});

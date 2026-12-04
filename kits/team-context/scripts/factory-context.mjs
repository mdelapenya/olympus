#!/usr/bin/env node
import { execFileSync } from 'node:child_process';
import { lstatSync, readFileSync, realpathSync } from 'node:fs';
import { join, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';

const upstream = process.env.FACTORY_UPSTREAM
  ? resolve(process.env.FACTORY_UPSTREAM)
  : fileURLToPath(new URL('../../../', import.meta.url));
const slug = /^[a-z][a-z0-9-]*$/;
const maxBytes = 256 * 1024;

function git(args) {
  return execFileSync('git', args, { cwd: upstream, encoding: 'utf8', maxBuffer: maxBytes, stdio: ['ignore', 'pipe', 'pipe'] }).trim();
}

function local(root, path) {
  const full = join(root, path);
  try {
    const stat = lstatSync(full);
    if (realpathSync(full) !== full || !stat.isFile() || stat.size > maxBytes) {
      throw new Error('Extension document must be a regular file inside the extension: ' + path);
    }
    return readFileSync(full, 'utf8').trim();
  } catch (error) {
    if (error.code === 'ENOENT') return '';
    throw error;
  }
}

function build(root, role, member) {
  const settings = JSON.parse(local(root, 'factory.json'));
  const pin = settings?.upstreamCommit;
  if (settings?.version !== 1 || typeof pin !== 'string' || !/^(?:[a-f0-9]{40}|[a-f0-9]{64})$/.test(pin)) {
    throw new Error('Set version 1 and pin a full upstream commit in factory.json.');
  }
  let resolved;
  try { resolved = git(['rev-parse', '--verify', pin + '^{commit}']); }
  catch { throw new Error('Pinned factory commit is missing from this upstream checkout. Fetch it before continuing.'); }
  if (resolved !== pin) throw new Error('Factory pin must name a commit directly.');
  const source = new Set(git(['ls-tree', '-r', '--name-only', pin]).split('\n'));
  const paths = ['ORG.md', 'ACCOUNTS.md', 'CHANNELS.md', 'NORMS.md', 'LOOPS.md', 'roles/' + role + '.md'];
  if (member) paths.push('team/' + member + '/README.md', 'team/' + member + '/soul.md');
  if (!source.has('NORMS.md') || !source.has('LOOPS.md')) throw new Error('Pinned factory commit predates reusable norms and loops.');
  const docs = ['# Factory context', 'Upstream revision: ' + pin];
  for (const [layer, read] of [
    ['Upstream', path => source.has(path) ? git(['show', pin + ':' + path]) : ''],
    ['Team extension', path => local(root, path)],
  ]) {
    for (const path of paths) {
      const body = read(path);
      if (body) docs.push('## ' + layer + ' · ' + path + '\n\n' + body);
    }
  }
  return docs.join('\n\n') + '\n';
}

try {
  const [base, role, member, ...extra] = process.argv.slice(2);
  if (!base || !slug.test(role ?? '') || member && !slug.test(member) || extra.length) {
    throw new Error('usage: factory-context.mjs EXTENSION-DIR ROLE [TEAM-MEMBER]');
  }
  process.stdout.write(build(realpathSync(base), role, member));
} catch (error) {
  console.error('factory-context: ' + error.message);
  process.exitCode = 1;
}

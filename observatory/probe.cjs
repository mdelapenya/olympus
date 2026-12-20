// Runs locally or via SSH on stdin. Only opaque fingerprints and counts leave here.
const { execFile } = require('node:child_process');
const { promisify } = require('node:util');
const { lstat } = require('node:fs/promises');
const { createHash } = require('node:crypto');

const hash = (data) => createHash('sha256').update(data).digest('hex');
async function git(cwd, ...args) {
  const { stdout } = await promisify(execFile)(
    'git',
    ['--no-optional-locks', '-c', 'core.fsmonitor=false', ...args],
    { cwd, timeout: 4000, maxBuffer: 2 ** 22 },
  );
  return stdout;
}

async function sample(cwd) {
  const entries = (
    await git(
      cwd,
      'status',
      '--porcelain=v1',
      '-z',
      '--no-renames',
      '--untracked-files=all',
      '--ignore-submodules=all',
    )
  )
    .split('\0')
    .filter(Boolean);
  const digest = createHash('sha256');
  for (const entry of entries) {
    const stat = await lstat(cwd + '/' + entry.slice(3)).catch(() => null);
    digest.update(JSON.stringify([entry, stat?.mtimeMs, stat?.size]));
  }
  const last = await git(cwd, 'reflog', '-1', '--format=%H %gs', 'HEAD').catch(() => '');
  return {
    id: hash(cwd),
    files: entries.length,
    fingerprint: digest.digest('hex'),
    head: hash(last.slice(0, 40)),
    commit: /^[a-f0-9]+ commit(?: \([^)]+\))?:/.test(last),
  };
}

async function main() {
  const list = await git('.', 'worktree', 'list', '--porcelain', '-z');
  const paths = list
    .split('\0\0')
    .filter((x) => x.startsWith('worktree ') && !x.includes('\0prunable '))
    .map((x) => x.split('\0')[0].slice(9));
  const total = paths.length;
  const limit = Number(process.argv[2]);
  if (limit && paths.length > limit) {
    const primary = paths.shift();
    const times = await Promise.all(
      paths.map(async (path) => ({
        path,
        time: (await lstat(path).catch(() => null))?.mtimeMs || 0,
      })),
    );
    paths.length = 0;
    paths.push(
      primary,
      ...times
        .sort((a, b) => b.time - a.time)
        .slice(0, limit - 1)
        .map((x) => x.path),
    );
  }
  const trees = [];
  let skipped = 0;
  async function worker() {
    while (paths.length) {
      const path = paths.shift();
      try {
        trees.push(await sample(path));
      } catch {
        skipped++;
      }
    }
  }
  await Promise.all([worker(), worker()]);
  if (!trees.length) throw Error();
  console.log(JSON.stringify({ trees, skipped, total }));
}
main().catch(() => {
  process.exitCode = 1;
});

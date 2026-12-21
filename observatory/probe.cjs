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

// Fixed, metadata-only query. No thread titles, item bodies or command output.
function recentActivity() {
  const path = require('node:path').join(require('node:os').homedir(), '.t3/userdata/statev2.sqlite');
  const root = Buffer.from(process.cwd()).toString('hex');
  const sql = `WITH recent AS MATERIALIZED (
    SELECT t.thread_id FROM orchestration_v2_projection_threads t
    JOIN projection_projects p USING(project_id)
    WHERE p.workspace_root=CAST(X'${root}' AS TEXT)
      AND p.deleted_at IS NULL AND t.deleted_at IS NULL
    ORDER BY t.updated_at DESC LIMIT 8
  ), observations AS (
    SELECT i.type, i.status, i.updated_at AS stamp, NULL AS child
    FROM orchestration_v2_projection_turn_items i WHERE i.rowid IN (
      SELECT j.rowid FROM recent t JOIN orchestration_v2_projection_turn_items j
        ON j.rowid IN (SELECT rowid FROM orchestration_v2_projection_turn_items
          WHERE thread_id=t.thread_id ORDER BY ordinal DESC LIMIT 16)
    )
    UNION ALL
    SELECT 'turn', p.status, COALESCE(p.completed_at,p.started_at), NULL
    FROM recent t JOIN orchestration_v2_projection_provider_turns p
      ON p.rowid IN (SELECT rowid FROM orchestration_v2_projection_provider_turns
        WHERE thread_id=t.thread_id ORDER BY started_at DESC, rowid DESC LIMIT 3)
    UNION ALL
    SELECT 'session', s.status, s.updated_at, NULL
    FROM recent t JOIN orchestration_v2_projection_provider_sessions s USING(thread_id)
    UNION ALL
    SELECT 'subagent', 'started', a.started_at, a.subagent_id
    FROM recent t JOIN orchestration_v2_projection_subagents a USING(thread_id)
    UNION ALL
    SELECT 'subagent', a.status, COALESCE(a.completed_at,a.updated_at), a.subagent_id
    FROM recent t JOIN orchestration_v2_projection_subagents a USING(thread_id)
    WHERE a.status NOT IN ('running','started')
  ), ranked AS (
  SELECT type,status,stamp,child,row_number() OVER (PARTITION BY type ORDER BY stamp DESC) AS position FROM observations
  WHERE type IN ('turn','command_execution','file_change','dynamic_tool','todo_list','web_search','session','subagent','mcp_tool_call')
    AND status IN ('completed','running','failed','waiting','cancelled','started','ready','stopped','interrupted','queued','starting')
    AND stamp >= strftime('%Y-%m-%dT%H:%M:%fZ','now','-24 hours')
  ) SELECT type,status,stamp,child FROM ranked WHERE position<=12 ORDER BY stamp DESC`;
  let db;
  try {
    const [major, minor] = process.versions.node.split('.').map(Number);
    let rows;
    if (major > 22 || (major === 22 && minor >= 13)) {
      db = new (require('node:sqlite').DatabaseSync)(path, { readOnly: true });
      rows = db.prepare(sql).all();
    } else {
      const out = require('node:child_process').execFileSync(
        'sqlite3',
        ['-init', '/dev/null', '-readonly', '-json', path],
        { input: sql + ';', timeout: 1500, stdio: ['pipe', 'pipe', 'ignore'] },
      );
      rows = JSON.parse(out.toString() || '[]');
    }
    return rows.map(({ type, status, stamp, child }) => ({
      type,
      status,
      at: Date.parse(stamp),
      child: child ? hash(root + child).slice(0, 6) : undefined,
    }));
  } catch {
    return null;
  } finally {
    db?.close();
  }
}

async function main() {
  const activity = process.argv[3] === 't3' ? recentActivity() : undefined;
  const list = await git('.', 'worktree', 'list', '--porcelain', '-z').catch(() => '');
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

  if (!trees.length && !activity?.length) throw Error();
  console.log(JSON.stringify({ trees, skipped, total, activity }));
}
main().catch(() => {
  process.exitCode = 1;
});

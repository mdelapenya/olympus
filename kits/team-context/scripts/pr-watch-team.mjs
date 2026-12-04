#!/usr/bin/env node
import { spawnSync } from 'node:child_process';
import { mkdirSync, mkdtempSync, readFileSync, renameSync, rmSync, writeFileSync } from 'node:fs';
import { homedir } from 'node:os';
import { join } from 'node:path';
import { setTimeout } from 'node:timers/promises';
import { fileURLToPath } from 'node:url';

const here = fileURLToPath(new URL('.', import.meta.url));
const root = join(process.env.XDG_STATE_HOME || join(homedir(), '.local/state'), 'software-factory/pr-watch');
const statusDir = process.env.PR_WATCH_STATUS_DIR || join(root, 'status');
let roster;
try {
  const rows = readFileSync(process.env.PR_WATCH_ROSTER, 'utf8').trim().split('\n');
  if (rows.shift() !== 'member\tapp') throw new Error();
  roster = rows.map(row => row.trim().split('\t'));
  if (!roster.length || !roster.every(row => row.length === 2 && /^[a-z0-9]+$/.test(row[0]) && /^[a-z0-9-]+$/.test(row[1]))
    || new Set(roster.map(row => row[0])).size !== roster.length
    || new Set(roster.map(row => row[1])).size !== roster.length) throw new Error();
} catch {
  console.error('pr-watch-team: set PR_WATCH_ROSTER to a TSV with member and app columns.');
  process.exit(2);
}
const memberByLogin = new Map(roster.map(([member, login]) => [login, member]));
const repos = [...new Set((process.env.PR_WATCH_REPOS || '').trim().toLowerCase().split(/\s+/))];
const interval = 300_000;
const staleAfter = 4 * interval;
const overdueAfter = 2 * 60 * 60_000;

function run(command, args, env = process.env) {
  return spawnSync(command, args, { encoding: 'utf8', env, timeout: 60_000, maxBuffer: 16 * 1024 * 1024 });
}

function discover() {
  const pulls = new Map();
  const failures = new Set();
  for (const repo of repos) {
    try {
      const result = run('gh', ['api', '--paginate', `repos/${repo}/pulls?state=open&per_page=100`,
        '--jq', '.[] | [.number, .user.login, .body] | @json']);
      if (result.status !== 0) throw new Error('GitHub read failed');
      const found = new Map();
      for (const row of result.stdout.split('\n').filter(Boolean)) {
        const [number, login, body] = JSON.parse(row);
        if (!Number.isSafeInteger(number) || number < 1 || typeof login !== 'string') {
          throw new Error('Invalid pull request');
        }
        const author = memberByLogin.get(login.toLowerCase().replace(/\[bot\]$/, ''));
        const line = (body || '').split(/\r?\n/, 3).find((value) => /^(Reviewers|Revisoras):/i.test(value));
        const reviewers = (line?.match(/@[a-z\d-]+/gi) || [])
          .map((login) => memberByLogin.get(login.slice(1).toLowerCase())).filter(Boolean);
        found.set(`${repo}#${number}`, new Set([author, ...reviewers].filter(Boolean)));
      }
      for (const [key, owners] of found) pulls.set(key, owners);
    } catch {
      failures.add(repo);
    }
  }
  return { pulls, failures };
}

function readStatus(dir, member) {
  try {
    const record = JSON.parse(readFileSync(join(dir, member + '.json'), 'utf8'));
    if (!record.entries || typeof record.entries !== 'object' || Array.isArray(record.entries) ||
        !Number.isFinite(record.updatedAt) || (record.failedRepos && !Array.isArray(record.failedRepos))) {
      throw new Error('Invalid watch record');
    }
    return record;
  } catch (error) {
    if (error.code === 'ENOENT') return { updatedAt: 0, entries: {} };
    throw error;
  }
}

function saveStatus(dir, member, record, mode = 0o600) {
  mkdirSync(dir, { recursive: true, mode: 0o700 });
  const scratch = mkdtempSync(join(dir, '.watch-'));
  try {
    const file = join(scratch, 'status.json');
    writeFileSync(file, JSON.stringify(record) + '\n', { mode });
    renameSync(file, join(dir, member + '.json'));
  } finally {
    rmSync(scratch, { recursive: true, force: true });
  }
}

function observe(member, key, previous) {
  const [repo, number] = key.split('#');
  const result = run('sh', [join(here, 'pr-watch.sh'), 'watch', repo, number, '1', '0'],
    { ...process.env, PR_WATCH_OWNER: member });
  const now = Date.now();
  if (result.status === 3) return { checkedAt: now, status: 'current' };
  const token = result.stdout?.match(/^delivery (prw\.[a-z\d]+)$/im)?.[1];
  const head = result.stdout?.match(/^head ([a-f\d]{40})$/im)?.[1];
  const state = result.stdout?.match(/^state (OPEN|CLOSED|MERGED)$/m)?.[1];
  if (result.status === 0 && token && head && state) {
    return { checkedAt: previous?.token === token ? previous.checkedAt : now, status: 'pending', token, head, state,
      pendingSince: previous?.token === token ? previous.pendingSince : now };
  }
  return { ...previous, status: 'failed' };
}

function scan(member) {
  const local = join(root, 'team');
  const previous = readStatus(local, member).entries;
  const { pulls, failures } = discover();
  const expected = new Set([...pulls].filter(([, owners]) => owners.has(member)).map(([key]) => key));
  // Retain registrations across discovery failures and through the final
  // closed/merged delivery. A still-open reassignment belongs to its new owner.
  for (const key of Object.keys(previous)) {
    if (validKey(key) && !pulls.has(key)) expected.add(key);
  }
  const entries = {};
  const notices = [];
  for (const key of [...expected].sort()) {
    const entry = observe(member, key, previous[key]);
    if (!pulls.has(key) && !failures.has(key.split('#')[0]) && entry.status === 'current') continue;
    entries[key] = entry;
    if (entry.status === 'pending') notices.push(`${key} ${entry.state} head ${entry.head} delivery ${entry.token}`);
    if (entry.status === 'failed') notices.push(`${key} watch check failed`);
  }
  const record = { updatedAt: Date.now(), entries, failedRepos: [...failures] };
  saveStatus(local, member, record);
  saveStatus(statusDir, member, record, process.env.PR_WATCH_STATUS_DIR ? 0o640 : 0o600);
  for (const repo of failures) notices.push(`${repo} open PR discovery failed`);
  return notices;
}

function validKey(key) {
  const [repo, number, extra] = key.split('#');
  return extra === undefined && repos.includes(repo) && /^[1-9]\d*$/.test(number || '');
}

function audit() {
  const { pulls, failures } = discover();
  const now = Date.now();
  const issues = [...failures].map((repo) => `${repo} open PR discovery failed`);
  for (const [member] of roster) {
    let receipt;
    try {
      receipt = readStatus(statusDir, member);
    } catch {
      issues.push(`${member} watch receipt unreadable`);
      continue;
    }
    const expected = [...pulls].filter(([, owners]) => owners.has(member)).map(([key]) => key);
    for (const repo of new Set(expected.map((key) => key.split('#')[0]))) {
      if (receipt.failedRepos?.includes(repo)) issues.push(`${repo} ${member} open PR discovery failed`);
    }
    for (const key of expected) {
      const entry = receipt.entries[key];
      if (!entry) issues.push(`${key} ${member} missing watch receipt`);
      else if (entry.status === 'failed') issues.push(`${key} ${member} watch check failed`);
      else if (now - receipt.updatedAt > staleAfter) issues.push(`${key} ${member} watch receipt stale`);
    }
    for (const [key, entry] of Object.entries(receipt.entries)) {
      if (validKey(key) && (!pulls.has(key) || pulls.get(key).has(member)) &&
          entry?.token && now - entry.pendingSince >= overdueAfter) {
        issues.push(`${key} ${member} overdue delivery ${entry.token}`);
      }
    }
  }
  return issues.sort();
}

const [mode, member, limit = '7000', ...extra] = process.argv.slice(2);
if (!repos.every((repo) => /^[a-z0-9][a-z0-9-]*\/[a-z\d][a-z\d._-]*$/.test(repo)) ||
    !['audit', 'scan', 'watch'].includes(mode) || extra.length ||
    (mode === 'audit' ? member !== undefined : !roster.some(([name]) => name === member)) ||
    !/^\d{1,5}$/.test(limit)) {
  console.error('usage: node scripts/pr-watch-team.mjs audit | scan <member> | watch <member> [seconds]');
  process.exit(2);
}

try {
  if (mode === 'audit') {
    for (const issue of audit()) console.log(issue);
  } else {
    const deadline = Date.now() + Number(limit) * 1000;
    for (;;) {
      const notices = scan(member);
      if (notices.length) {
        for (const notice of notices) console.log(notice);
        break;
      }
      if (mode === 'scan') break;
      const remaining = deadline - Date.now();
      if (remaining <= 0) {
        process.exitCode = 3;
        break;
      }
      await setTimeout(Math.min(interval, remaining));
    }
  }
} catch (error) {
  console.error(`pr-watch-team: ${error.message}`);
  process.exitCode = 1;
}

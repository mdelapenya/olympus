import { lstat, open } from 'node:fs/promises';
import { constants } from 'node:fs';
import { join } from 'node:path';

// Only a roster alias is accepted. Never follow profile directories or files
// supplied as symlinks by the team checkout.
async function readProfile(root, name, filename, limit) {
  if (!root || !/^[a-zA-Z0-9][a-zA-Z0-9_-]{0,62}$/.test(name)) return null;
  try {
    const team = join(root, 'team');
    if (!(await lstat(team)).isDirectory()) return null;
    const directory = join(team, name.toLowerCase());
    if (!(await lstat(directory)).isDirectory()) return null;
    const file = await open(
      join(directory, filename),
      constants.O_RDONLY | constants.O_NOFOLLOW | constants.O_NONBLOCK,
    );
    try {
      const info = await file.stat();
      if (!info.isFile() || info.size > limit) return null;
      return await file.readFile();
    } finally {
      await file.close();
    }
  } catch {
    return null;
  }
}

export async function soul(root, name) {
  return (await readProfile(root, name, 'soul.md', 128 * 1024))?.toString('utf8') ?? null;
}

export async function portrait(root, name) {
  const data = await readProfile(root, name, 'portrait.png', 10 * 1024 * 1024);
  const signature = Buffer.from('89504e470d0a1a0a', 'hex');
  return data?.subarray(0, 8).equals(signature) ? data : null;
}

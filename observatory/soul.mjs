import { lstat, open } from 'node:fs/promises';
import { constants } from 'node:fs';
import { join } from 'node:path';

// Only a roster alias is accepted. Never follow profile directories or files
// supplied as symlinks by the team checkout.
export async function soul(root, name) {
  if (!root || !/^[a-zA-Z0-9][a-zA-Z0-9_-]{0,62}$/.test(name)) return null;
  try {
    const team = join(root, 'team');
    if (!(await lstat(team)).isDirectory()) return null;
    const directory = join(team, name.toLowerCase());
    if (!(await lstat(directory)).isDirectory()) return null;
    const file = await open(
      join(directory, 'soul.md'),
      constants.O_RDONLY | constants.O_NOFOLLOW | constants.O_NONBLOCK,
    );
    try {
      const info = await file.stat();
      if (!info.isFile() || info.size > 128 * 1024) return null;
      return await file.readFile('utf8');
    } finally {
      await file.close();
    }
  } catch {
    return null;
  }
}

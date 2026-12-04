#!/bin/sh
set -eu

[ "$#" = 3 ] || { echo 'usage: bind-slack.sh SANDBOX PRIVATE-APP-TOKEN-FILE PRIVATE-BOT-TOKEN-FILE' >&2; exit 2; }
sandbox=$1
case "$sandbox" in ''|*[!a-zA-Z0-9.-]*) exit 2;; esac
root=$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)
# Validate both files before changing the first binding.
node --input-type=module - "$root" "$2" "$3" <<'NODE'
import { readFileSync, realpathSync } from 'node:fs';
import { pathToFileURL } from 'node:url';
const [root, app, bot] = process.argv.slice(2);
const { checkPrivateFile } = await import(pathToFileURL(root + '/github/provider.mjs'));
try {
  for (const [file, kind] of [[app, /^xapp-[A-Za-z0-9-]+$/], [bot, /^xoxb-[A-Za-z0-9-]+$/]]) {
    checkPrivateFile(realpathSync(file));
    if (!kind.test(readFileSync(file, 'utf8').trim())) throw new Error();
  }
} catch {
  console.error('Expected private files containing the Slack app-level and bot tokens.');
  process.exitCode = 1;
}
NODE
# Values are supplied on stdin and stored by the host. The guest sees placeholders.
sbx secret set-custom --sandbox "$sandbox" --host slack.com --header Authorization --env SLACK_APP_TOKEN --value-stdin < "$2"
sbx secret set-custom --sandbox "$sandbox" --host slack.com --header Authorization --env SLACK_BOT_TOKEN --value-stdin < "$3"

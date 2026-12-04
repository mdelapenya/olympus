#!/bin/sh
set -eu

cd "$(dirname "$0")/.."
root=$(mktemp -d)
root=$(cd "$root" && pwd -P)
name="olympus-ci-$(basename "$root" | tr '[:upper:]' '[:lower:]' | tr -cd 'a-z0-9' | cut -c1-24)"
template="$root/state/$name-sandbox/sbxenv.yaml"
creation_attempted=0
cleanup() {
  result=$?
  trap - EXIT
  if [ "$creation_attempted" = 1 ]; then
    sbx env rm --force --skip-host-commands "$template" || result=1
  fi
  rm -rf "$root"
  exit "$result"
}
trap cleanup EXIT
mkdir "$root/product" "$root/team"
mkdir -m 700 "$root/state"
git init -q "$root/product"
git init -q "$root/team"
git -C "$root/product" remote add origin https://github.com/example-org/example-service.git
node scripts/factory.mjs setup "$root/team" --github-org example-org --slack-workspace TEXAMPLE --slack-channel CEXAMPLE
node --input-type=module - "$root" "$name" <<'NODE'
import { enrollmentPlan, writeSandboxEnvironment } from './scripts/factory/enrollment.mjs';
const [root, name] = process.argv.slice(2);
const plan = enrollmentPlan(root + '/team', name, {
  repo: 'example-service', workspace: root + '/product', runtime: 'codex', app: 'example-org-builder',
});
writeSandboxEnvironment(plan, root + '/state');
NODE
creation_attempted=1
sbx env create --force --skip-host-commands "$template"
sbx exec "$name" -- node /usr/share/sandbox/kit/team-context/scripts/factory-context.mjs /workspace/factory-team engineer "$name" > "$root/context"
grep -q '^# Factory context$' "$root/context"
sbx exec "$name" -- sh -c 'test "$FACTORY_ROLE" = engineer && test "$FACTORY_SLACK_CHANNEL" = CEXAMPLE && gh --version >/dev/null'

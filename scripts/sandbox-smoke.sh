#!/bin/sh
set -eu

cd "$(dirname "$0")/.."
sh scripts/prepare-agent-kits.sh "${SANDBOX_GOARCH:-$(go env GOARCH)}"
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
GOTOOLCHAIN=go1.25.6 GOFLAGS=-buildvcs=false go build -o "$root/olympus" ./cmd/olympus
"$root/olympus" factory setup "$root/team" --github-org example-org --slack-workspace TEXAMPLE --slack-channel CEXAMPLE
"$root/olympus" factory sandbox-template "$root/team" "$name" \
  --repo example-service --workspace "$root/product" --runtime codex \
  --github-app example-org-builder --credentials-dir "$root/state"
creation_attempted=1
sbx env create --force --skip-host-commands "$template"
sbx exec "$name" -- /usr/share/sandbox/kit/team-context/olympus-agent team context /workspace/factory-team engineer "$name" > "$root/context"
grep -q '^# Factory context$' "$root/context"
sbx exec "$name" -- sh -c 'test "$FACTORY_ROLE" = engineer && test "$FACTORY_SLACK_CHANNEL" = CEXAMPLE && gh --version >/dev/null'
sbx exec "$name" -- sh -c '
  status=0
  /usr/share/sandbox/kit/slack-socket-mode/olympus-agent slack-listen 0 CEXAMPLE || status=$?
  test "$status" -eq 2
'

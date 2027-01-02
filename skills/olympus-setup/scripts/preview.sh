#!/bin/sh
# A disposable exercise using the same operator CLI as guided enrollment.
set -eu
umask 077
if [ "$#" -ne 0 ]; then
  echo 'Usage: sh skills/olympus-setup/scripts/preview.sh' >&2
  exit 2
fi
test -f cmd/olympus/main.go && test -f federation/example/roles/engineer.md || {
  echo 'Run from the Olympus source checkout.' >&2
  exit 1
}
# Do not redirect temporary Git operations into an inherited worktree.
unset GIT_DIR GIT_WORK_TREE GIT_INDEX_FILE GIT_COMMON_DIR GIT_OBJECT_DIRECTORY GIT_ALTERNATE_OBJECT_DIRECTORIES
root=$(git rev-parse --show-toplevel)
cd "$root"
tmp=$(mktemp -d "${TMPDIR:-/tmp}/olympus-preview.XXXXXXXX")
trap 'rm -rf "$tmp"' EXIT
trap 'exit 1' HUP INT TERM
cli="$tmp/olympus"
GOTOOLCHAIN=go1.25.6 CGO_ENABLED=0 go build -trimpath -o "$cli" ./cmd/olympus

team="$tmp/team"
product="$tmp/product"
git init -q "$team"
cp -R federation/example/. "$team/"
"$cli" init "$team" --github-org example-org --slack-workspace TEXAMPLE --slack-channel CEXAMPLE
printf '\nRun go test ./... before requesting review.\n' >> "$team/roles/engineer.md"
"$cli" team context "$team" engineer builder > "$tmp/context"
grep -Fxq 'Run go test ./... before requesting review.' "$tmp/context"
echo 'Local instructions for builder'
sed -n '/^## Team extension .*roles\/engineer\.md$/,$p' "$tmp/context"

git init -q "$product"
git -C "$product" remote add origin https://github.com/example-org/example-service.git
echo 'Proposed enrollment only'
"$cli" agent enroll builder --team "$team" --runtime codex --repo example-service --workspace "$product"
"$cli" agent list --team "$team"
test ! -e "$team/team/agents.json"
echo 'Preview complete. No agent enrolled.'

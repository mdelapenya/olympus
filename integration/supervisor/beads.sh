#!/bin/sh
# Use a private throwaway server. Never initialize bd in the product tree.
set -eu
umask 077
cd "$(dirname "$0")/../.."
scripts=$PWD/integration/supervisor
root=$(mktemp -d)
root=$(cd "$root" && pwd -P)
go test -c -o "$root/suite" ./internal/supervisor
unset BEADS_DIR BEADS_DB BEADS_DOLT_SERVER_HOST BEADS_DOLT_SERVER_PORT BEADS_DOLT_PASSWORD BEADS_ACTOR
export HOME="$root/home" BD_NON_INTERACTIVE=1
mkdir "$HOME" "$root/tasks"
cd "$root/tasks"
cleanup() {
  if test -f .beads/metadata.json; then bd dolt stop >/dev/null || return 1; fi
  cd /
  rm -rf "$root"
}
trap cleanup EXIT
bd version | grep -F 'bd version 1.4.2 '
dolt version | grep -Fx 'dolt version 2.9.1'
dolt config --global --add user.name Fixture
dolt config --global --add user.email fixture@example.invalid
bd metrics off
bd init --server -p review --skip-hooks --skip-agents --non-interactive
. "$scripts/claims.sh"
bd dolt stop
cp -R .beads "$root/snapshot"
bd dolt start
bd close review-child --actor "$winner" --reason completed
bd dolt stop
mv .beads "$root/after"
mv "$root/snapshot" .beads
bd dolt start
bd show review-child --json | jq -e --arg actor "$winner" '.[0] | .assignee == $actor and .status == "in_progress"'
bd close review-child --actor "$winner" --reason recovered
bd ready --json | jq -e 'length == 0'

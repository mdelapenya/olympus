#!/bin/sh
set -eu

cd "$(dirname "$0")/.."
arch="${SANDBOX_GOARCH:-$(go env GOARCH)}"
sh scripts/prepare-agent-kits.sh "$arch"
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
cli="$root/olympus"
echo "Checking host CLI and enrollment plan"
"$cli" factory doctor
"$cli" factory setup "$root/team" --github-org example-org --slack-workspace TEXAMPLE --slack-channel CEXAMPLE
"$cli" factory onboard "$root/team" "$name" \
  --repo example-service --workspace "$root/product" --runtime codex \
  --github-app example-org-builder > "$root/plan"
jq -e --arg name "$name" '
  .sandbox == $name and .role == "engineer" and .runtime == "codex" and
  .repository == "example-org/example-service" and .slackChannel == "CEXAMPLE" and
  .slackManifest.features.bot_user.display_name == $name
' "$root/plan" >/dev/null
test ! -e "$root/team/team/agents.json"
"$cli" manifest github example-org-builder https://example.com > "$root/github"
jq -e '.name == "example-org-builder" and .public == false' "$root/github" >/dev/null
"$cli" manifest slack "$name" > "$root/slack"
jq -e --arg name "$name" '.display_information.name == $name and .settings.socket_mode_enabled' "$root/slack" >/dev/null

mkdir -p "$root/team/team/$name"
printf 'Fixture member %s\n' "$name" > "$root/team/team/$name/soul.md"
FACTORY_UPSTREAM="$PWD" "$cli" team context "$root/team" engineer "$name" > "$root/expected"
grep -Fx "Upstream revision: $(git rev-parse HEAD)" "$root/expected"
grep -Fx "Fixture member $name" "$root/expected"

"$cli" factory sandbox-template "$root/team" "$name" \
  --repo example-service --workspace "$root/product" --runtime codex \
  --github-app example-org-builder --credentials-dir "$root/state"
# Ship the full CLI through the read-only fixture mount for the guest probe.
GOTOOLCHAIN=go1.25.6 GOFLAGS=-buildvcs=false CGO_ENABLED=0 GOOS=linux GOARCH="$arch" \
  go build -trimpath -o "$root/team/olympus" ./cmd/olympus
creation_attempted=1
sbx env create --force --skip-host-commands "$template"

echo "Comparing installed agent context with the host CLI"
sbx exec "$name" -- /usr/share/sandbox/kit/team-context/olympus-agent team context /workspace/factory-team engineer "$name" > "$root/context"
cmp "$root/expected" "$root/context"
# shellcheck disable=SC2016 # Expand these variables in the guest.
sbx exec "$name" -- sh -ec '
  test "$FACTORY_ROLE" = engineer
  test "$FACTORY_MEMBER" = "$1"
  test "$FACTORY_SLACK_CHANNEL" = CEXAMPLE
  gh --version >/dev/null
  unset SLACK_BOT_TOKEN SLACK_APP_TOKEN
  agent=/usr/share/sandbox/kit/slack-socket-mode/olympus-agent
  status=0
  "$agent" slack-listen 0 CEXAMPLE || status=$?
  test "$status" -eq 2
  status=0
  "$agent" slack post CEXAMPLE </dev/null || status=$?
  test "$status" -eq 2
' sh "$name"

echo "Checking Git activity in a disposable guest repository"
# shellcheck disable=SC2016 # Expand these variables in the guest.
sbx exec "$name" -- sh -ec '
  dir=$(mktemp -d)
  cd "$dir"
  git init -q
  git -c user.name=Fixture -c user.email=fixture@example.test commit -q --allow-empty -m initial
  /workspace/factory-team/olympus observatory probe observe 1 git
  echo change > activity.txt
  /workspace/factory-team/olympus observatory probe observe 1 git
' > "$root/samples"
jq -es 'length == 2 and all(.[]; .total == 1 and .skipped == 0) and
  .[0].trees[0].files == 0 and .[1].trees[0].files == 1 and
  .[0].trees[0].fingerprint != .[1].trees[0].fingerprint' "$root/samples" >/dev/null

echo "Checking roster and refusal to attach to a replaced sandbox"
sbx ls --format json > "$root/inventory"
id=$(jq -er --arg name "$name" '.[] | select(.name == $name) | .id | select(length > 0)' "$root/inventory")
jq -n --arg name "$name" --arg id "stale-$id" '{
  ($name): {sandbox: $name, sandboxId: $id, githubApp: "example-org-builder",
            repository: "example-org/example-service", slackBotUser: "UEXAMPLE"}
}' > "$root/team/team/agents.json"
"$cli" factory roster "$root/team" > "$root/roster"
printf 'member\tapp\n%s\texample-org-builder\n' "$name" > "$root/expected-roster"
cmp "$root/expected-roster" "$root/roster"
for command in verify run; do
  status=0
  "$cli" factory "$command" "$root/team" "$name" </dev/null 2>"$root/error" || status=$?
  test "$status" -eq 1
  grep -Fx 'factory: The enrolled sandbox is missing or has been replaced.' "$root/error"
done

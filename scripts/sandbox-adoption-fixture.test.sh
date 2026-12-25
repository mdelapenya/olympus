#!/bin/sh
# Offline end-to-end CLI adapter check. Never invokes host Git or real sbx.
set -eu
cd "$(dirname "$0")/.."
fixture=$(mktemp -d)
fixture=$(cd "$fixture" && pwd -P)
trap 'rm -rf "$fixture"' EXIT
mkdir -p "$fixture/team/.git" "$fixture/team/team" "$fixture/bin"
cat > "$fixture/bin/git" <<'MOCK'
#!/bin/sh
set -eu
test "$1" = -C
case "$*" in
  *'rev-parse --show-toplevel') printf '%s\n' "$2" ;;
  *'rev-parse --path-format=absolute --git-common-dir') printf '%s/.git\n' "$2" ;;
  *) exit 99 ;;
esac
MOCK
cat > "$fixture/bin/sbx" <<'MOCK'
#!/bin/sh
set -eu
case "$*" in
  'ls --json'|'ls --format json') printf '%s\n' '[{"name":"fixture-worker","id":"fixture-id","status":"running"}]' ;;
  *) echo 'Unexpected real sandbox action in offline fixture' >&2; exit 99 ;;
esac
MOCK
chmod 700 "$fixture/bin/git" "$fixture/bin/sbx"
export PATH="$fixture/bin:$PATH" OLYMPUS_FACTORY_ROOT="$PWD"
cat > "$fixture/team/factory.json" <<'JSON'
{"version":1,"upstreamCommit":"0123456789012345678901234567890123456789","team":{"githubOrganization":"example-org","slackWorkspaceId":"TEXAMPLE","slackChannelId":"CEXAMPLE"}}
JSON
GOTOOLCHAIN=go1.27.5 GOFLAGS=-buildvcs=false go build -o "$fixture/olympus" ./scripts/testdata/adoption
sh scripts/sandbox-adoption-fixture.sh "$fixture/olympus" "$fixture/team" fixture-builder fixture-worker fixture-id
"$fixture/olympus" agent list --team "$fixture/team" --format tsv > "$fixture/canonical"
"$fixture/olympus" factory roster "$fixture/team" > "$fixture/legacy"
printf 'member\tapp\nfixture-builder\texample-org-builder\n' > "$fixture/expected"
cmp "$fixture/expected" "$fixture/canonical"
cmp "$fixture/expected" "$fixture/legacy"
cp "$fixture/team/team/agents.json" "$fixture/before"
if "$fixture/olympus" agent enroll fixture-builder --team "$fixture/team" --sandbox fixture-worker --sandbox-id stale-id --apply > "$fixture/stale" 2>&1; then
  echo 'Stale ID was accepted' >&2
  exit 1
fi
grep -F 'Sandbox identity changed' "$fixture/stale" >/dev/null
cmp "$fixture/before" "$fixture/team/team/agents.json"
echo 'PASS: positive adoption, retry, legacy TSV, stale ID; all dependencies synthetic.'

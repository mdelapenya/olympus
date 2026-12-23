#!/bin/sh
# Called only by sandbox-smoke.sh for its disposable sandbox. Identity responses
# below are synthetic; no provider, secret, policy or guest file is installed.
set -eu
test "$#" = 5 || { echo 'usage: sandbox-adoption-fixture.sh CLI TEMP-TEAM MEMBER DISPOSABLE-SANDBOX ID' >&2; exit 2; }
cli=$1 team=$2 member=$3 sandbox=$4 id=$5
test "$member" != "$sandbox"
fixture=$(mktemp -d)
trap 'rm -rf "$fixture"' EXIT
OLYMPUS_SMOKE_REAL_SBX=$(command -v sbx)
export OLYMPUS_SMOKE_REAL_SBX OLYMPUS_SMOKE_SANDBOX="$sandbox"
mkdir "$fixture/bin"
cat > "$fixture/bin/sbx" <<'FIXTURE'
#!/bin/sh
set -eu
# Real inventory checks pin the existing disposable target throughout adoption.
case "$*" in
  'ls --json'|'ls --format json')
    if [ -n "${OLYMPUS_FIXTURE_INVENTORY:-}" ]; then
      exec "$OLYMPUS_FIXTURE_INVENTORY" list
    fi
    exec "$OLYMPUS_SMOKE_REAL_SBX" "$@" ;;
esac
if [ "$#" = 5 ] && [ "$1" = secret ] && [ "$2" = ls ] && [ "$3" = --sandbox ] && [ "$4" = "$OLYMPUS_SMOKE_SANDBOX" ] && [ "$5" = --json ]; then
  printf '%s\n' '{"custom_secrets":[{"env":"SLACK_BOT_TOKEN","placeholder":"sbx-cs-fixture-bot"},{"env":"SLACK_APP_TOKEN","placeholder":"sbx-cs-fixture-app"}]}'
  exit 0
fi
test "${1:-}" = exec || exit 99
shift
while [ "${1:-}" = --env ]; do
  case "${2:-}" in SLACK_BOT_TOKEN=sbx-cs-fixture-bot|SLACK_APP_TOKEN=sbx-cs-fixture-app) ;; *) exit 99;; esac
  shift 2
done
test "${1:-}" = "$OLYMPUS_SMOKE_SANDBOX" && test "${2:-}" = -- || exit 99
shift 2
case "$*" in
  'gh api graphql -f query={viewer{login}} -q .data.viewer.login') printf '%s\n' 'example-org-builder[bot]' ;;
  'gh api /installation/repositories?per_page=100') printf '%s\n' '{"total_count":1,"repositories":[{"full_name":"example-org/example-service"}]}' ;;
  'gh api repos/example-org/example-service --silent') ;;
  'sh /usr/share/sandbox/kit/team-context/scripts/whoami.sh example-org-builder') ;;
  *)
    test "${1:-}" = sh && test "${2:-}" = -c || exit 99
    case "${4:-}" in
      adoption-slack-identity) printf '%s\n' UEXAMPLE ;;
      factory-slack-verify) ;;
      *) exit 99 ;;
    esac ;;
esac
FIXTURE
chmod 700 "$fixture/bin/sbx"
export PATH="$fixture/bin:$PATH"
echo 'Positive adoption fixture: synthetic identities; real disposable sandbox ID checks.'
"$cli" agent enroll "$member" --team "$team" --sandbox "$sandbox" > "$fixture/plan"
sed '/^Apply: /d' "$fixture/plan" | jq -e --arg id "$id" --arg sandbox "$sandbox" '.record.sandboxId == $id and .record.sandbox == $sandbox' >/dev/null
"$cli" agent enroll "$member" --team "$team" --sandbox "$sandbox" --sandbox-id "$id" --apply > "$fixture/applied"
jq -e --arg name "$member" --arg id "$id" --arg sandbox "$sandbox" '.[$name] | .sandbox == $sandbox and .sandboxId == $id' "$team/team/agents.json" >/dev/null
cp "$team/team/agents.json" "$fixture/inventory"
"$cli" agent verify "$member" --team "$team"
"$cli" agent enroll "$member" --team "$team" --sandbox "$sandbox" --sandbox-id "$id" --apply > "$fixture/retry"
cmp "$fixture/inventory" "$team/team/agents.json"

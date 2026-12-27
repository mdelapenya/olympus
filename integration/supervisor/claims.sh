# Sourced by the managed and container-backed suites inside a temporary workspace.
bd create --id review-parent planning --silent
bd create --id review-child implementation --deps review-parent --silent
bd ready --json | jq -e 'map(.id) == ["review-parent"]'
bd close review-parent --reason planned
bd ready --json | jq -e 'map(.id) == ["review-child"]'
claim() {
  if bd update review-child --claim --actor "$1" --json > "$root/$1.json" 2>&1; then
    echo "$1" > "$root/$1.won"
  fi
}
claim first & a=$!
claim second & b=$!
wait "$a"
wait "$b"
set -- "$root"/*.won
test "$#" = 1
winner=$(cat "$1")
bd show review-child --json | jq -e --arg actor "$winner" '.[0].assignee == $actor'
bd history review-child --json | jq -e 'length >= 2'
OLYMPUS_TEST_BEADS="$PWD" "$root/suite" -test.run '^(TestBeads|TestLocalPilot|TestAutonomousLifecycle)$' -test.v

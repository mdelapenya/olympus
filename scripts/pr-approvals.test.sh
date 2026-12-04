#!/bin/sh
set -eu
root=$(CDPATH='' cd -- "$(dirname "$0")/.." && pwd)
d=$(mktemp -d)
trap 'rm -rf "$d"' EXIT HUP INT TERM
cat > "$d/gh" <<'FAKE'
#!/bin/sh
cat "$FIXTURE"
exit "${GH_EXIT:-0}"
FAKE
chmod +x "$d/gh"
PATH="$d:$PATH"; export PATH
FIXTURE="$d/pages"; export FIXTURE
run() { sh "$root/scripts/pr-approvals.sh" owner/repo 1 aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa 'reviewer[bot]'; }
pass() { if ! run > "$d/out" 2>&1; then cat "$d/out"; echo "FAIL: $1"; exit 1; fi; }
fail() { if run > "$d/out" 2>&1; then cat "$d/out"; echo "FAIL: $1"; exit 1; fi; }
approval='{"id":1,"user":{"login":"reviewer[bot]"},"state":"APPROVED","commit_id":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","submitted_at":"2026-01-01T00:00:00Z"}'
printf '[%s]\n' "$approval" > "$FIXTURE"
pass 'valid exact-head approval'
grep -q 'APPROVED' "$d/out"
GH_EXIT=1; export GH_EXIT
fail 'later page failed after a valid first page'
unset GH_EXIT
printf '[%s]\n%s\n' "$approval" '[{"user":' > "$FIXTURE"
fail 'truncated later page'
printf '[%s]\n%s\n' "$approval" '{}' > "$FIXTURE"
fail 'non-array page'
printf '[%s]\n%s\n' "$approval" '[{"state":"APPROVED"}]' > "$FIXTURE"
fail 'malformed review'
printf '[%s]\n%s\n' "$approval" '[{"id":2,"user":{"login":"reviewer[bot]"},"state":"DISMISSED","commit_id":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","submitted_at":"2026-01-02T00:00:00Z"}]' > "$FIXTURE"
fail 'dismissal on a later page'
grep -q DISMISSED "$d/out"
printf '[%s]\n%s\n' "$approval" '[{"id":2,"user":{"login":"reviewer[bot]"},"state":"CHANGES_REQUESTED","commit_id":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","submitted_at":"2026-01-02T00:00:00Z"}]' > "$FIXTURE"
fail 'changes requested on a later page'
printf '[%s]\n%s\n' "$approval" '[{"id":2,"user":{"login":"reviewer[bot]"},"state":"COMMENTED","commit_id":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","submitted_at":"2026-01-02T00:00:00Z"}]' > "$FIXTURE"
pass 'comment does not replace approval'
printf '[%s]\n%s\n' "$approval" '[{"id":2,"user":{"login":"reviewer[bot]"},"state":"APPROVED","commit_id":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","submitted_at":"2026-01-02T00:00:00Z"}]' > "$FIXTURE"
pass 'another head does not invalidate an exact-head review'
printf '%s\n' '[{"id":2,"user":{"login":"reviewer[bot]"},"state":"APPROVED","commit_id":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","submitted_at":"2026-01-02T00:00:00Z"}]' > "$FIXTURE"
fail 'approval on a different head'
printf '[]\n' > "$FIXTURE"
fail 'missing approval'
: > "$FIXTURE"
fail 'empty response'
printf '[%s]\n%s\n' "$approval" '[{"id":2,"user":null,"state":"DISMISSED","commit_id":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"},{"id":3,"user":{"login":"unassigned[bot]"},"state":"DISMISSED","commit_id":null}]' > "$FIXTURE"
pass 'malformed records disproven by head or reviewer'
grep -q '2 irrelevant malformed reviews skipped' "$d/out"
printf '[%s]\n%s\n' "$approval" '[{"id":2,"user":null,"state":"DISMISSED","commit_id":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","submitted_at":"2026-01-02T00:00:00Z"}]' > "$FIXTURE"
fail 'unknown reviewer may apply to exact head'
printf '[%s]\n%s\n' "$approval" '[{"id":2,"user":{"login":"Reviewer[bot]"},"state":"DISMISSED","commit_id":null,"submitted_at":"2026-01-02T00:00:00Z"}]' > "$FIXTURE"
fail 'unknown head may apply to a required reviewer'
printf '[%s]\n%s\n' "$approval" '[{"id":2,"user":{"login":"reviewer[bot]"},"state":"DISMISSED","commit_id":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","submitted_at":"2026-02-31T00:00:00Z"}]' > "$FIXTURE"
fail 'invalid submission time cannot order a possibly applicable dismissal'
printf '[%s]\n%s\n' "$approval" '[{"id":2,"user":{"login":"Reviewer[bot]"},"state":"DISMISSED","commit_id":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","submitted_at":"2026-01-01T00:00:00Z"}]' > "$FIXTURE"
fail 'newer review ID breaks a timestamp tie for the same login'
grep -q DISMISSED "$d/out"
printf '[%s]\n[%s]\n' "$approval" "$approval" > "$FIXTURE"
fail 'duplicated review ID from overlapping pages'
echo 'pr-approvals tests passed'

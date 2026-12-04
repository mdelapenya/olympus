#!/bin/sh
# Verify required reviewers approved the specified PR head.
set -eu
[ $# -ge 4 ] || { echo "usage: pr-approvals.sh <org/repo> <pr> <sha> <reviewer>..." >&2; exit 2; }
repo=$1 pr=$2 sha=$3; shift 3
if [ "${#sha}" -ne 40 ] || ! printf '%s\n' "$sha" | jq -R -e 'test("^[0-9a-f]{40}$")' >/dev/null; then
  echo "error: the full head SHA is required" >&2
  exit 2
fi
reviewers=$(jq -cn --args '$ARGS.positional | map(ascii_downcase)' -- "$@")
pages=$(mktemp)
trap 'rm -f "$pages"' EXIT HUP INT TERM
if ! gh api --paginate "repos/$repo/pulls/$pr/reviews" > "$pages"; then
  echo "error: could not read all review pages" >&2
  exit 1
fi
if ! result=$(jq -se --arg sha "$sha" --argjson reviewers "$reviewers" '
  def login: (.user | if type == "object" then .login else null end)
    | if type == "string" and test("\\A[A-Za-z0-9-]+(\\[bot\\])?\\z") then ascii_downcase else null end;
  def head: .commit_id | if type == "string" and test("\\A[0-9a-f]{40}\\z") then . else null end;
  def review_id: .id | type == "number" and . > 0 and . <= 9007199254740991 and floor == .;
  def known_state: .state as $state
    | ["APPROVED", "CHANGES_REQUESTED", "DISMISSED", "COMMENTED", "PENDING"] | index($state) != null;
  def submitted: .submitted_at
    | type == "string" and (. as $time | (try (fromdateiso8601 | todateiso8601) catch null) == $time);
  if length == 0 or any(.[]; type != "array") then error("invalid pages") else . end
  | add
  | if any(.[]; type != "object") then error("invalid review") else . end
  | ([.[] | select(review_id) | .id]) as $ids
  | if ($ids | length) != ($ids | unique | length) then error("overlapping pages") else . end
  | reduce .[] as $review ({reviews: [], skipped: 0};
      ($review | login) as $login | ($review | head) as $head
      | if $review.state == "COMMENTED" or $review.state == "PENDING" or
          ($login != null and ($reviewers | index($login)) == null) or ($head != null and $head != $sha)
        then if $login == null or $head == null or ($review | review_id and known_state | not)
          or (($review.state != "COMMENTED" and $review.state != "PENDING") and ($review | submitted | not))
          then .skipped += 1 else . end
        elif $login == null or $head == null or ($review | review_id and known_state and submitted | not)
        then error("ambiguous review for an assigned reviewer or the requested head")
        else .reviews += [$review + {login: $login}]
        end)
  | .states = (.reviews | group_by(.login)
      | map(sort_by(.submitted_at, .id) | last | {(.login): .state}) | add // {})
  | del(.reviews)' "$pages"); then
  echo "error: invalid or incomplete review response" >&2
  exit 1
fi
skipped=$(printf '%s' "$result" | jq -r '.skipped')
if [ "$skipped" -gt 0 ]; then
  printf 'pr-approvals: %s irrelevant malformed reviews skipped\n' "$skipped" >&2
fi
rc=0
for r in "$@"; do
  s=$(printf '%s' "$result" | jq -r --arg r "$r" '.states[$r | ascii_downcase] // "NO REVIEW ON THIS HEAD"')
  printf '%s\t%s\n' "$r" "$s"
  [ "$s" = APPROVED ] || rc=1
done
exit $rc

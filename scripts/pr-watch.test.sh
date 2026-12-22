#!/bin/sh
set -eu
watch_script=$(CDPATH='' cd -- "$(dirname "$0")" && pwd)/pr-watch.sh
fixture=$(mktemp -d)
trap 'rm -rf "$fixture"' EXIT
export XDG_STATE_HOME="$fixture/state" PR_WATCH_OWNER=builder PR_WATCH_FIXTURE="$fixture"
mkdir "$fixture/bin"
cat > "$fixture/bin/gh" <<'MOCK'
#!/bin/sh
touch "$PR_WATCH_FIXTURE/gh-called"
if [ -f "$PR_WATCH_FIXTURE/fail-once" ]; then
  rm "$PR_WATCH_FIXTURE/fail-once"
  exit 1
fi
if [ -f "$PR_WATCH_FIXTURE/fail" ]; then exit 1; fi
case "$1" in
  api)
    [ "$3" = --paginate ] || exit 99
    case "$2" in
      repos/example-org/example-service/pulls/15/comments) resource=inline;;
      repos/example-org/example-service/issues/15/comments) resource=comments;;
      repos/example-org/example-service/pulls/15/reviews) resource=reviews;;
      *) exit 99;;
    esac
    cat "$PR_WATCH_FIXTURE/$resource-1" "$PR_WATCH_FIXTURE/$resource-2"
    if [ -f "$PR_WATCH_FIXTURE/partial" ]; then exit 1; fi
    ;;
  pr)
    case "$7" in
      headRefOid,state,mergeable) cat "$PR_WATCH_FIXTURE/current";;
      *) exit 99;;
    esac
    ;;
  *) exit 99;;
esac
MOCK
chmod +x "$fixture/bin/gh"
# Records are [id, updated, author, url, extra, body], as the script's jq filters produce.
touch "$fixture/inline-1" "$fixture/inline-2"
touch "$fixture/comments-2" "$fixture/reviews-2"
printf '%s\n' '[1,"2025-01-21T12:00:00Z","reviewer","https://gh/c/1","-","baseline issue comment"]' > "$fixture/comments-1"
printf '%s\n' '[1,"2025-01-21T12:00:00Z","reviewer","https://gh/r/1","COMMENTED","baseline review"]' > "$fixture/reviews-1"
export PATH="$fixture/bin:$PATH"
repo=example-org/example-service
snapshot() {
  printf 'head %s\nstate %s\nmergeable MERGEABLE\n' "$1" "$2" > "$fixture/current"
}
run() {
  expected=$1; shift
  result=0
  output=$(sh "$watch_script" "$@" 2>"$fixture/stderr") || result=$?
  if [ "$result" -ne "$expected" ]; then
    printf 'Expected exit %s, got %s running %s\n%s\n' "$expected" "$result" "$*" "$output" >&2
    cat "$fixture/stderr" >&2
    exit 1
  fi
}
watch() { run "$1" watch "$repo" 15 1 0; }
token() { printf '%s\n' "$output" | sed -n 's/^delivery //p'; }
ack() { run "$1" ack "$repo" 15 "$2"; }
# items <n> must match, and every listed line must be present.
expect_items() {
  count=$1; shift
  printf '%s\n' "$output" | grep -qx "items $count" || { printf 'items %s expected in:\n%s\n' "$count" "$output" >&2; exit 1; }
  for line in "$@"; do
    printf '%s\n' "$output" | grep -qxF "$line" || { printf 'missing "%s" in:\n%s\n' "$line" "$output" >&2; exit 1; }
  done
}
a=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
b=bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb
snapshot "$a" OPEN
ack 1 prw.unknown
touch "$fixture/fail"
watch 1
test ! -e "$fixture/state/software-factory/pr-watch/durable/builder/$repo/15.delivery"
rm "$fixture/fail"

# The first delivery lists the whole current state as new items.
watch 0
first=$(token)
test -n "$first"
expect_items 2 \
  "new review 1 reviewer 2025-01-21T12:00:00Z COMMENTED https://gh/r/1" \
  "new comment 1 reviewer 2025-01-21T12:00:00Z - https://gh/c/1"
# A pending delivery replays the same token and items, even without GitHub.
watch 0
test "$(token)" = "$first"
touch "$fixture/fail"
rm "$fixture/gh-called"
watch 0
test "$(token)" = "$first"
expect_items 2
ack 0 "$first"
ack 0 "$first"
test ! -e "$fixture/gh-called"
watch 1
rm "$fixture/fail"
watch 3
test "$output" = timeout

# A lazy mergeable recompute (UNKNOWN) is no observation: no delivery (#59).
printf 'head %s\nstate OPEN\nmergeable UNKNOWN\n' "$a" > "$fixture/current"
watch 3
snapshot "$a" OPEN
watch 3
# A real mergeable change still delivers.
printf 'head %s\nstate OPEN\nmergeable CONFLICTING\n' "$a" > "$fixture/current"
watch 0
expect_items 0
printf '%s\n' "$output" | grep -qx 'mergeable CONFLICTING'
ack 0 "$(token)"
snapshot "$a" OPEN
watch 0
ack 0 "$(token)"

# A head change alone delivers zero items: nothing to read, only the SHA.
snapshot "$b" OPEN
watch 0
second=$(token)
test "$second" != "$first"
expect_items 0
ack 1 "$first"
ack 1 prw.forged
snapshot "$a" OPEN
watch 0
test "$(token)" = "$second"
printf '%s\n' "$output" | grep -qx "head $b"
ack 0 "$second"
watch 0
third=$(token)
test "$third" != "$first" && test "$third" != "$second"
ack 1 "$second"

# The author can publish while handling a delivery. Its later echo gets its
# own token and lists only that item, so the owner can reconcile it.
printf '%s\n' '[200,"2025-01-21T11:59:00Z","builder","https://gh/c/200","-","reply already published by the author"]' > "$fixture/comments-2"
ack 0 "$third"
watch 0
self_echo=$(token)
test "$self_echo" != "$third"
expect_items 1 "new comment 200 builder 2025-01-21T11:59:00Z - https://gh/c/200"
ack 1 "$third"
ack 0 "$self_echo"
watch 3

# A comment posted before an unrelated wake-up is still listed until acknowledged:
# the baseline only moves on ACK, never on delivery.
printf '%s\n' '[201,"2025-01-21T12:00:00Z","teammate","https://gh/c/201","-","private issue comment from second page"]' > "$fixture/comments-2"
touch "$fixture/fail-once"
run 0 watch "$repo" 15 1 3
fourth=$(token)
test "$fourth" != "$self_echo"
expect_items 2 \
  "new comment 201 teammate 2025-01-21T12:00:00Z - https://gh/c/201" \
  "removed comment 200 builder 2025-01-21T11:59:00Z - https://gh/c/200"
snapshot "$b" OPEN
watch 0
test "$(token)" = "$fourth"
expect_items 2 "new comment 201 teammate 2025-01-21T12:00:00Z - https://gh/c/201"
ack 0 "$fourth"
watch 0
expect_items 0
ack 0 "$(token)"

printf '%s\n' '[201,"2025-01-21T12:01:00Z","teammate","https://gh/c/201","-","private edited issue comment"]' > "$fixture/comments-2"
watch 0
issue_edit=$(token)
test "$issue_edit" != "$fourth"
expect_items 1 "edited comment 201 teammate 2025-01-21T12:01:00Z - https://gh/c/201"
ack 0 "$issue_edit"

printf '%s\n' '[201,"2025-01-21T12:00:00Z","teammate","https://gh/r/201","APPROVED","private review from second page"]' > "$fixture/reviews-2"
watch 0
review=$(token)
test "$review" != "$issue_edit"
expect_items 1 "new review 201 teammate 2025-01-21T12:00:00Z APPROVED https://gh/r/201"
ack 0 "$review"
# An edited body with the same id and time is still reported as edited.
printf '%s\n' '[201,"2025-01-21T12:00:00Z","teammate","https://gh/r/201","APPROVED","private edited review"]' > "$fixture/reviews-2"
watch 0
review_edit=$(token)
test "$review_edit" != "$review"
expect_items 1 "edited review 201 teammate 2025-01-21T12:00:00Z APPROVED https://gh/r/201"
ack 0 "$review_edit"

printf '%s\n' '[1,"2025-01-21T12:00:00Z","teammate","https://gh/i/1","-","first page"]' > "$fixture/inline-1"
printf '%s\n' '[201,"2025-01-21T12:00:00Z","builder","https://gh/i/201",1,"private inline comment from second page"]' > "$fixture/inline-2"
touch "$fixture/partial"
watch 1
rm "$fixture/partial"
watch 0
inline=$(token)
test "$inline" != "$review_edit"
expect_items 2 \
  "new inline 1 teammate 2025-01-21T12:00:00Z - https://gh/i/1" \
  "new inline 201 builder 2025-01-21T12:00:00Z 1 https://gh/i/201"
ack 0 "$inline"
printf '%s\n' '[201,"2025-01-21T12:01:00Z","builder","https://gh/i/201",1,"private edited inline comment"]' > "$fixture/inline-2"
watch 0
edited=$(token)
test "$edited" != "$inline"
expect_items 1 "edited inline 201 builder 2025-01-21T12:01:00Z 1 https://gh/i/201"
ack 1 "$inline"
ack 0 "$edited"
state_dir="$fixture/state/software-factory/pr-watch/durable/builder/$repo"
delivery="$state_dir/15.delivery"
test "$(wc -l < "$delivery" | tr -d ' ')" = 8
test "$(grep -Ec '^(inline|comments|reviews) [0-9a-f]{64}$' "$delivery")" = 3
# Neither the delivery nor the item baseline stores comment bodies.
if grep -rq 'private' "$state_dir"; then exit 1; fi
test -f "$state_dir/15.items"
test ! -e "$state_dir/15.items.next"
test "$(wc -l < "$state_dir/15.items" | tr -d ' ')" = 6

snapshot "$a" CLOSED
watch 0
closed=$(token)
printf '%s\n' "$output" | grep -qx 'state CLOSED'
watch 0
test "$(token)" = "$closed"
ack 0 "$closed"
watch 3

lock="$state_dir/15.delivery.lock"
mkdir "$lock"
printf '%s\n' interrupted > "$lock/prw.abandoned"
watch 1
ack 1 "$closed"
test -f "$lock/prw.abandoned"
rm "$lock/prw.abandoned"
rmdir "$lock"
watch 3
export PR_WATCH_OWNER=teammate
watch 0
test "$(token)" != "$closed"
expect_items 6

# A delivery saved by the previous version has no item file: say so.
export PR_WATCH_OWNER=builder
rm "$state_dir/15.items"
snapshot "$b" CLOSED
watch 0
printf '%s\n' "$output" | grep -q '^items 6$'
sed '1s/.*/pending/' "$delivery" > "$delivery.test-tmp"
mv "$delivery.test-tmp" "$delivery"
rm "$state_dir/15.items.next"
watch 0
printf '%s\n' "$output" | grep -q '^items - '
ack 0 "$(token)"

# A baseline with no items (an empty PR) must not report a blank «removed» line.
export PR_WATCH_OWNER=emptycase
: > "$fixture/comments-1"; : > "$fixture/comments-2"; : > "$fixture/reviews-1"; : > "$fixture/reviews-2"; : > "$fixture/inline-1"; : > "$fixture/inline-2"
snapshot "$a" OPEN
watch 0
expect_items 0
ack 0 "$(token)"
printf '%s\n' '[9,"2025-01-28T10:00:00Z","reviewer","https://gh/r/9","APPROVED","first review"]' > "$fixture/reviews-1"
watch 0
expect_items 1 "new review 9 reviewer 2025-01-28T10:00:00Z APPROVED https://gh/r/9"
if printf '%s\n' "$output" | grep -q '^removed'; then echo "FAIL: blank removed line"; exit 1; fi
ack 0 "$(token)"
export PR_WATCH_OWNER=builder

# The legacy positional form is gone.
run 2 "$repo" 15 1 0

# Once a host has enrolled in team discovery, retire only long-running
# per-PR watches. Keep individual ACKs and one-pass recovery available.
touch "$XDG_STATE_HOME/software-factory/pr-watch/team-managed"
run 2 watch "$repo" 15 1 3
run 2 "$repo" 15 1 3
snapshot "$a" CLOSED
watch 0
ack 0 "$(token)"
# Interrupt the real helper while its pending items are still staged in
# the lock directory, then prove watch and ACK can acquire it again.
export PR_WATCH_OWNER=cancelcase
cancellation_lock="$XDG_STATE_HOME/software-factory/pr-watch/durable/$PR_WATCH_OWNER/$repo/15.delivery.lock"
export PR_WATCH_FIXTURE_MV="$(command -v mv)"
cat > "$fixture/bin/mv" <<'MOCK'
#!/bin/sh
case "$2" in
  */prw.*.items)
    [ -f "$2" ] || exit 99
    touch "$PR_WATCH_FIXTURE/interrupted-save"
    kill -TERM "$(cat "$(dirname "$2")/pid")"
    exit 1
    ;;
esac
exec "$PR_WATCH_FIXTURE_MV" "$@"
MOCK
chmod +x "$fixture/bin/mv"
watch 1
test -f "$fixture/interrupted-save"
test ! -e "$cancellation_lock"
rm "$fixture/bin/mv"

# A failed acquisition must leave another invocation's lock untouched.
mkdir "$cancellation_lock"
printf '%s\n' foreign > "$cancellation_lock/pid"
touch "$cancellation_lock/prw.foreign.items"
watch 1
test "$(cat "$cancellation_lock/pid")" = foreign
test -f "$cancellation_lock/prw.foreign.items"
rm -r "$cancellation_lock"
watch 0
ack 0 "$(token)"

echo "pr-watch tests passed"

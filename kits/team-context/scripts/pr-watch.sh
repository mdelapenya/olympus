#!/bin/sh
# Use: pr-watch.sh watch <owner/repo> <n> [interval] [max]
#      pr-watch.sh ack <owner/repo> <n> <delivery-id>
# A delivery lists every review, comment and inline comment that is new,
# edited or removed since the last acknowledged delivery. The ACK moves that
# baseline. See pr-watch.md for ownership, exit status and recovery.
set -u
umask 077

usage() {
  echo "usage: pr-watch.sh watch <owner/repo> <n> [interval] [max]" >&2
  echo "       pr-watch.sh ack <owner/repo> <n> <delivery-id>" >&2
  exit 2
}
fail() { echo "pr-watch: $*" >&2; exit 1; }
command -v jq >/dev/null 2>&1 || fail "jq is required"
if command -v shasum >/dev/null 2>&1; then
  digest_input() { shasum -a 256; }
elif command -v sha256sum >/dev/null 2>&1; then
  digest_input() { sha256sum; }
else
  fail "shasum or sha256sum is required"
fi
decimal() {
  case "$1" in 0|[1-9]*) case "$1" in *[!0-9]*) return 1;; esac;; *) return 1;; esac
}

mode=${1:-}
case "$mode" in watch|ack) shift;; *) usage;; esac
[ "$#" -ge 2 ] && [ "$#" -le 4 ] || usage
repo=$1 n=$2
case "$repo" in *[!a-zA-Z0-9_./-]*|/*|*/|*/*/*|*/..|../*|*/.|./*) usage;; */*) ;; *) usage;; esac
decimal "$n" && [ "$n" != 0 ] || usage
owner=${PR_WATCH_OWNER:-}
case "$owner" in ''|-*|*-|*--*|*[!a-z0-9-]*) usage;; esac
repo_key=$(printf '%s' "$repo" | LC_ALL=C tr '[:upper:]' '[:lower:]')
state=${XDG_STATE_HOME:-$HOME/.local/state}/software-factory/pr-watch/durable/$owner/$repo_key
f="$state/$n.delivery"
items_base="$state/$n.items"
items_next="$state/$n.items.next"
if [ "$mode" = ack ]; then
  [ "$#" -eq 3 ] || usage
  requested=$3
  case "$requested" in prw.*) ;; *) usage;; esac
else
  interval=${3:-1800} max=${4:-7000}
  decimal "$interval" && decimal "$max" && [ "$interval" != 0 ] || usage
  if [ "$max" -ne 0 ] && [ -f "${XDG_STATE_HOME:-$HOME/.local/state}/software-factory/pr-watch/team-managed" ]; then
    echo "pr-watch: this environment uses olympus-agent team watch watch; individual one-pass scans and ACKs are available" >&2
    exit 2
  fi
fi

mkdir -p "$state" || fail "could not create $state"
lock="$f.lock"
owned=false
interrupted=false
tmp=
cleanup() {
  # Cleanup commands inherit this mask when team watch signals the group.
  trap '' HUP INT TERM PIPE
  [ "$owned" = true ] || return 0
  # mktemp can create a file before the shell captures its name. Clean all
  # delivery staging files in this invocation's private lock directory.
  rm -f "$lock/pid" "$lock"/prw.*
  rmdir "$lock"
}
trap cleanup EXIT
trap 'interrupted=true' HUP INT TERM PIPE
# The group may be interrupted just as mkdir acquires the lock. Let mkdir
# report the result before the parent exits and runs ownership-aware cleanup.
if (trap '' HUP INT TERM PIPE; exec mkdir "$lock") 2>/dev/null; then
  owned=true
else
  fail "state locked by another process: $lock"
fi
trap 'exit 1' HUP INT TERM PIPE
[ "$interrupted" = false ] || exit 1
printf '%s\n' "$$" > "$lock/pid" || fail "could not record the process ID"

tab=$(printf '\t')
# Every source is normalised to [id, updated, author, url, extra, body].
# extra is the parent comment for an inline reply, the review state, or "-".
read_source() {
  kind=$1 path=$2 filter=$3
  # Capture the exit status before hashing. A failed later page can still
  # produce partial stdout.
  records=$(gh api "$path" --paginate --jq "$filter") || return 1
  digest=$(printf '%s' "$records" | digest_input) || return 1
  digest=${digest%% *}
  # One line per item, without its body: kind id updated bodyhash author extra url.
  # Capture jq on its own: a pipeline would return only the loop's status,
  # so a missing or failing jq would list nothing and still succeed.
  listing=
  [ -n "$records" ] || return 0
  rows=$(printf '%s\n' "$records" | jq -r '[.[0], (.[1] // "-"), (.[2] // "-"), (.[3] // "-"), (.[4] // "-" | tostring), (.[5] // "" | @base64)] | @tsv') || return 1
  listing=$(printf '%s\n' "$rows" |
    while IFS="$tab" read -r id upd author url extra body; do
      h=$(printf '%s' "$body" | digest_input) || exit 1
      printf '%s %s %s %s %s %s %s\n' "$kind" "$id" "$upd" "${h%% *}" "$author" "$extra" "$url"
    done) || return 1
}

fp() {
  read_source inline "repos/$repo/pulls/$n/comments" \
    '.[] | [.id, .updated_at, .user.login, .html_url, (.in_reply_to_id // "-"), .body] | @json' || return 1
  inline_digest=$digest inline_items=$listing
  read_source comment "repos/$repo/issues/$n/comments" \
    '.[] | [.id, .updated_at, .user.login, .html_url, "-", .body] | @json' || return 1
  comment_digest=$digest comment_items=$listing
  read_source review "repos/$repo/pulls/$n/reviews" \
    '.[] | [.id, .submitted_at, .user.login, .html_url, .state, .body] | @json' || return 1
  review_digest=$digest review_items=$listing
  snapshot=$(gh pr view "$n" -R "$repo" --json headRefOid,state,mergeable \
    --jq '"head \(.headRefOid)\nstate \(.state)\nmergeable \(.mergeable)"') || return 1
  oid=$(printf '%s\n' "$snapshot" | sed -n '1s/^head //p')
  case "$oid" in ''|*[!0-9a-fA-F]*) return 1;; esac
  [ "${#oid}" -eq 40 ] || return 1
  # GitHub computes mergeable lazily: after the base moves it reads UNKNOWN
  # until the next read recomputes it. UNKNOWN is no observation: keep the
  # previously stored value so the flip does not create an empty delivery (#59).
  if printf '%s\n' "$snapshot" | grep -qx 'mergeable UNKNOWN'; then
    prev_mergeable=$(printf '%s\n' "$previous" | sed -n 's/^mergeable //p')
    if [ -n "$prev_mergeable" ] && [ "$prev_mergeable" != UNKNOWN ]; then
      snapshot=$(printf '%s\n' "$snapshot" | sed "s/^mergeable UNKNOWN\$/mergeable $prev_mergeable/")
    fi
  fi
  now=$(printf '%s\ninline %s\ncomments %s\nreviews %s\n' "$snapshot" "$inline_digest" "$comment_digest" "$review_digest")
  items_now=$(printf '%s\n%s\n%s\n' "$review_items" "$comment_items" "$inline_items" | grep -v '^$')
  return 0
}

load_delivery() {
  status="" token="" previous=""
  if [ -f "$f" ]; then
    status=$(sed -n '1p' "$f") || fail "could not read $f"
    token=$(sed -n '2p' "$f") || fail "could not read $f"
    previous=$(sed '1,2d' "$f") || fail "could not read $f"
    case "$status:$token:$previous" in
      pending:prw.*:'head '*|processed:prw.*:'head '*) ;;
      *) fail "invalid state in $f";;
    esac
  fi
}
save() {
  # The temporary name also gives each delivery a distinct token, including
  # when the PR returns to a previously observed fingerprint.
  next_status=$1
  tmp=$(mktemp "$lock/prw.XXXXXXXXXXXX") || fail "could not create temporary state"
  if [ "$next_status" = pending ]; then
    token=${tmp##*/}
    printf '%s\n' "$items_now" > "$tmp.items" || fail "could not save items"
    mv -f "$tmp.items" "$items_next" || fail "could not save items"
  fi
  printf '%s\n' "$next_status" "$token" "$now" > "$tmp" || fail "could not save state"
  mv -f "$tmp" "$f" || fail "could not save state"
  tmp=
  if [ "$next_status" = processed ] && [ -f "$items_next" ]; then
    mv -f "$items_next" "$items_base" || fail "could not advance the item baseline"
  fi
}

# Items in the pending delivery that differ from the acknowledged baseline:
# <change> <kind> <id> <author> <updated> <extra> <url>, change in new/edited/removed.
list_changes() {
  base=/dev/null
  [ ! -f "$items_base" ] || base=$items_base
  awk -v basefile="$base" '
    BEGIN { while ((getline line < basefile) > 0) { if (line == "") continue; split(line, f, " "); seen[f[1] " " f[2]] = line }; close(basefile) }
    NF == 0 { next }
    { key = $1 " " $2; now[key] = 1
      if (!(key in seen)) print "new", $1, $2, $5, $3, $6, $7
      else if (seen[key] != $0) print "edited", $1, $2, $5, $3, $6, $7 }
    END { for (k in seen) if (!(k in now)) { split(seen[k], f, " "); print "removed", f[1], f[2], f[5], f[3], f[6], f[7] } }' "$items_next"
}

deliver() {
  echo "== $repo#$n pending"
  printf 'delivery %s\n' "$token"
  printf '%s\n' "$now" | sed -n '1,3p'
  if [ -f "$items_next" ]; then
    changes=$(list_changes | sort -k5,5)
    count=$(printf '%s\n' "$changes" | grep -c .)
    printf 'items %s\n' "$count"
    [ "$count" -eq 0 ] || printf '%s\n' "$changes"
  else
    echo "items - (delivery saved by an earlier version: read every review and comment)"
  fi
  exit 0
}

load_delivery
now=$previous
if [ "$mode" = ack ]; then
  [ "$token" = "$requested" ] || fail "unknown or superseded delivery: $requested"
  if [ "$status" = pending ]; then save processed; fi
  printf 'ack %s\n' "$token"
  exit 0
fi
if [ "$status" = pending ]; then deliver; fi

start=$(date +%s)
while :; do
  if fp; then
    read_error=false
    if [ "$now" != "$previous" ]; then
      save pending
      deliver
    fi
  else
    read_error=true
    echo "pr-watch: GitHub read failed, state retained" >&2
  fi
  remaining=$((max - ($(date +%s) - start)))
  if [ "$remaining" -le 0 ]; then
    [ "$read_error" = false ] || exit 1
    echo timeout
    exit 3
  fi
  delay=$interval
  if [ "$read_error" = true ] && [ "$delay" -gt 60 ]; then delay=60; fi
  if [ "$remaining" -lt "$delay" ]; then delay=$remaining; fi
  sleep "$delay"
done

#!/bin/sh
# Run from a clone with the intended GitHub App identity.
set -eu
usage() {
  printf '%s\n' 'usage: wt.sh work BRANCH DESTINATION [BASE]' \
    '       wt.sh review PR-NUMBER DESTINATION' '       wt.sh remove DESTINATION' >&2
  exit 2
}

case ${1:-} in
  work)
    [ "$#" -eq 3 ] || [ "$#" -eq 4 ] || usage
    git check-ref-format --branch "$2" >/dev/null
    base=$(git rev-parse --verify --end-of-options "${4:-origin/main}^{commit}")
    git worktree add -b "$2" -- "$3" "$base"
    ;;
  review)
    [ "$#" -eq 3 ] || usage
    case "$2" in ''|*[!0-9]*) usage ;; esac
    git fetch origin "+refs/pull/$2/head:refs/factory/reviews/$2"
    head=$(git rev-parse --verify "refs/factory/reviews/$2^{commit}")
    git worktree add --detach -- "$3" "$head"
    printf 'review head %s\n' "$head"
    ;;
  remove)
    [ "$#" -eq 2 ] || usage
    root=$(git rev-parse --path-format=absolute --git-common-dir)
    [ "$(git -C "$2" rev-parse --path-format=absolute --git-common-dir)" = "$root" ]
    if [ -n "$(git -C "$2" rev-list -n 1 HEAD --not --remotes --glob='refs/factory/reviews/*')" ]; then
      printf '%s\n' 'Worktree contains commits outside the fetched remote and review refs.' >&2
      exit 1
    fi
    git worktree remove -- "$2"
    ;;
  *) usage ;;
esac

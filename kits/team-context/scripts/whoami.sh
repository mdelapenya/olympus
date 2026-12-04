#!/bin/sh
# Expected slug mandatory. Works in sandbox with proxy or host via gh-as.sh.
set -eu
[ "$#" -eq 1 ] || { echo 'usage: whoami.sh EXPECTED-SLUG' >&2; exit 2; }
case "$1" in *[!a-zA-Z0-9_-]*|'') exit 2;; esac
repos=$(gh api /installation/repositories -q .total_count 2>/dev/null) || { echo 'Installation identity check failed.' >&2; exit 1; }
who=$(gh api graphql -f 'query={viewer{login}}' -q .data.viewer.login 2>/dev/null) || exit 1
[ "$who" = "$1[bot]" ] || { echo 'Unexpected GitHub identity.' >&2; exit 1; }
printf 'app: %s; installation access verified\n' "$who"
# Expiration is validated at issuance by provider; this endpoint is identity only.

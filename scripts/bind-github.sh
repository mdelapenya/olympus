#!/bin/sh
set -eu

[ "$#" = 4 ] || { echo 'usage: bind-github.sh SANDBOX PRIVATE-PROVIDER EXPECTED-APP-SLUG ORG/REPO' >&2; exit 2; }
sandbox=$1 provider=$2 slug=$3 repo=$4
case "$sandbox" in ''|*[!a-zA-Z0-9.-]*) exit 2;; esac
case "$slug" in ''|*[!a-zA-Z0-9-]*) exit 2;; esac
case "$repo" in ''|*[!a-zA-Z0-9_./-]*) exit 2;; esac
case "$provider" in /*) ;; *) exit 2;; esac
case "$provider" in *[!a-zA-Z0-9_./-]*) echo 'Provider path must be safe to run as an absolute shell command.' >&2; exit 2;; esac
[ -x "$provider" ]
root=$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)
helper=$(mktemp -d)
trap 'rm -rf "$helper"' EXIT
(cd "$root" && GOTOOLCHAIN=go1.27.5 GOFLAGS=-buildvcs=false go build -o "$helper/sandbox" ./scripts/sandbox-helper)
id=$("$helper/sandbox" id "$sandbox")
# Also inspect the sandbox's mounts for aliases before invoking this script.
"$helper/sandbox" exec "$sandbox" "$id" sh -c 'test ! -e "$1" && test ! -e "/mnt/host$1"' sh "$(dirname "$provider")"
# Verify the credential source during installation. Never print its output here.
sbx secret set github --sandbox "$sandbox" --command "$provider" --refresh 45m
"$helper/sandbox" stdin "$sandbox" "$id" sh -s -- "$slug" < "$root/github/whoami.sh"
"$helper/sandbox" exec "$sandbox" "$id" gh api "repos/$repo" --silent
printf '%s\n' 'Scoped GitHub App identity and repository access verified.'

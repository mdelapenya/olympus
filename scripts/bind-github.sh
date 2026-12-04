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
# Also inspect the sandbox's mounts for aliases before invoking this script.
sbx exec "$sandbox" -- sh -c 'test ! -e "$1" && test ! -e "/mnt/host$1"' sh "$(dirname "$provider")"
# Verify the credential source during installation. Never print its output here.
sbx secret set github --sandbox "$sandbox" --command "$provider" --refresh 45m
root=$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)
sbx exec -i "$sandbox" -- sh -s -- "$slug" < "$root/github/whoami.sh"
sbx exec "$sandbox" -- gh api "repos/$repo" --silent
printf '%s\n' 'Scoped GitHub App identity and repository access verified.'

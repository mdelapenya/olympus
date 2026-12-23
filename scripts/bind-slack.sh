#!/bin/sh
set -eu

[ "$#" = 3 ] || { echo 'usage: bind-slack.sh SANDBOX PRIVATE-APP-TOKEN-FILE PRIVATE-BOT-TOKEN-FILE' >&2; exit 2; }
sandbox=$1
case "$sandbox" in ''|*[!a-zA-Z0-9.-]*) exit 2;; esac
root=$(CDPATH='' cd -- "$(dirname -- "$0")/.." && pwd)
app=$2
bot=$3
case "$app" in /*) ;; *) app="$PWD/$app";; esac
case "$bot" in /*) ;; *) bot="$PWD/$bot";; esac
exec env GOTOOLCHAIN=go1.27.5 GOFLAGS=-buildvcs=false \
  go -C "$root" run ./cmd/olympus sandbox bind-slack "$sandbox" "$app" "$bot"

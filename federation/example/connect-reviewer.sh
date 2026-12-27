#!/bin/sh
# Copy to the private directory under both names, connect and connect-provider.
# Use the operator's verified SSH alias and pre-provisioned host key.
set -eu
cd "$(dirname "$0")"
guest=$(jq -er .Guest policy.json)
test "$1" = "$guest"
id=$(jq -er .SandboxID policy.json)
sbx ls --json | jq -e --arg g "$guest" --arg id "$id" \
  'any(.[]; .name==$g and .id==$id and .status=="running")' >/dev/null
case "$0" in
  *connect-provider)
    repo=$(jq -er .Repo policy.json)
    channel=$(jq -er .Channel policy.json)
    case "$repo$channel" in *[!A-Za-z0-9._/-]*) exit 1;; esac
    cmd="review-api $repo $channel" ;;
  *) cmd=review-worker ;;
esac
exec ssh -T -o BatchMode=yes -o StrictHostKeyChecking=yes -o ConnectTimeout=8 \
  "$guest.sbx" "exec ~/.local/state/olympus/reviewer/agent $cmd"

#!/bin/sh
# Copy to the private directory as connect and connect-provider.
# For direct mentions also install as connect-inbox and connect-wake.
# Use the operator's verified SSH alias and pre-provisioned host key.
set -eu
cd "$(dirname "$0")"
guest=$(jq -er .Guest policy.json)
test "$1" = "$guest"
id=$(jq -er .SandboxID policy.json)
sbx ls --json | jq -e --arg g "$guest" --arg id "$id" \
  'any(.[]; .name==$g and .id==$id and .status=="running")' >/dev/null
channel=$(jq -er .Channel policy.json)
member=$(jq -er .Handle policy.json)
case "$member$channel" in *[!A-Za-z0-9._-]*) exit 1;; esac
prefix=
case "$0" in
  *connect-author) cmd=author-worker; prefix='export OLYMPUS_CHECK="$HOME/.local/state/olympus/reviewer/check"; ' ;;
  *connect-inbox) cmd="automation inbox $member $channel" ;;
  *connect-wake) cmd="automation wait-inbox $channel" ;;
  *connect-provider)
    repo=$(jq -er .Repo policy.json)
    if [ "$#" -eq 2 ]; then
      # Read a literal key from the private grant. Never use a URL from Slack.
      repo=$(jq -er --arg r "$2" 'select(has($r)) | $r' review-repositories.json)
      printf '%s\n' "$repo" | grep -Eq '^[A-Za-z0-9][A-Za-z0-9._-]*/[A-Za-z0-9][A-Za-z0-9._-]*$' || exit 1
    fi
    case "$repo$channel" in *[!A-Za-z0-9._/-]*) exit 1;; esac
    cmd="review-api $repo $channel" ;;
  *) cmd=review-worker ;;
esac
exec ssh -T -o BatchMode=yes -o StrictHostKeyChecking=yes -o ConnectTimeout=8 \
  "$guest.sbx" "${prefix}exec ~/.local/state/olympus/reviewer/agent $cmd"

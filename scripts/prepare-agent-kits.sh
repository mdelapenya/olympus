#!/bin/sh
set -eu

case "${1:-}" in
  amd64|arm64) arch=$1 ;;
  *) echo "usage: sh scripts/prepare-agent-kits.sh amd64|arm64" >&2; exit 2 ;;
esac
test "$#" = 1 || exit 2

cd "$(dirname "$0")/.."
export GOTOOLCHAIN=go1.27.5 GOFLAGS=-buildvcs=false GOPROXY=off
export CGO_ENABLED=0 GOOS=linux GOARCH="$arch"
unset GOAMD64 GOARM64
temp_slack=
kit=kits/team-context
temp=$(mktemp -d "$kit/.agent-build.XXXXXXXX")
trap 'rm -rf "$temp" "$temp_slack"' EXIT
go build -trimpath -o "$temp/olympus-agent" ./cmd/olympus-agent
go version -m "$temp/olympus-agent" > "$temp/build-info"
test "$(head -n 1 "$temp/build-info")" = "$temp/olympus-agent: $GOTOOLCHAIN"
grep -Eq '^[[:space:]]*path[[:space:]]+github.com/mdelapenya/olympus/cmd/olympus-agent$' "$temp/build-info"
for entry in GOOS=linux GOARCH="$arch" CGO_ENABLED=0; do
  grep -Eq "^[[:space:]]*build[[:space:]]+${entry}$" "$temp/build-info"
done
temp_slack=$(mktemp -d kits/slack-socket-mode/.agent-build.XXXXXXXX)
cp "$temp/olympus-agent" "$temp_slack/olympus-agent"
chmod 0755 "$temp/olympus-agent" "$temp_slack/olympus-agent"
mv -f "$temp/olympus-agent" "$kit/olympus-agent"
mv -f "$temp_slack/olympus-agent" kits/slack-socket-mode/olympus-agent

#!/bin/sh
set -eu
cd "$(dirname "$0")"
export SLACK_MOCK_IMAGE=olympus-slack-mock:integration
go mod download
go mod verify
module=$(go list -m -f '{{.Dir}}' github.com/mdelapenya/testcontainers-go-slack)
test -n "$module"
sh "$module/build-image.sh"
go vet -tags slackintegration ./...
go test -tags slackintegration -race -count=1 -timeout=3m ./...

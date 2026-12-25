#!/bin/sh
set -eu
out=${1:-./build/olympus}
mkdir -p "$out"
export GOTOOLCHAIN=go1.27.5 GOFLAGS=-buildvcs=false GOPROXY=https://proxy.golang.org CGO_ENABLED=0
go build -trimpath -o "$out/olympus" ./cmd/olympus
for arch in amd64 arm64; do
  GOOS=linux GOARCH=$arch go build -trimpath -ldflags='-s -w' -o "$out/olympus-linux-$arch" ./cmd/olympus
done

#!/bin/sh
# Builds the tests helper (cmd/fleetci-tests) for the VMs, gzipped, into
# internal/testselect/helperbin, where fleetci embeds it: run by
# "go generate ./internal/testselect" before building fleetci. Without
# -buildvcs=false each commit's would differ, and no test of what embeds it
# could come from Go's cache.
set -eu
cd "$(dirname "$0")/.."
out=internal/testselect/helperbin
for arch in amd64 arm64; do
  CGO_ENABLED=0 GOOS=linux GOARCH=$arch go build -trimpath -buildvcs=false -ldflags="-s -w" -o "$out/fleetci-tests-$arch" ./cmd/fleetci-tests
  gzip -9nf "$out/fleetci-tests-$arch"
done

#!/usr/bin/env bash
# Builds DiskImager.exe for Windows (64-bit Intel/AMD and ARM) into ./dist.
# Needs Go (the version in go.mod) on any operating system.
# -buildvcs=false: the program is the same whether or not it is built in a
# git checkout, so its SHA-256 can be compared with another build.
set -euo pipefail
cd "$(dirname "$0")"
export CGO_ENABLED=0
# The website DiskImager talks to, and the pin of its certificate.
URL="${OM_CLOUD_URL-https://offline.management}"
PIN="${OM_CLOUD_PIN-y7jASFb89ZlxKQNCK3I4DhhS3k__9OVH35oD83Unhx4}"
# The public half of the key that signs DiskImager releases: the program
# upgrades itself only to a release whose signed manifest checks out
# against this key. Built without it, the program never upgrades itself.
KEY="${OM_RELEASE_KEY-8GQI5mirw63X0JmwMnyBMA5IZnEDM3nMI4Aux3txM0Q=}"
mkdir -p dist
for arch in amd64 arm64; do
  GOOS=windows GOARCH=$arch go build -trimpath -buildvcs=false \
    -ldflags "-s -w -H windowsgui -X main.cloudURL=$URL -X main.cloudPin=$PIN -X main.releaseKey=$KEY" \
    -o "dist/DiskImager-$arch.exe" ./cmd/diskimager
done
(cd dist && sha256sum DiskImager-*.exe > SHA256SUMS && cat SHA256SUMS)

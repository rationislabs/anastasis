#!/usr/bin/env bash
# Builds the release archives into dist/: one static linux binary per
# architecture with the README, licence and systemd unit, plus SHA256SUMS.
#
#     bash contrib/release.sh 0.1.0
set -euo pipefail
version=${1:?usage: release.sh VERSION (no leading v)}
cd "$(dirname "$0")/.."
rm -rf dist && mkdir dist
for arch in amd64 arm64; do
  name=anastasis-$version-linux-$arch
  mkdir "dist/$name"
  CGO_ENABLED=0 GOOS=linux GOARCH=$arch go build -trimpath \
    -ldflags "-s -w -X main.version=$version" -o "dist/$name/anastasis" ./cmd/anastasis
  mkdir "dist/$name/contrib"
  cp README.md LICENSE "dist/$name/"
  cp contrib/anastasis.service "dist/$name/contrib/"
  tar -C dist -czf "dist/$name.tar.gz" "$name"
  rm -r "dist/$name"
done
(cd dist && sha256sum ./*.tar.gz | sed 's# \./# #' > SHA256SUMS)

#!/bin/sh
# Build the release tarballs and checksums into dist/. Usage: scripts/release.sh v0.1.0
set -eu
V=${1:?usage: release.sh vX.Y.Z}
rm -rf dist; mkdir dist
for t in linux/amd64 linux/arm64 darwin/amd64 darwin/arm64; do
  o=${t%/*}; a=${t#*/}; d=estol_${V}_${o}_${a}
  mkdir -p "dist/$d"
  CGO_ENABLED=0 GOOS=$o GOARCH=$a go build -trimpath -ldflags "-s -w -X main.version=$V" -o "dist/$d/estol" .
  cp LICENSE README.md "dist/$d/"
  tar -C dist -czf "dist/$d.tar.gz" "$d"
  rm -rf "dist/$d"
done
(cd dist && shasum -a 256 *.tar.gz > checksums.txt)

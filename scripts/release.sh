#!/bin/sh
set -eu
cd "$(dirname "$0")/.."
version=${1:-v0.6.0}
case "$version" in v[0-9]*.[0-9]*.[0-9]*) ;; *) echo 'Expected vX.Y.Z' >&2; exit 1;; esac
out="dist/$version"
mkdir -p "$out"
for os in darwin linux; do
  for arch in amd64 arm64; do
    stage=$(mktemp -d)
    CGO_ENABLED=0 GOOS="$os" GOARCH="$arch" go build -trimpath -ldflags='-s -w' -o "$stage/cuebo-server" ./cmd/cuebo-server
    cp LICENSE README.md "$stage/"
    tar -czf "$out/cuebo-server_${version}_${os}_${arch}.tar.gz" -C "$stage" cuebo-server LICENSE README.md
    rm -rf "$stage"
  done
done
(cd "$out" && shasum -a 256 ./*.tar.gz | sed 's|  ./|  |' > SHA256SUMS)
printf 'Release packages: %s\n' "$out"

#!/usr/bin/env bash
# Builds the desktop helper for every supported system, with a checksum list.
#   scripts/build-helper.sh [version] [output folder]
# The release workflow runs this; install.sh downloads what it produces.
set -euo pipefail

version="${1:-dev}"
out="${2:-dist}"
cd "$(dirname "$0")/.."
rm -rf "$out"
mkdir -p "$out"

for target in linux/amd64 linux/arm64 darwin/arm64 darwin/amd64 windows/amd64; do
  os="${target%/*}"
  arch="${target#*/}"
  name="$os"
  ext=""
  if [ "$os" = darwin ]; then name=macos; fi
  if [ "$os" = windows ]; then ext=.exe; fi
  CGO_ENABLED=0 GOOS="$os" GOARCH="$arch" go build -trimpath \
    -ldflags "-s -w -X main.version=$version" \
    -o "$out/webprint-helper-$name-$arch$ext" ./helper
  echo "built webprint-helper-$name-$arch$ext"
done

cd "$out"
if command -v sha256sum >/dev/null 2>&1; then
  sha256sum webprint-helper-* > checksums.txt
else
  shasum -a 256 webprint-helper-* > checksums.txt
fi
echo "wrote checksums.txt"

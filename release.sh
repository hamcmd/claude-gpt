#!/bin/bash
# Publishes ready-made programs on GitHub, for Macs without Go. Use: ./release.sh v1.2.3
set -euo pipefail
cd "$(dirname "$0")"

version="${1:?Give a version, such as v1.2.3}"
git fetch -q
if [[ -n "$(git status --porcelain)" || "$(git rev-parse HEAD)" != "$(git rev-parse origin/main)" ]]; then
  echo "Commit and push everything to main first." >&2
  exit 1
fi
go vet ./...
go test ./...

rm -rf bin/release
mkdir -p bin/release
for processor in arm64 amd64; do
  GOOS=darwin GOARCH="$processor" CGO_ENABLED=0 go build -trimpath -ldflags='-s -w' -o "bin/release/claudex-$processor" .
done
cd bin/release
shasum -a 256 claudex-* > checksums.txt
gh release create "$version" claudex-arm64 claudex-amd64 checksums.txt --target "$(git rev-parse HEAD)" --title "$version" --generate-notes

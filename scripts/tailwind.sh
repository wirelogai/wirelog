#!/usr/bin/env bash
# Builds public/tailwind.css from the templates with a fixed version of the
# standalone Tailwind CLI, which it downloads to bin/ the first time.
#
#   scripts/tailwind.sh [build|watch]
set -euo pipefail

cd "$(dirname "$0")/.."
readonly version=4.3.5

system="$(uname -s)-$(uname -m)"
case "$system" in # the checksums are from the release's sha256sums.txt
  Darwin-arm64) name=macos-arm64 checksum=f3f4f5d1727e2b693b8f1c9a1492b5dd87008c86ea286bee1589cb458e6235fc ;;
  Darwin-x86_64) name=macos-x64 checksum=a63702686a3ed048b3135d84a73be49ea9d47f880c9b20e54b3ef60934ad8cdf ;;
  Linux-aarch64) name=linux-arm64 checksum=ffcd0d21dbd7c605dc12743ff0c0b47debc963c86b399674084c1c8f2c96ecad ;;
  Linux-x86_64) name=linux-x64 checksum=e47695cee3f0d90623a91f3939b08bdee610eb5ad99340adff9d4145b284d6cc ;;
  *) echo "no Tailwind CLI for $system" >&2; exit 1 ;;
esac
cli="bin/tailwindcss-$version"

if [[ ! -x "$cli" ]]; then
  mkdir -p bin
  curl -fsSL -o "$cli.tmp" "https://github.com/tailwindlabs/tailwindcss/releases/download/v$version/tailwindcss-$name"
  actual="$( (sha256sum "$cli.tmp" 2>/dev/null || shasum -a 256 "$cli.tmp") | cut -d' ' -f1)"
  if [[ "$actual" != "$checksum" ]]; then
    echo "the download has another checksum: $actual" >&2
    exit 1
  fi
  chmod +x "$cli.tmp"
  mv "$cli.tmp" "$cli"
fi

case "${1:-build}" in
  build) "$cli" -i internal/views/tailwind.css -o public/tailwind.css --minify ;;
  watch) "$cli" -i internal/views/tailwind.css -o public/tailwind.css --watch ;;
  *) echo "usage: $0 [build|watch]" >&2; exit 2 ;;
esac

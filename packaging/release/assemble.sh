#!/usr/bin/env bash
# Puts every release file in one flat directory and writes SHA256SUMS over it. Flat because GitHub
# serves release assets flat: a listed path such as bin/tasch-linux-amd64 would not be found by
# `sha256sum -c` on the downloader's side.
#
#   usage: assemble.sh <output-dir> <file>...
set -euo pipefail

out=$1
shift
rm -rf "$out"
mkdir -p "$out"
for f in "$@"; do
    # An unmatched glob arrives as itself, and must not pass for "nothing to add".
    [ -f "$f" ] || { echo "assemble: no such file: $f" >&2; exit 1; }
    dst="$out/$(basename "$f")"
    [ ! -e "$dst" ] || { echo "assemble: two files are named $(basename "$f")" >&2; exit 1; }
    cp "$f" "$dst"
done
cd "$out"
sha256sum -- * > ../SHA256SUMS.tmp
mv ../SHA256SUMS.tmp SHA256SUMS
cat SHA256SUMS

#!/usr/bin/env bash
# Names an image that was pushed by digest, and checks that each name still means that digest:
# the signatures and attestations are attached to the digest, not to the name.
#
#   usage: tag-image.sh <repository@sha256:...> <repository:tag>...
set -euo pipefail

source=$1
shift
want=${source#*@}
[ "$#" -gt 0 ] || { echo "tag-image: no tags given" >&2; exit 1; }
for tag in "$@"; do
    docker buildx imagetools create --tag "$tag" "$source"
    got=$(docker buildx imagetools inspect "$tag" --format '{{.Manifest.Digest}}')
    if [ "$got" != "$want" ]; then
        echo "tag-image: $tag is $got, not the signed $want" >&2
        exit 1
    fi
done

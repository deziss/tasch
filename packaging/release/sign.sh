#!/usr/bin/env bash
# Pushes the built image by digest, signs it and SHA256SUMS, and verifies both. Tags nothing:
# the caller does that once everything has passed.
#
#   usage: sign.sh <release-dir> <image-oci-layout-dir> <image-repository>
#
# Normally keyless: the certificate names the workflow, and EXPECT_IDENTITY is that name.
# With REHEARSAL=1 it signs with a throwaway key and writes to no transparency log, so that a
# rehearsal runs the same steps and leaves no public record.
set -euo pipefail

dir=$1
layout=$2
repo=$3

# Every file must match its checksum and every file must be listed.
check() {
    ( cd "$dir" && sha256sum --check --strict --quiet SHA256SUMS )
    diff <(cd "$dir" && sed 's/^[0-9a-f]*  //' SHA256SUMS | sort) \
        <(cd "$dir" && find . -type f ! -name SHA256SUMS ! -name '*.sigstore.json' -printf '%P\n' | sort)
}
check

digest=$(jq -er '.manifests | if length == 1 then .[0].digest else error("expected one image") end' "$layout/index.json")
image="$repo@$digest"

sign=()
verify=()
if [ "${REHEARSAL:-}" = 1 ]; then
    keys=$(mktemp -d)
    trap 'rm -rf "$keys"' EXIT
    export COSIGN_PASSWORD=
    cosign generate-key-pair --output-key-prefix "$keys/throwaway"
    cosign signing-config create --out "$keys/offline.json"
    sign=(--key "$keys/throwaway.key" --signing-config "$keys/offline.json")
    verify=(--key "$keys/throwaway.pub" --insecure-ignore-tlog=true)
else
    : "${EXPECT_IDENTITY:?set it to the signing workflow, or set REHEARSAL=1}"
    verify=(--certificate-identity "$EXPECT_IDENTITY"
        --certificate-oidc-issuer https://token.actions.githubusercontent.com)
fi

crane push "$layout" "$image"

cosign sign-blob --yes "${sign[@]}" --bundle "$dir/SHA256SUMS.sigstore.json" "$dir/SHA256SUMS"
cosign verify-blob "${verify[@]}" --bundle "$dir/SHA256SUMS.sigstore.json" "$dir/SHA256SUMS"

# --recursive signs each platform's manifest too, for a host that pins one of those.
cosign sign --yes --recursive "${sign[@]}" "$image"
cosign verify "${verify[@]}" "$image" >/dev/null

if [ "${REHEARSAL:-}" = 1 ]; then
    # A verification that cannot fail proves nothing.
    echo tampered > "$keys/other"
    if cosign verify-blob "${verify[@]}" --bundle "$dir/SHA256SUMS.sigstore.json" "$keys/other" 2>/dev/null; then
        echo "sign: a different file passed verification" >&2
        exit 1
    fi
    echo "a different file is rejected, as it should be"
fi

echo "image digest: $digest"
if [ -n "${GITHUB_OUTPUT:-}" ]; then
    echo "digest=$digest" >> "$GITHUB_OUTPUT"
    crane manifest "$image" | jq -er '.manifests[]
        | select(.platform.os == "linux")
        | "digest_\(.platform.architecture)=\(.digest)"' >> "$GITHUB_OUTPUT"
fi

# Verifying a release

Tasch runs the commands it is given on every node, so check what you install. The commands below
are for releases from v0.11.3 on. Set the release you downloaded first:

```bash
V=v0.11.3
SIGNER=deziss/tasch/.github/workflows/release-build.yml
```

## Files

Every file on the release page is listed in `SHA256SUMS`, which is signed. Check the signature,
then the files. This needs [cosign](https://github.com/sigstore/cosign) 3.0 or later.

```bash
cosign verify-blob \
  --bundle SHA256SUMS.sigstore.json \
  --certificate-identity "https://github.com/$SIGNER@refs/tags/$V" \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  SHA256SUMS

sha256sum --check --ignore-missing SHA256SUMS
```

The first command must print `Verified OK`, and the second `OK` for each file you have. On macOS
use `shasum -a 256 --check --ignore-missing SHA256SUMS`; on Windows compare
`Get-FileHash <file>` with the file's line.

## Where a file was built

With the [GitHub CLI](https://cli.github.com) (`gh`, logged in):

```bash
gh attestation verify tasch-linux-amd64 --repo deziss/tasch \
  --signer-workflow "$SIGNER" --source-ref "refs/tags/$V"
```

Keep `--signer-workflow`. Without it any workflow of the repository is accepted, and the
guarantee drops from SLSA Build Level 3 to Level 2. The release also carries the same provenance
as `provenance.sigstore.json`; add `--bundle provenance.sigstore.json` to use that file instead
of asking GitHub for it.

## The container image

Resolve the tag once and use the digest from then on; a tag can be moved.

```bash
IMAGE=ghcr.io/deziss/tasch
DIGEST=$(docker buildx imagetools inspect "$IMAGE:${V#v}" --format '{{.Manifest.Digest}}')

cosign verify \
  --certificate-identity "https://github.com/$SIGNER@refs/tags/$V" \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  "$IMAGE@$DIGEST"

gh attestation verify "oci://$IMAGE@$DIGEST" --repo deziss/tasch \
  --signer-workflow "$SIGNER" --source-ref "refs/tags/$V"

docker pull "$IMAGE@$DIGEST"
```

`tasch-<version>-docker-linux-amd64.tar`, for hosts that cannot reach ghcr.io, is a file like any
other: check it as above, then `docker load -i` it. It is built separately from the pushed image,
so its digest differs.

## What is inside (SBOM)

| File | Describes |
|------|-----------|
| `sbom.spdx.json` | the Go modules linked into the binaries |
| `sbom-image-linux-amd64.spdx.json`, `sbom-image-linux-arm64.spdx.json` | everything in the image, Alpine packages included |

All three are SPDX 2.3 and covered by `SHA256SUMS`. They are also attested against what they
describe:

```bash
gh attestation verify tasch-linux-amd64 --repo deziss/tasch --signer-workflow "$SIGNER" \
  --predicate-type https://spdx.dev/Document/v2.3
```

For the image, an SBOM is attested to each platform's own digest (shown by
`docker buildx imagetools inspect "$IMAGE@$DIGEST"`), not to the multi-platform one.

## Releases up to v0.11.2

These have `SHA256SUMS.sig` and `SHA256SUMS.pem` instead of a bundle, were signed by
`release.yml`, and have no provenance. Their `SHA256SUMS` lists binaries as `bin/<name>`, so
compare the hash of a downloaded binary by hand.

```bash
cosign verify-blob \
  --signature SHA256SUMS.sig --certificate SHA256SUMS.pem \
  --certificate-identity "https://github.com/deziss/tasch/.github/workflows/release.yml@refs/tags/$V" \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  SHA256SUMS
```

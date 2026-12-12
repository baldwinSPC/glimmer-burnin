# Verifying the `burnin` CLI

Each CLI release carries, per archive (`burnin_<version>_<os>_<arch>.tar.gz`):

- a cosign keyless signature (`.sig`) and certificate (`.pem`)
- an SPDX SBOM (`.spdx.sbom.json`)

`checksums.txt` is signed the same way and lists every archive and SBOM by
digest. The identity model is the one in [verifying-images.md](verifying-images.md):
the certificate records which workflow, in which repository, at which ref built
the file.

## Verify an archive

```sh
cosign verify-blob burnin_0.11.0_linux_amd64.tar.gz \
  --signature burnin_0.11.0_linux_amd64.tar.gz.sig \
  --certificate burnin_0.11.0_linux_amd64.tar.gz.pem \
  --certificate-identity-regexp '^https://github\.com/baldwinSPC/glimmer-burnin/\.github/workflows/release-cli\.yml@refs/tags/v' \
  --certificate-oidc-issuer 'https://token.actions.githubusercontent.com'
```

Success prints `Verified OK`; failure exits non-zero. Do not loosen the identity
or drop the issuer: that gives up most of what the signature is for.

To verify `checksums.txt`, use the same flags with `checksums.txt`,
`checksums.txt.sig` and `checksums.txt.pem`, then check your archive against it
with `sha256sum --check --ignore-missing checksums.txt`.

## Verify build provenance

Each archive also has a SLSA build provenance attestation, stored by GitHub.
With the [GitHub CLI](https://cli.github.com/):

```sh
gh attestation verify burnin_0.11.0_linux_amd64.tar.gz \
  --repo baldwinSPC/glimmer-burnin \
  --signer-workflow baldwinSPC/glimmer-burnin/.github/workflows/release-cli.yml
```

This checks that the archive's digest was attested by this repository's release
workflow. It complements the cosign signature; neither replaces the other.

## SBOM

The SBOM is SPDX JSON, listing the Go modules compiled into the binaries. It is
signed through `checksums.txt`; verify that first, then confirm the SBOM's
digest appears in it.

## How the release is built

The `release-cli` workflow runs tests and a vulnerability scan in a read-only
`test` job. The `release` job needs it, runs in the `release` environment, and
alone holds `contents: write`, `id-token: write` and `attestations: write`. Every action is pinned by
commit SHA.

The `release` environment only gates anything once a maintainer configures
required reviewers on it in the repository settings; that is not expressible in
the workflow file.

# Verifying published images

Every image this project publishes is signed with [cosign][] keyless signing.
There is no public key to distribute and no private key to leak: the signature
is bound to a short-lived certificate that records **which workflow, in which
repository, at which ref** produced it.

[cosign]: https://github.com/sigstore/cosign

That binding is the point. A signature that only proves "something signed this"
is worth very little. This one lets you gate on "this came from
`glimmer-burnin`'s own publish workflow" — as distinct from "someone with push
access to a registry".

## Verify

```sh
cosign verify \
  --certificate-identity-regexp '^https://github\.com/baldwinSPC/glimmer-burnin/\.github/workflows/publish-.*\.yml@refs/' \
  --certificate-oidc-issuer 'https://token.actions.githubusercontent.com' \
  ghcr.io/baldwinspc/glimmer-burnin:v0.10.4
```

The same command works for a runner image:

```sh
cosign verify \
  --certificate-identity-regexp '^https://github\.com/baldwinSPC/glimmer-burnin/\.github/workflows/publish-.*\.yml@refs/' \
  --certificate-oidc-issuer 'https://token.actions.githubusercontent.com' \
  ghcr.io/baldwinspc/glimmer-burnin-compute-smoke:v0.7.0
```

Success prints the certificate subject and the claims. Failure exits non-zero —
which is what you gate on.

### Pin the identity harder if you want to

The regexp above accepts either publish workflow and any ref. To accept only the
operator workflow, and only from a tag:

```sh
--certificate-identity-regexp '^https://github\.com/baldwinSPC/glimmer-burnin/\.github/workflows/publish-operator\.yml@refs/tags/'
```

Tightening it is safe and is encouraged. Loosening it — dropping
`--certificate-oidc-issuer`, or matching any repository — gives up most of what
the signature is for.

## What is signed

**Digests, never tags.**

Published tags are immutable by policy here, but a signature over a tag would be
a signature over a mutable *pointer*: it would still verify after the tag moved,
which is exactly the situation a signature exists to detect. The signature covers
the content a node actually pulls.

For a runner image there are **three** signatures:

| | |
|---|---|
| the manifest list | what a node's readiness gate references |
| `linux/amd64` child | separately pullable by digest |
| `linux/arm64` child | separately pullable by digest |

A mirror, a registry proxy, or anything that resolves a platform before pulling
will reference a child directly, and a signature on the list alone says nothing
about those. Whichever way the image is reached, the thing that is pulled is
signed.

## Gating a cluster on it

Verification at pull time is a cluster-policy concern rather than something this
operator does. Both [Kyverno][] and [Sigstore Policy Controller][] can enforce it
admission-side using the identity above.

[Kyverno]: https://kyverno.io/docs/writing-policies/verify-images/
[Sigstore Policy Controller]: https://docs.sigstore.dev/policy-controller/overview/

**This is worth doing for this project specifically.** A runner image is
executed by a node's readiness gate, against hardware a site is deciding whether
to accept. An unsigned image in that position decides acceptance.

## Also published

Alongside the signature, both workflows publish **SLSA provenance** and an
**SBOM**, attached to the image and inspectable with:

```sh
cosign download attestation ghcr.io/baldwinspc/glimmer-burnin:v0.10.4
```

Attestations answer "how was this built". The signature answers "did this come
from where it claims to". You want both, and they are not substitutes.

## Unverified images

Some runner images are published **before anyone has run them on real
hardware**. They are tagged `<version>-unverified`, never plain `<version>` and
never `latest`, and they carry the OCI annotation (on the index a tag points
at, and on each platform's manifest) and the label:

```
ai.glimmer.burnin.hardware-verification=unverified-on-hardware
```

A hardware-verified publish carries the same key with the value
`hardware-verified`. Images published before this key existed carry neither.

An unverified image is signed and attested **exactly** like any other. The
cosign command above verifies it unchanged, and that is deliberate: "nobody has
watched this pass on silicon" is a statement about what the image has been
tested against, not about where it came from. Verify the signature either way.

Read the annotation back with:

```sh
docker buildx imagetools inspect --raw ghcr.io/baldwinspc/glimmer-burnin-<runner>:<version>-unverified \
  | jq -r '.annotations["ai.glimmer.burnin.hardware-verification"]'
```

### Defaults are pinned only to verified digests

The operator and `burnin run` never select an unverified image on their own.
The default for each kind, in `pkg/runnerimages/images.go`, is pinned only to a
hardware-verified tag, and `TestNoDefaultIsAnUnverifiedTag` fails the build if
one ever points at an `-unverified` tag. Publishing an unverified image changes
no default.

### Opting in

To run one, name it yourself in `spec.runner.image`, preferably by digest:

```yaml
spec:
  kind: memory-retention
  runner:
    image: ghcr.io/baldwinspc/glimmer-burnin-memory-retention:<version>-unverified@sha256:<digest>
```

You then own the claim that it works on your hardware. Its own verdict still
applies: a runner that cannot measure your part reports **Error** (hardware
unjudged), not Pass. An unverified image still fails closed.

### What is verified and what is not

The source of truth for the defaults is `pkg/runnerimages/images.go`, which
also records what each pin was verified against. This table summarises it.
The unverified tags are created by a `publish-runner.yml` dispatch with
`mode=unverified` and `runners=all`, run from `main` after this mode merged.
That dispatch publishes every runner except `xpu-diag`, which stays unpublished
(see `runners/xpu-diag/README.md`), and its run records the version it used.

| Runner | Hardware-verified tag | Default? | Unverified tag |
|---|---|---|---|
| `compute-smoke` | `v0.7.0` | yes | `<version>-unverified` |
| `clockprobe` | `v0.7.1` | yes | `<version>-unverified` |
| `dcgm-diag` | `v0.7.3` | yes | `<version>-unverified` |
| `host-health` | `v0.7.2` | yes | `<version>-unverified` |
| `memory-bw` | `v0.8.0` | yes | `<version>-unverified` |
| `memory-stress` | `v0.6.2` | yes | `<version>-unverified` |
| `thermal-soak` | `v0.7.2` | yes | `<version>-unverified` |
| `gpu-burn` | `v0.7.2` | yes | `<version>-unverified` |
| `ib-write-bw` | `v0.6.5` | yes | `<version>-unverified` |
| `nccl` | `v0.9.1` | yes | `<version>-unverified` |
| `gpudirect-rdma` | `v0.6.4` | yes | `<version>-unverified` |
| `tcp-baseline` | `v0.1.2` | yes | `<version>-unverified` |
| `disk-io` | `v0.1.2` | yes | `<version>-unverified` |
| `gemm-sweep` | `v0.7.0` | yes | `<version>-unverified` |
| `clockprobe-rocm` | `v0.1.0` (gfx1151) | no; name it | `<version>-unverified` |
| `compute-smoke-rocm` | `v0.1.0` (gfx1151) | no; name it | `<version>-unverified` |
| `memory-bw-rocm` | `v0.1.0` (gfx1151) | no; name it | `<version>-unverified` |
| `gpu-burn-rocm` | `v0.1.0` (gfx1151) | no; name it | `<version>-unverified` |
| `thermal-soak-rocm` | `v0.1.0` (gfx1151) | no; name it | `<version>-unverified` |
| `nccl-rocm` | none | no | `<version>-unverified` |
| `cpu-bench` | none published | no | `<version>-unverified` |
| `memory-retention` | none | no | `<version>-unverified` |
| `power-swing` | none | no | `<version>-unverified` |
| `fingerprint-probe` | none | no | `<version>-unverified` |
| `fabric-soak` | none | no | `<version>-unverified` |
| `xpu-diag` | none | no | not published |

Several verified pins are older than their runner's current source
(`go run ./hack/checkpins` lists them). The unverified tag of such a runner is
newer than its pin and has not been run on hardware; the pin has. Moving a pin
to a newer tag is a separate hardware-verification claim, made one runner at a
time.

## If verification fails

Do not deploy the image. In order of likelihood:

1. **The tag is older than signing.** Images published before this landed carry
   no signature. Check the release notes for the first signed version; there is
   no way to add a signature retroactively without republishing a tag, and this
   project never republishes a tag.
2. **The identity regexp does not match.** The workflow filename or the ref
   pattern may have changed. Inspect what is actually there with
   `cosign verify --certificate-identity-regexp '.*' --certificate-oidc-issuer 'https://token.actions.githubusercontent.com' <image>`
   and compare — but do not leave it that loose.
3. **The image genuinely is not from this repository.** That is the case this
   document exists for.

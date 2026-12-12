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

The publish workflows refuse to run from any ref except `main` and release tags
(`v*`), so a certificate for any other ref is not one this project produced. The
identity below says so: it is pinned to the workflow file **and** to those two
refs.

A release tag publishes the operator image through `release.yml`, which calls
`publish-operator.yml`. The certificate identity is the called workflow's file
at the tag, so the same expressions verify an image whether it was dispatched by
hand or published by a release. Runner images are only ever dispatched by hand.

```sh
cosign verify \
  --certificate-identity-regexp '^https://github\.com/baldwinSPC/glimmer-burnin/\.github/workflows/publish-operator\.yml@refs/(heads/main|tags/v[0-9][^/]*)$' \
  --certificate-oidc-issuer 'https://token.actions.githubusercontent.com' \
  ghcr.io/baldwinspc/glimmer-burnin:v0.10.4
```

For a runner image, the same with the runner workflow:

```sh
cosign verify \
  --certificate-identity-regexp '^https://github\.com/baldwinSPC/glimmer-burnin/\.github/workflows/publish-runner\.yml@refs/(heads/main|tags/v[0-9][^/]*)$' \
  --certificate-oidc-issuer 'https://token.actions.githubusercontent.com' \
  ghcr.io/baldwinspc/glimmer-burnin-compute-smoke:v0.7.0
```

The Helm chart is signed the same way by `publish-chart.yml`, by digest, once a
release has published it (the first release after this was added):

```sh
cosign verify \
  --certificate-identity-regexp '^https://github\.com/baldwinSPC/glimmer-burnin/\.github/workflows/publish-chart\.yml@refs/(heads/main|tags/v[0-9][^/]*)$' \
  --certificate-oidc-issuer 'https://token.actions.githubusercontent.com' \
  ghcr.io/baldwinspc/charts/glimmer-burnin@sha256:<digest from the release notes>
```

Success prints the certificate subject and the claims. Failure exits non-zero —
which is what you gate on.

To accept only release tags and never `main`, replace the ref group with
`tags/v[0-9][^/]*`. Loosening the pattern — a `.*` after `@`, dropping
`--certificate-oidc-issuer`, or matching any repository or any workflow —
gives up most of what the signature is for.

### Verify the provenance attestation

Each image also carries a GitHub-signed SLSA provenance attestation, bound to
the manifest list digest (runners) or the image digest (operator):

```sh
gh attestation verify oci://ghcr.io/baldwinspc/glimmer-burnin:v0.10.4 \
  --repo baldwinSPC/glimmer-burnin \
  --signer-workflow baldwinSPC/glimmer-burnin/.github/workflows/publish-operator.yml
```

### What the signature does not prove

The certificate records the workflow and the ref, not who approved the run.
Publishing is gated by the `publish` GitHub Environment, whose required
reviewers are a repository setting. A signature from `main` therefore means
"the publish workflow, at a commit on `main`, ran and was approved under
whatever the environment's rules were at the time" — it is only as strong as
those rules.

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

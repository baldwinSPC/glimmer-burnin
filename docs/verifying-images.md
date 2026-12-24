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
  ghcr.io/baldwinspc/glimmer-burnin:v0.12.2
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

### cosign v3

These images are signed with cosign v2 (v2.6.6), which stores the signature in
the registry as a `.sig` tag beside the image. cosign v3 looks for its new
bundle format by default, finds none, and reports `no matching signatures` for
an image that is correctly signed. With cosign v3, add
`--new-bundle-format=false` to each command above (cosign v3 accepts it and
prints a deprecation warning):

```sh
cosign verify --new-bundle-format=false \
  --certificate-identity-regexp '^https://github\.com/baldwinSPC/glimmer-burnin/\.github/workflows/publish-runner\.yml@refs/(heads/main|tags/v[0-9][^/]*)$' \
  --certificate-oidc-issuer 'https://token.actions.githubusercontent.com' \
  ghcr.io/baldwinspc/glimmer-burnin-compute-smoke:v0.7.0
```

cosign v2 needs no flag. `cosign version` prints which you have. `burnin run`
with `--cosign-identity` or `--cosign-key` reads the version itself and adds the
flag under cosign v3.

To accept only release tags and never `main`, replace the ref group with
`tags/v[0-9][^/]*`. Loosening the pattern — a `.*` after `@`, dropping
`--certificate-oidc-issuer`, or matching any repository or any workflow —
gives up most of what the signature is for.

### Verify the provenance attestation

Each image also carries a GitHub-signed SLSA provenance attestation, bound to
the manifest list digest (runners) or the image digest (operator):

```sh
gh attestation verify oci://ghcr.io/baldwinspc/glimmer-burnin:v0.12.2 \
  --repo baldwinSPC/glimmer-burnin \
  --signer-workflow baldwinSPC/glimmer-burnin/.github/workflows/publish-operator.yml
```

### All of it in one command, as an outsider

[`hack/signing/verify-published-image.sh`](../hack/signing/verify-published-image.sh)
runs the checks above against one image, from a client with no registry
credentials (it points `DOCKER_CONFIG` at an empty directory):

```sh
hack/signing/verify-published-image.sh \
  ghcr.io/baldwinspc/glimmer-burnin-compute-smoke@sha256:b4458e3f1aeb092f9d527ffb48c06209b56598890bd3e0d02f0aa9d356f27604
```

It takes a digest, never a tag, and picks the publish workflow from the image
name (`glimmer-burnin` is the operator, `glimmer-burnin-*` a runner,
`charts/*` the chart). In order, it checks that the registry serves the digest
anonymously; that `cosign verify` accepts the signature with the identity
above; that `gh attestation verify` accepts the SLSA provenance; and that a
signature check against a workflow that never publishes is rejected as an
identity mismatch, so the identity check is known to be able to fail. Network
errors are retried three times and then fail. Exit 0 means every check passed.

It needs `cosign`, `curl`, `jq` and `gh`. `gh` must be logged in as any GitHub
user: the attestation API wants a token, not access to this repository. The
script passes `--new-bundle-format=false` so cosign v3 finds the signatures
that the publish workflows' cosign v2 wrote; without it, cosign v3 reports
"no matching signatures" for a signed image.

CI's `verify-published-image` job runs this script on every change, against
the digest above (published by `publish-runner.yml` from `main`, with
cosign v2.6.6, as `v0.11.0-unverified`). That tag says nobody has run the image
on hardware. It is signed and attested like any other image, and it is pinned
here because it was among the first publishes to carry both a signature and a GitHub
attestation. Operator images up to `v0.10.4` are signed but have no GitHub
attestation, so the attestation step fails for them.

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

For a runner image there is one signature on the manifest list and one on each
platform child: **three** for a two-platform runner, two for an amd64-only one
(the ROCm runners and `rvs-diag`):

| | |
|---|---|
| the manifest list | what a node's readiness gate references |
| `linux/amd64` child | separately pullable by digest |
| `linux/arm64` child | separately pullable by digest (two-platform runners only) |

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
cosign download attestation ghcr.io/baldwinspc/glimmer-burnin:v0.12.2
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

A **verified** publish proposes its new defaults: the `pins` job of
`publish-runner.yml` opens one pull request (branch `automation/runner-pins`)
that pins exactly the runners that run published to their new digests, or
updates that pull request if one is already open. An **unverified** publish
opens no pull request at all; there is no separate unverified pin set, and an
unverified image is only ever used by naming it in `spec.runner.image`. The
pull request is not merged automatically: each pin is a hardware-verification
claim, recorded in review.

### The pins GitHub App

The `pins` job pushes `automation/runner-pins` and opens its pull request with
a GitHub App installation token, not `GITHUB_TOKEN`: a pull request opened with
`GITHUB_TOKEN` starts no CI, so it could never pass its required checks. The
job mints the token with `actions/create-github-app-token`, scoped to this
repository only with `contents: write` and `pull-requests: write`; the job's
own `GITHUB_TOKEN` keeps only `contents: read`. There is no fallback: if either
secret below is missing, the job's first step fails with an `::error::` naming
both, and no pull request is opened.

To set it up, once:

1. Create a GitHub App owned by the account that owns this repository. It needs
   no webhook (clear **Active**) and no callback URL. Under **Repository
   permissions** grant exactly **Contents: Read and write** and **Pull
   requests: Read and write** (**Metadata: Read-only** is added
   automatically), and leave every other permission at **No access**.
2. Install the App on that account, choose **Only select repositories**, and
   select only this repository.
3. Generate a private key for the App (a `.pem` file).
4. Add two repository secrets (**Settings → Secrets and variables → Actions**):
   - `PINS_APP_ID`: the App's numeric App ID, from its settings page.
   - `PINS_APP_PRIVATE_KEY`: the whole `.pem` file, including its `BEGIN` and
     `END` lines.

   The job runs in the `publish` environment, where an environment secret of
   the same name would override the repository secret; do not add one there.

To rotate the key, generate a new one, replace `PINS_APP_PRIVATE_KEY`, and
delete the old key from the App. The App has no `workflows` permission, so
GitHub may refuse a push that brings changes to `.github/workflows/` from
`main` into an open pins pull request; the job then fails at the push and the
pull request needs a person.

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
| `clockprobe-rocm` | `v0.1.0` (gfx1151) | on an `amd` node | `<version>-unverified` |
| `compute-smoke-rocm` | `v0.1.0` (gfx1151) | on an `amd` node | `<version>-unverified` |
| `memory-bw-rocm` | `v0.1.0` (gfx1151) | on an `amd` node | `<version>-unverified` |
| `gpu-burn-rocm` | `v0.1.0` (gfx1151) | on an `amd` node | `<version>-unverified` |
| `thermal-soak-rocm` | `v0.1.0` (gfx1151) | on an `amd` node | `<version>-unverified` |
| `nccl-rocm` | none | no | `<version>-unverified` |
| `cpu-bench` | none published | no | `<version>-unverified` |
| `memory-retention` | none | no | `<version>-unverified` |
| `power-swing` | none | no | `<version>-unverified` |
| `fingerprint-probe` | none | no | `<version>-unverified` |
| `fabric-soak` | none | no | `<version>-unverified` |
| `xpu-diag` | none | no | not published |

A ROCm default is chosen only for a node whose fingerprint declares vendor
`amd` (`vendorDefaults` in `pkg/runnerimages/images.go`); elsewhere name it.
Runners with a directory under `runners/` but no row here have no
hardware-verified tag and no default (`WithoutDefault` in the same file).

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
3. **You are running cosign v3** and left out `--new-bundle-format=false`. See
   [cosign v3](#cosign-v3).
4. **The image genuinely is not from this repository.** That is the case this
   document exists for.

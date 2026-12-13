#!/usr/bin/env bash
# Verify a published image the way someone outside this project would: with no
# registry credentials, against the signing identity of this repository's own
# publish workflow, by digest.
#
#   hack/signing/verify-published-image.sh ghcr.io/baldwinspc/<image>@sha256:<digest>
#
# Checks, in order, and fails on the first that does not hold:
#
#   1. the reference is a digest, not a tag (a tag is a pointer that can move);
#   2. the registry serves that digest to an anonymous client;
#   3. `cosign verify` accepts its signature, with the keyless identity pinned to
#      this repository's publish workflow at `main` or a `v*` tag;
#   4. `gh attestation verify` accepts its SLSA build provenance, signed by the
#      same workflow in this repository;
#   5. a signature check against a workflow that never publishes is REJECTED as
#      an identity mismatch, so check 3 is known to be able to fail.
#
# Network errors are retried a bounded number of times and then fail. Nothing
# here turns a failure into a pass: a retry can only delay the exit code, never
# change it. Exit 0 means every check passed; any other exit means do not deploy.
#
# Requires: cosign (v2.6.6 in CI), gh (authenticated as any GitHub user: the
# attestation API needs a token, not access to this repository), curl, jq.
# See docs/verifying-images.md.

set -euo pipefail

readonly REPO='baldwinSPC/glimmer-burnin'
readonly ISSUER='https://token.actions.githubusercontent.com'
readonly ATTEMPTS="${VERIFY_ATTEMPTS:-3}"

die() { echo "verify-published-image: $*" >&2; exit 1; }

[ $# -eq 1 ] || die "usage: $0 ghcr.io/baldwinspc/<image>@sha256:<64 hex digits>"
ref="$1"

# 1. A digest, and only a digest. `repo:tag@sha256:...` is accepted (the tag is
#    then ignored by every tool below); `repo:tag` alone is not.
[[ "$ref" =~ ^(ghcr\.io/baldwinspc/[a-z0-9._/-]+)(:[A-Za-z0-9._-]+)?@(sha256:[0-9a-f]{64})$ ]] \
  || die "$ref is not ghcr.io/baldwinspc/<image>@sha256:<digest>. Verify a digest, never a tag."
repo="${BASH_REMATCH[1]}"
digest="${BASH_REMATCH[3]}"
image="${repo}@${digest}"

# The workflow that publishes this repository's images. The identity is pinned
# to its file at `main` or a release tag: the publish workflows refuse every
# other ref, so a certificate for any other ref was not produced by them.
case "$repo" in
  ghcr.io/baldwinspc/glimmer-burnin)   workflow=publish-operator.yml ;;
  ghcr.io/baldwinspc/glimmer-burnin-*) workflow=publish-runner.yml ;;
  ghcr.io/baldwinspc/charts/*)         workflow=publish-chart.yml ;;
  *) die "$repo is not an image this project publishes" ;;
esac
identity() {
  printf '^https://github\\.com/baldwinSPC/glimmer-burnin/\\.github/workflows/%s@refs/(heads/main|tags/v[0-9][^/]*)$' \
    "${1//./\\.}"
}

for tool in cosign gh curl jq; do
  command -v "$tool" >/dev/null || die "$tool is not on PATH"
done

# No registry credentials: an empty docker config, so every pull below is the
# anonymous one an outsider gets.
DOCKER_CONFIG="$(mktemp -d)"
export DOCKER_CONFIG
trap 'rm -rf "$DOCKER_CONFIG"' EXIT

# retry <name> <cmd...>: run cmd up to ATTEMPTS times; return its last status.
retry() {
  local name="$1"; shift
  local n=1
  local rc
  while :; do
    rc=0
    "$@" || rc=$?
    [ "$rc" -eq 0 ] && return 0
    if [ "$n" -ge "$ATTEMPTS" ]; then
      echo "verify-published-image: $name failed after $n attempt(s)" >&2
      return "$rc"
    fi
    echo "verify-published-image: $name failed (attempt $n of $ATTEMPTS), retrying" >&2
    sleep $((n * 5))
    n=$((n + 1))
  done
}

# 2. The registry serves the digest anonymously.
path="${repo#ghcr.io/}"
anonymous_manifest() {
  local token
  token="$(curl -fsS "https://ghcr.io/token?scope=repository:${path}:pull" | jq -er .token)" || return 1
  curl -fsS -o /dev/null \
    -H "Authorization: Bearer ${token}" \
    -H 'Accept: application/vnd.oci.image.index.v1+json, application/vnd.oci.image.manifest.v1+json, application/vnd.docker.distribution.manifest.list.v2+json, application/vnd.docker.distribution.manifest.v2+json' \
    "https://ghcr.io/v2/${path}/manifests/${digest}"
}
retry "anonymous pull of ${image}" anonymous_manifest
echo "ok: ${image} is served to an anonymous client"

# 3. The signature. --new-bundle-format=false reads the signature where the
#    publish workflows' cosign v2 stores it; cosign v3 defaults to the new format
#    and would otherwise report "no matching signatures" for a signed image.
sigout="$(mktemp)"
verify_signature() {
  cosign verify \
    --new-bundle-format=false \
    --certificate-identity-regexp "$(identity "$workflow")" \
    --certificate-oidc-issuer "$ISSUER" \
    "$image" >"$sigout"
}
retry "cosign verify" verify_signature
jq -e --arg d "$digest" 'length > 0 and all(.[]; .critical.image["docker-manifest-digest"] == $d)' \
  "$sigout" >/dev/null || die "cosign verified, but not a signature over ${digest}"
echo "ok: signed by ${REPO}/.github/workflows/${workflow} at main or a v* tag"

# 4. The provenance attestation.
verify_attestation() {
  gh attestation verify "oci://${image}" \
    --repo "$REPO" \
    --signer-workflow "${REPO}/.github/workflows/${workflow}" >/dev/null
}
retry "gh attestation verify" verify_attestation
echo "ok: SLSA provenance attested by ${REPO}/.github/workflows/${workflow}"

# 5. The negative control. The image was just fetched and verified, so the
#    network is up; this must fail, and fail BECAUSE the identity does not
#    match. A failure for any other reason (a timeout, a missing flag) would
#    look the same by exit code, so the message is checked too.
negout="$(mktemp)"
if cosign verify \
    --new-bundle-format=false \
    --certificate-identity-regexp "$(identity not-a-publish-workflow.yml)" \
    --certificate-oidc-issuer "$ISSUER" \
    "$image" >/dev/null 2>"$negout"; then
  die "a wrong workflow identity verified ${image}; the identity check proves nothing"
fi
# cosign v2.6.6 reports "expected SAN value to match regex"; v3 reports "none of
# the expected identities matched". Both name the identity, not the network.
grep -Eq 'expected SAN value to match regex|none of the expected identities matched' "$negout" \
  || { cat "$negout" >&2; die "the wrong-identity check failed for a reason other than the identity"; }
echo "ok: a signature check against any other workflow is rejected"

echo "verified: ${image}"

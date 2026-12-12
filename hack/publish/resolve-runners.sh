#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# Copyright the Glimmer authors.
#
# Resolve a publish-runner.yml dispatch into the exact set of images it builds.
#
# This is the prepare job of .github/workflows/publish-runner.yml, as a file,
# so that hack/publish/resolve_test.go can run it on every PR. The publish
# workflow runs by hand and rarely, which makes it the code least likely to be
# noticed when it breaks. The decisions here are the ones that matter, and the
# test exercises them: which tag gets created, which platforms each runner gets,
# and which requests are refused before anything is built.
#
# Written for bash 3.2 (macOS) as well as the hosted runner's bash 5, because
# the test runs on developer machines too. That rules out ${v,,}, mapfile and
# associative arrays.
#
# INPUT (environment):
#   RUNNER       the single-runner choice input (used when RUNNERS is empty)
#   RUNNERS      optional list, comma- or space-separated, or the word `all`.
#                Overrides RUNNER when non-empty.
#   VERSION      the version input, e.g. v0.11.0. Never carries the suffix.
#   MODE         `verified` (default) or `unverified`
#   CUDA_ARCH    the cuda_arch input: `default` or an explicit gencode
#   OWNER        github.repository_owner (any case)
#   RUNNERS_DIR  where the runner directories live (default: runners)
#
# OUTPUT (to $GITHUB_OUTPUT if set, otherwise stdout), one key=value per line:
#   tag           the tag every image in this dispatch gets
#   verification  hardware-verified | unverified-on-hardware
#   arch          the CUDA_ARCH build arg ('' for `default`)
#   runners       JSON array, one object per runner, for the merge job's matrix
#   builds        JSON array, one object per (runner, platform), for the build
#                 job's matrix
#
# Exit 1 with a `::error::` line on any refusal. Nothing has been built yet
# when this runs, so every refusal here costs nothing.
set -euo pipefail
# Word-split lists below are runner names, never globs: a runner input of `*`
# must be refused as a name, not expanded against the working directory.
set -f

RUNNER="${RUNNER:-}"
RUNNERS="${RUNNERS:-}"
VERSION="${VERSION:-}"
MODE="${MODE:-verified}"
CUDA_ARCH="${CUDA_ARCH:-default}"
OWNER="${OWNER:-}"
RUNNERS_DIR="${RUNNERS_DIR:-runners}"

die() {
	echo "::error::$*"
	exit 1
}

# ── Mode and tag ───────────────────────────────────────────────────────────────
#
# An unverified publish is a REAL publish — signed, attested, immutable — of an
# image nobody has run on hardware. The only things that make it different are
# the tag suffix and the annotation, so both are decided here, once, and every
# later step reads them rather than re-deriving them.
#
# The suffix is ADDED, never typed. A version input that already says
# "unverified" is refused in both modes: in verified mode it would publish a
# hardware-verified annotation on a tag that says the opposite, and in
# unverified mode it would produce "-unverified-unverified".
case "${MODE}" in
verified) verification=hardware-verified ;;
unverified) verification=unverified-on-hardware ;;
*) die "mode must be 'verified' or 'unverified', got '${MODE}'" ;;
esac

[ -n "${VERSION}" ] || die "version is required"
case "${VERSION}" in
*unverified*) die "version '${VERSION}' already says 'unverified'. Give the bare version (e.g. v0.11.0) and pick mode=unverified; the suffix is added for you." ;;
esac
# `latest` is never published, in either mode. A floating tag changes the test
# under every profile that names it with no audit trail, and an unverified
# image reachable as `latest` is the one thing this mode must never produce.
lower_version="$(printf '%s' "${VERSION}" | tr '[:upper:]' '[:lower:]')"
[ "${lower_version}" != latest ] || die "refusing to publish the tag 'latest'. Every tag this workflow creates is a pinned version."

if [ "${MODE}" = unverified ]; then
	tag="${VERSION}-unverified"
else
	tag="${VERSION}"
fi

# ── Which runners ──────────────────────────────────────────────────────────────
list="$(printf '%s' "${RUNNERS}" | tr ',' ' ' | xargs)"
if [ -z "${list}" ]; then
	list="$(printf '%s' "${RUNNER}" | xargs)"
fi
[ -n "${list}" ] || die "no runner named: set the runner input, or runners"

if [ "${list}" = all ]; then
	# `all` is an unverified-mode convenience only. Publishing every runner as
	# hardware-verified in one dispatch is a claim nobody can have checked —
	# each verified publish is spent one runner at a time (CLAUDE.md, "Never
	# bulk-repin").
	[ "${MODE}" = unverified ] || die "runners=all is only accepted with mode=unverified. A verified publish is a per-runner hardware claim; name the runners."
	list=""
	set +f
	dirs=("${RUNNERS_DIR}"/*/)
	set -f
	for d in "${dirs[@]}"; do
		name="$(basename "${d}")"
		[ -f "${RUNNERS_DIR}/${name}/Dockerfile" ] || continue
		# xpu-diag is a deliberate spike that must not be published until its
		# spike's recommendation changes (runners/xpu-diag/README.md). It can
		# still be named explicitly; `all` will not sweep it up.
		[ "${name}" != xpu-diag ] || continue
		list="${list} ${name}"
	done
	list="$(printf '%s' "${list}" | xargs)"
	[ -n "${list}" ] || die "runners=all found no runner directory with a Dockerfile under ${RUNNERS_DIR}/"
else
	for name in ${list}; do
		[ "${name}" != all ] || die "'all' cannot be combined with named runners"
	done
fi

# Dedupe, keeping first-seen order.
seen=" "
ordered=""
for name in ${list}; do
	case "${seen}" in *" ${name} "*) continue ;; esac
	seen="${seen}${name} "
	ordered="${ordered} ${name}"
done
list="$(printf '%s' "${ordered}" | xargs)"
n=0
for _ in ${list}; do n=$((n + 1)); done

# ── The gencode build arg ──────────────────────────────────────────────────────
#
# `default` is the sentinel for "each Dockerfile's per-platform default", and
# the Dockerfiles spell that as an EMPTY CUDA_ARCH.
#
# An explicit gencode is refused for a multi-runner dispatch. It is applied to
# both host platforms of every runner that reads it, and "sm_121a for the whole
# catalogue" is never what anyone means: the soak family ignores it, and
# compute-smoke would ship an amd64 image full of GB10 code that no x86 host can
# run. Publish that one runner on its own.
if [ "${CUDA_ARCH}" = default ]; then
	arch=""
else
	[ "${n}" -eq 1 ] || die "cuda_arch=${CUDA_ARCH} with ${n} runners. An explicit gencode applies to every runner and both platforms; publish the runner that needs it on its own, or use cuda_arch=default."
	arch="${CUDA_ARCH}"
	echo "::warning::cuda_arch=${CUDA_ARCH} is applied to BOTH linux/amd64 and linux/arm64. Check it is a gencode that exists on both, or publish one platform at a time." >&2
fi

# ── Per-runner platforms ───────────────────────────────────────────────────────
#
# Every runner is two-platform EXCEPT the ones below: AMD publishes the ROCm
# apt toolchain for linux/amd64 only, and every AMD accelerator host this fleet
# could measure with it is amd64 too, so an arm64 leg would build an image for a
# machine that does not exist. This is the SAME list ci.yml's runner-images
# matrix excludes arm64 for. Nothing enforces that the two agree; keep them
# beside each other under review (#319).
amd64_only() {
	case "$1" in
	clockprobe-rocm | compute-smoke-rocm | memory-bw-rocm | nccl-rocm | thermal-soak-rocm | gpu-burn-rocm | hpl-mxp-rocm | power-swing-rocm | gemm-sweep-rocm | vram-pattern-rocm | pcie-link-soak-rocm | p2p-link-soak-rocm) return 0 ;;
	# Intel Data Center GPU hosts, and this Dockerfile's Level Zero .deb URLs
	# are amd64-specific.
	xpu-diag) return 0 ;;
	# ROCm Validation Suite, built from source against the ROCm toolchain.
	rvs-diag) return 0 ;;
	esac
	return 1
}

owner_lc="$(printf '%s' "${OWNER}" | tr '[:upper:]' '[:lower:]')"
[ -n "${owner_lc}" ] || die "OWNER is empty"

amd64='{"platform":"linux/amd64","host":"ubuntu-latest","arch":"amd64"}'
arm64='{"platform":"linux/arm64","host":"ubuntu-24.04-arm","arch":"arm64"}'

runners_json=""
builds_json=""
for name in ${list}; do
	# The name becomes a path, an image name and an artifact name. Single
	# hyphens only: the build job names its digest artifacts
	# digest_<runner>_<arch>, and the merge job downloads digest_<runner>_*,
	# which must not also match a sibling such as nccl-rocm when <runner> is
	# nccl. An underscore cannot appear here, so it cannot.
	printf '%s' "${name}" | grep -qE '^[a-z0-9]+(-[a-z0-9]+)*$' ||
		die "'${name}' is not a runner name"
	[ -f "${RUNNERS_DIR}/${name}/Dockerfile" ] ||
		die "'${name}' is not a runner: ${RUNNERS_DIR}/${name}/Dockerfile does not exist"

	package="glimmer-burnin-${name}"
	image="ghcr.io/${owner_lc}/${package}"
	ref="${image}:${tag}"
	# Guard against anything the registry will reject, rather than discovering
	# it minutes into a build.
	printf '%s' "${ref}" | grep -qE '^ghcr\.io/[a-z0-9._-]+/[a-z0-9._-]+:[A-Za-z0-9._-]+$' ||
		die "refusing to build malformed reference '${ref}'"

	if amd64_only "${name}"; then
		echo "::notice::${name} is amd64-only; publishing linux/amd64 alone, no arm64 leg" >&2
		legs="${amd64}"
		want="linux/amd64"
		count=1
	else
		legs="${amd64} ${arm64}"
		want="linux/amd64 linux/arm64"
		count=2
	fi

	r="{\"runner\":\"${name}\",\"package\":\"${package}\",\"image\":\"${image}\",\"ref\":\"${ref}\",\"want\":\"${want}\",\"count\":${count}}"
	runners_json="${runners_json:+${runners_json},}${r}"
	for leg in ${legs}; do
		# Splice runner and image into the platform object.
		b="{\"runner\":\"${name}\",\"image\":\"${image}\",${leg#\{}"
		builds_json="${builds_json:+${builds_json},}${b}"
	done
	echo "publishing ${ref} (${want})" >&2
done

out="${GITHUB_OUTPUT:-/dev/stdout}"
{
	echo "tag=${tag}"
	echo "verification=${verification}"
	echo "arch=${arch}"
	echo "runners=[${runners_json}]"
	echo "builds=[${builds_json}]"
} >>"${out}"

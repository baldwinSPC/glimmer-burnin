# Runner image for the "compute-smoke" TestKind on AMD accelerators — selected
# per node via spec.runner.imagesByVendor ({vendor: amd}), never as a kind of
# its own.  It runs one 16x16x16 matrix-core GEMM per precision (bf16, fp16)
# against a host reference, in milliseconds, and proves ONE thing: the real
# matrix-core instruction path executed on this part and produced the right
# answer.
#
# PLATFORM: linux/amd64 ONLY, deliberately — same reasoning as clockprobe-rocm.
# AMD publishes the ROCm toolchain and its container images for amd64 alone,
# and every AMD accelerator host is amd64.  ci.yml excludes the arm64 matrix
# leg; publish-runner.yml's two-platform assertion must grow per-runner
# platform awareness before this is ever published (issue #319).
#
# Licensing — the final image ships its accelerator runtime, which the NVIDIA
# runners do not: the ROCm/HIP userspace is MIT, so carrying it is compatible
# with this repository's permissive-only rule.
#   - our source        Apache-2.0   (compute_smoke_rocm.cc, gfx_gate.h,
#                                    wmma_tile.h)
#   - third-party       none.  The matrix instructions come from the compiler's
#                       own gfx11 WMMA builtins, not from a library — see
#                       wmma_tile.h for why rocWMMA could not be used.
#   - shipped runtime   MIT          (ROCm HIP runtime and its ROCm deps)
#
# Build from AMD's devel image rather than assembling ROCm from apt.  That is
# the convention every NVIDIA runner here follows with nvcr.io/nvidia/cuda:*-devel,
# and clockprobe-rocm's first two CI builds are the record of what the other
# way costs: Ubuntu's universe hipcc shadowed AMD's, and the hand-picked
# package set could not link device code.  See that runner's README.
ARG ROCM_IMAGE=docker.io/rocm/dev-ubuntu-24.04:7.2.3-complete@sha256:ec1b59bf75ec1122e7a091c0be82301ba12458b038499ef96a5c115876bd78d2
FROM ${ROCM_IMAGE} AS build

# The offload targets this image carries device code for.
#
# There is NO JIT FALLBACK in HIP, so this list is exactly the set of parts this
# image can measure — a target absent from it has no code here at all, which the
# runner reports as an Error (hardware unjudged), never a Skip and never a Fail.
#
#   gfx1151  Strix Halo / Ryzen AI Max — the hardware this runner exists for
#   gfx1100  RDNA3 dGPU (7900 class)   — the nearest common desktop part
#
# BOTH ARE gfx11, and that is a limitation rather than a choice. The kernels use
# the compiler's wave32 WMMA builtins directly because rocWMMA — which would
# have covered CDNA's MFMA from the same source — refuses to compile for
# gfx1151 at all (see wmma_tile.h). CDNA parts are therefore NOT covered by this
# image, and gfx_gate.h's kernelCovers reports one as an Error (hardware
# unjudged) rather than pretending otherwise.
ARG GPU_TARGETS="gfx1151 gfx1100"

COPY compute_smoke_rocm.cc gfx_gate.h wmma_tile.h device_fold.h /src/

# BURNIN_BUILT_TARGETS bakes the offload list into the binary so it can answer
# "what was I built for" at runtime.  That is not a convenience: archMatch
# compares the part in front of it against this string, and a binary that had
# to be TOLD its own targets could be told wrong.
RUN mkdir -p /out && cd /src && /opt/rocm/bin/hipcc \
      -std=c++17 -O3 \
      $(for t in ${GPU_TARGETS}; do printf -- '--offload-arch=%s ' "$t"; done) \
      -DBURNIN_BUILT_TARGETS="\"${GPU_TARGETS}\"" \
      -o /out/compute-smoke-rocm compute_smoke_rocm.cc

RUN ldd /out/compute-smoke-rocm | tee /out/ldd.txt \
    && grep -q libamdhip64 /out/ldd.txt \
    && ! grep -q 'not found' /out/ldd.txt

# ── final: the binary plus the MIT HIP runtime, nothing else ─────────────────
FROM docker.io/library/ubuntu:24.04@sha256:168a88cc61bdd95c8f871e3903d4e0a525e340c2b28a70dadd6d1503ecc7c391

ARG ROCM_VERSION=7.2.3
# Fingerprint of AMD's repository signing key (AMD MLSE DevOps), checked below
# against the key actually downloaded.  Changing it is a trust decision.
ARG ROCM_KEY_FPR=CA8BB4727A47B4D09B4EE8969386B48A1A693C5C
# The origin pin applies only to the ROCm package names (the closure of
# rocm-hip-runtime at the pinned ROCM_VERSION, plus the family prefixes).  A
# pin of `Package: *` at 1000 would let this repository replace ANY base-system
# package of the same name.
ARG ROCM_PIN_PACKAGES="rocm-* hip-* hsa-rocr* comgr rocminfo rocprofiler-* openmp-extras-*"
RUN apt-get update && apt-get install -y --no-install-recommends \
      ca-certificates wget gnupg \
  && wget -qO /tmp/rocm.gpg.key https://repo.radeon.com/rocm/rocm.gpg.key \
  && gpg --dearmor < /tmp/rocm.gpg.key > /usr/share/keyrings/rocm.gpg \
  && rm -f /tmp/rocm.gpg.key \
  # Refuse a key that is not the one recorded here: TLS proves only that the
  # download came from repo.radeon.com, not that the key is the one AMD signs
  # with.  Exactly one primary key, and its fingerprint must match.
  && keys="$(gpg --show-keys --with-colons /usr/share/keyrings/rocm.gpg)" \
  && [ "$(printf '%s\n' "${keys}" | grep -c '^pub:')" = 1 ] \
  && got="$(printf '%s\n' "${keys}" | awk -F: '/^fpr:/{print $10; exit}')" \
  && { [ "${got}" = "${ROCM_KEY_FPR}" ] || { \
         echo "refusing to build: repo.radeon.com key is ${got}, expected ${ROCM_KEY_FPR}" >&2; \
         exit 1; }; } \
  && echo "deb [arch=amd64 signed-by=/usr/share/keyrings/rocm.gpg] https://repo.radeon.com/rocm/apt/${ROCM_VERSION} noble main" \
      > /etc/apt/sources.list.d/rocm.list \
  # The origin pin, for the reason clockprobe-rocm's first CI build recorded:
  # Ubuntu ships its own builds of ROCm package names, and the runtime the
  # binary loads must be the one it was compiled against.
  && printf 'Package: %s\nPin: origin repo.radeon.com\nPin-Priority: 1000\n' "${ROCM_PIN_PACKAGES}" \
      > /etc/apt/preferences.d/rocm \
  && apt-get update && apt-get install -y --no-install-recommends \
      rocm-hip-runtime \
  && apt-get purge -y wget gnupg && apt-get autoremove -y \
  && rm -rf /var/lib/apt/lists/*

ENV LD_LIBRARY_PATH=/opt/rocm/lib

COPY --from=build /out/compute-smoke-rocm /usr/local/bin/compute-smoke-rocm

# The runtime stage is assembled separately from the build stage, so assert the
# binary it will execute resolves every library HERE.  Written as `if grep;
# then fail; fi` rather than `grep && { …; exit 1; } || true`, where the
# `|| true` would catch the exit and pass the step with the fault intact.
RUN if ldd /usr/local/bin/compute-smoke-rocm | grep -q 'not found'; then \
      echo "ERROR: unresolved libraries in the runtime stage:" >&2; \
      ldd /usr/local/bin/compute-smoke-rocm >&2; \
      exit 1; \
    fi

USER 65532:65532
ENTRYPOINT ["/usr/local/bin/compute-smoke-rocm"]

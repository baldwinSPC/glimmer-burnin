# Runner image for the "gemm-sweep" TestKind on AMD accelerators — selected per
# node via spec.runner.imagesByVendor ({vendor: amd}), never as a kind of its
# own.  One GEMM, one precision per execution (BURNIN_VARIANT_PRECISION), on the
# part's own matrix instructions: WMMA on RDNA3/3.5, MFMA on CDNA.  See
# gemm_sweep_rocm.cc and ../gemm-sweep.
#
# precision.h, load_envelope.h, device_fold.h and gfx_offload.h are byte-identical
# copies of other runners' files (runners/sharedsource_test.go fails if they
# drift).  They are copies because each runner is its own Docker build context.
#
# PLATFORM: linux/amd64 ONLY, deliberately — same reasoning as the other -rocm
# runners.  ci.yml excludes the arm64 matrix leg and publish-runner.yml
# publishes amd64 alone for it (#319).
#
# Licensing:
#   - our source        Apache-2.0   (gemm_sweep_rocm.cc and its headers)
#   - third-party       none linked beyond the HIP runtime.  No rocBLAS,
#                       hipBLASLt or rocWMMA: the kernels issue the compiler's
#                       own AMDGPU builtins, so the cell measures the
#                       instruction it names rather than whatever a library
#                       chose for the part.
#   - shipped runtime   MIT          (ROCm HIP runtime and its ROCm deps)
#
# Build from AMD's devel image rather than assembling ROCm from apt — the
# convention every NVIDIA runner here follows with nvcr.io/nvidia/cuda:*-devel,
# and the thing clockprobe-rocm's first two CI builds paid to learn.
ARG ROCM_IMAGE=docker.io/rocm/dev-ubuntu-24.04:7.2.3-complete
FROM ${ROCM_IMAGE} AS build

# The offload targets this image carries device code for.  HIP has no JIT
# fallback, so a part absent from this list has no code here at all, and the
# runner refuses it (Error, never Skip) before launching.  gfx_precision.h
# decides which precision cells each target runs; a target added here that the
# table does not list is refused as unknown rather than guessed at.
#
#   gfx1151  Strix Halo / Ryzen AI Max   bf16 (WMMA), fp64
#   gfx1100  RDNA3 dGPU (7900 class)     bf16 (WMMA), fp64
#   gfx942   Instinct MI300X/MI325X      bf16, fp8, tf32 (MFMA), fp64
#
# gfx90a (MI200) and gfx950 (MI350/MI355) have rows in the table and kernels
# guarded for them, but are not built by default, matching every other -rocm
# runner on this ROCm line.
ARG GPU_TARGETS="gfx1151 gfx1100 gfx942"

RUN set -eu; \
    hipcc=/opt/rocm/bin/hipcc; \
    if [ ! -x "$hipcc" ]; then \
      echo "ERROR: $hipcc is missing; this base image is not the ROCm devel image it claims to be." >&2; \
      exit 1; \
    fi; \
    "$hipcc" --version | grep -qi 'rocm\|AMD clang' || { \
      echo "ERROR: $hipcc does not identify as a ROCm/AMD compiler." >&2; \
      exit 1; \
    }

COPY gemm_sweep_rocm.cc precision.h gfx_precision.h tile_layout.h load_envelope.h device_fold.h gfx_offload.h amd_health.h amd_ras.h /src/
RUN mkdir -p /out && cd /src && /opt/rocm/bin/hipcc \
      -std=c++17 -O3 \
      $(for t in ${GPU_TARGETS}; do printf -- '--offload-arch=%s ' "$t"; done) \
      -DBURNIN_BUILT_TARGETS="\"${GPU_TARGETS}\"" \
      -o /out/gemm-sweep-rocm gemm_sweep_rocm.cc

# ── the matrix instructions are really in there ─────────────────────────────
#
# Every matrix kernel's body is guarded per target (an MFMA builtin does not
# compile for gfx11, nor WMMA for gfx9), so a guard that stopped matching — a
# renamed target macro, a typo — would compile that body OUT and ship a binary
# whose cell errors on every node.  The runtime `ran` flag catches that as an
# Error; this step refuses to build it at all.  It recompiles the same source
# with the same flags, keeps the device assembly, and asserts each target's
# assembly carries the instruction its cells claim.  Nothing here is shipped.
RUN set -eu; mkdir -p /tmp/asm && cd /tmp/asm && /opt/rocm/bin/hipcc \
      -std=c++17 -O3 \
      $(for t in ${GPU_TARGETS}; do printf -- '--offload-arch=%s ' "$t"; done) \
      -DBURNIN_BUILT_TARGETS="\"${GPU_TARGETS}\"" \
      --save-temps -I /src -c -o /tmp/asm/gemm_sweep_rocm.o /src/gemm_sweep_rocm.cc; \
    for t in ${GPU_TARGETS}; do \
      asm="$(ls /tmp/asm/*"${t}"*.s 2>/dev/null | head -n1)"; \
      if [ -z "${asm}" ]; then echo "no device assembly for ${t}:" >&2; ls /tmp/asm >&2; exit 1; fi; \
      case "${t}" in \
        gfx11*) wants='v_wmma_f32_16x16x16_bf16' ;; \
        gfx940|gfx941|gfx942) wants='v_mfma_f32_16x16x16_?bf16 v_mfma_f32_16x16x32_fp8_fp8 v_mfma_f32_16x16x8_?xf32' ;; \
        gfx950) wants='v_mfma_f32_16x16x16_?bf16 v_mfma_f32_16x16x32_fp8_fp8' ;; \
        gfx90a) wants='v_mfma_f32_16x16x16_?bf16' ;; \
        *) wants='' ;; \
      esac; \
      for w in ${wants}; do \
        if ! grep -Eq "${w}" "${asm}"; then \
          echo "refusing to build: ${t}'s device code has no ${w}, so its cell would never run" >&2; exit 1; \
        fi; \
        echo "${t}: ${w} present"; \
      done; \
    done; \
    rm -rf /tmp/asm

RUN ldd /out/gemm-sweep-rocm | tee /out/ldd.txt \
    && grep -q libamdhip64 /out/ldd.txt \
    && ! grep -q 'not found' /out/ldd.txt

# ── final: the binary plus the MIT HIP runtime, nothing else ─────────────────
FROM docker.io/library/ubuntu:24.04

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
  # The origin pin: Ubuntu ships its own builds of ROCm package names, and the
  # runtime the binary loads must be the one it was compiled against.  See
  # clockprobe-rocm's README for the build this rule was learned from.
  && printf 'Package: %s\nPin: origin repo.radeon.com\nPin-Priority: 1000\n' "${ROCM_PIN_PACKAGES}" \
      > /etc/apt/preferences.d/rocm \
  && apt-get update && apt-get install -y --no-install-recommends \
      rocm-hip-runtime \
  && apt-get purge -y wget gnupg && apt-get autoremove -y \
  && rm -rf /var/lib/apt/lists/*

ENV LD_LIBRARY_PATH=/opt/rocm/lib

COPY --from=build /out/gemm-sweep-rocm /usr/local/bin/gemm-sweep-rocm

# Written as `if grep; then fail; fi` rather than `grep && { …; exit 1; } || true`,
# where the `|| true` would catch the exit and pass the step with the fault intact.
RUN if ldd /usr/local/bin/gemm-sweep-rocm | grep -q 'not found'; then \
      echo "ERROR: unresolved libraries in the runtime stage:" >&2; \
      ldd /usr/local/bin/gemm-sweep-rocm >&2; \
      exit 1; \
    fi

USER 65532:65532
ENTRYPOINT ["/usr/local/bin/gemm-sweep-rocm"]

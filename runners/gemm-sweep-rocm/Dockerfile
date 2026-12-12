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
ARG ROCM_IMAGE=docker.io/rocm/dev-ubuntu-24.04:7.14.0-full@sha256:439edaa8f0c4be4a3728e528f87b8a2ea1f051f34cf10b27caa4bd94f562eda7
FROM ${ROCM_IMAGE} AS build

# The offload targets this image carries device code for: the shared
# rocm_targets list unless GPU_TARGETS overrides it.  HIP has no JIT fallback,
# so a part absent from the list has no code here at all, and the runner
# refuses it (Error, never Skip) before launching.  gfx_precision.h decides
# which precision cells each target runs; a target added to the list that the
# table does not list is refused as unknown rather than guessed at.
#
#   gfx1151  Strix Halo / Ryzen AI Max   bf16 (WMMA), fp64
#   gfx1100  RDNA3 dGPU (7900 class)     bf16 (WMMA), fp64
#   gfx90a   Instinct MI210/MI250X       bf16 (MFMA), fp64
#   gfx942   Instinct MI300X/MI325X      bf16, fp8, tf32 (MFMA), fp64
#   gfx950   Instinct MI350X/MI355X      bf16, fp8 (MFMA), fp64
ARG GPU_TARGETS=""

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

COPY gemm_sweep_rocm.cc gfx_precision.h rocm_targets check_offload.sh /src/
COPY --from=common precision.h tile_layout.h load_envelope.h device_fold.h gfx_offload.h amd_health.h amd_ras.h /src/
# The offload list is rocm_targets unless GPU_TARGETS overrides it, and the
# binary is then asked what code it actually carries: check_offload.sh fails the
# build when any listed target is missing from the code objects.
RUN set -eu; \
    mkdir -p /out; cd /src; \
    targets="${GPU_TARGETS:-$(grep -v '^[[:space:]]*#' rocm_targets | xargs)}"; \
    [ -n "$targets" ] || { echo "ERROR: no offload targets selected." >&2; exit 1; }; \
    /opt/rocm/bin/hipcc \
      -std=c++17 -O3 \
      $(for t in ${targets}; do printf -- '--offload-arch=%s ' "$t"; done) \
      -DBURNIN_BUILT_TARGETS="\"${targets}\"" \
      -o /out/gemm-sweep-rocm gemm_sweep_rocm.cc; \
    sh check_offload.sh /out/gemm-sweep-rocm ${targets}; \
    printf '%s\n' "${targets}" > /out/targets.txt

# ── the matrix instructions are really in there ─────────────────────────────
#
# Every matrix kernel's body is guarded per target (an MFMA builtin does not
# compile for gfx11, nor WMMA for gfx9), so a guard that stopped matching — a
# renamed target macro, a typo — would compile that body OUT and ship a binary
# whose cell errors on every node.  The runtime `ran` flag catches that as an
# Error; this step refuses to build it at all.  It recompiles the same source
# with the same flags, keeps the device assembly, and asserts each target's
# assembly carries the instruction its cells claim.  Nothing here is shipped.
RUN set -eu; targets="$(cat /out/targets.txt)"; \
    mkdir -p /tmp/asm && cd /tmp/asm && /opt/rocm/bin/hipcc \
      -std=c++17 -O3 \
      $(for t in ${targets}; do printf -- '--offload-arch=%s ' "$t"; done) \
      -DBURNIN_BUILT_TARGETS="\"${targets}\"" \
      --save-temps -I /src -c -o /tmp/asm/gemm_sweep_rocm.o /src/gemm_sweep_rocm.cc; \
    for t in ${targets}; do \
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

RUN LD_LIBRARY_PATH=/opt/rocm/lib ldd /out/gemm-sweep-rocm | tee /out/ldd.txt \
    && grep -q libamdhip64 /out/ldd.txt \
    && ! grep -q 'not found' /out/ldd.txt

# ── collect the ROCm runtime, because APT CANNOT SUPPLY IT ───────────────────
# AMD's apt repository tops out at 7.2.4, so a 7.14 binary cannot be paired with
# an apt runtime. The libraries come from the devel image that compiled the
# binary (the closure ldd resolves under /opt/rocm plus the HIP companions that
# are only dlopen'd), exactly as nccl-rocm does. The runtime stage asserts that
# nothing is left unresolved.
RUN set -eu; \
    mkdir -p /rocm-runtime; \
    LD_LIBRARY_PATH=/opt/rocm/lib ldd /out/gemm-sweep-rocm | awk '{print $3}' | \
      grep -E '^/opt/rocm' | while read -r lib; do \
      cp -L "$lib" /rocm-runtime/; \
    done; \
    for extra in libhsakmt.so.1 libamd_comgr.so.3 librocprofiler-register.so.0 \
                 libhsa-runtime64.so.1; do \
      if [ -f "/opt/rocm/lib/$extra" ]; then cp -L "/opt/rocm/lib/$extra" /rocm-runtime/; fi; \
    done; \
    n=$(find /rocm-runtime -name '*.so*' | wc -l); \
    echo "collected $n ROCm libraries"; \
    if [ "$n" -lt 2 ]; then \
      echo "ERROR: collected $n ROCm libraries, which cannot be right." >&2; \
      exit 1; \
    fi

# ── final: the binary plus the MIT HIP runtime, nothing else ─────────────────
FROM docker.io/library/ubuntu:24.04

# libnuma is a HIP dependency that comes from the DISTRO rather than from ROCm.
# No ROCm apt repository is configured: see the collection step above.
RUN apt-get update && apt-get install -y --no-install-recommends \
      libnuma1 ca-certificates \
  && rm -rf /var/lib/apt/lists/*

COPY --from=build /rocm-runtime/ /opt/rocm/lib/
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

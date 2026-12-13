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
#                                    wmma_tile.h, tile_layout.h)
#   - third-party       none.  The matrix instructions come from the compiler's
#                       own gfx11 WMMA and CDNA MFMA builtins, not from a
#                       library — see wmma_tile.h for why rocWMMA could not be
#                       used.
#   - shipped runtime   MIT          (ROCm HIP runtime and its ROCm deps)
#
# Build from AMD's devel image rather than assembling ROCm from apt.  That is
# the convention every NVIDIA runner here follows with nvcr.io/nvidia/cuda:*-devel,
# and clockprobe-rocm's first two CI builds are the record of what the other
# way costs: Ubuntu's universe hipcc shadowed AMD's, and the hand-picked
# package set could not link device code.  See that runner's README.
ARG ROCM_IMAGE=docker.io/rocm/dev-ubuntu-24.04:7.14.0-full@sha256:439edaa8f0c4be4a3728e528f87b8a2ea1f051f34cf10b27caa4bd94f562eda7
FROM ${ROCM_IMAGE} AS build

# The offload targets this image carries device code for.
#
# There is NO JIT FALLBACK in HIP, so this list is exactly the set of parts this
# image can measure — a target absent from it has no code here at all, which the
# runner reports as an Error (hardware unjudged), never a Skip and never a Fail.
#
#   gfx1151  Strix Halo / Ryzen AI Max — WMMA, wave32 — the hardware this
#            runner was written for
#   gfx1100  RDNA3 dGPU (7900 class)   — WMMA, wave32
#   gfx90a   Instinct MI200            — MFMA, wave64
#   gfx942   Instinct MI300X/MI325X    — MFMA, wave64
#   gfx950   Instinct MI350X/MI355X    — MFMA, wave64
#
# The kernel for each part is chosen at run time from the part's own arch
# (gfx_gate.h's matrixPathFor): the gfx11 WMMA builtins on RDNA3+, and the CDNA
# MFMA builtins (lane layout in tile_layout.h, shared with gemm-sweep-rocm) on
# gfx90a and later. rocWMMA would have covered both from one source but refuses
# gfx1151 (see wmma_tile.h), so both paths are written against the compiler's
# builtins. With both paths in the source, this image builds the whole shared
# rocm_targets list like every other -rocm runner; GPU_TARGETS overrides it.
ARG GPU_TARGETS=""

COPY compute_smoke_rocm.cc gfx_gate.h wmma_tile.h /src/
COPY --from=common rocm_targets check_offload.sh /src/
COPY --from=common tile_layout.h device_fold.h amd_health.h amd_ras.h /src/

# BURNIN_BUILT_TARGETS bakes the offload list into the binary so it can answer
# "what was I built for" at runtime.  That is not a convenience: archMatch
# compares the part in front of it against this string, and a binary that had
# to be TOLD its own targets could be told wrong.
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
      -o /out/compute-smoke-rocm compute_smoke_rocm.cc; \
    sh check_offload.sh /out/compute-smoke-rocm ${targets}; \
    printf '%s\n' "${targets}" > /out/targets.txt

# ── the matrix instructions are really in there ─────────────────────────────
#
# Each kernel's body is guarded per target (an MFMA builtin does not compile for
# gfx11, nor a WMMA builtin for gfx9), so a guard that stopped matching — a
# renamed target macro, a typo — would compile that body OUT and ship a binary
# whose tile is never written.  This step recompiles the same source with the
# same flags, keeps the device assembly, and refuses to build unless each
# target's assembly carries the instruction its kernels claim.  Nothing here is
# shipped.
RUN set -eu; targets="$(cat /out/targets.txt)"; \
    mkdir -p /tmp/asm && cd /tmp/asm && /opt/rocm/bin/hipcc \
      -std=c++17 -O3 \
      $(for t in ${targets}; do printf -- '--offload-arch=%s ' "$t"; done) \
      -DBURNIN_BUILT_TARGETS="\"${targets}\"" \
      --save-temps -I /src -c -o /tmp/asm/compute_smoke_rocm.o /src/compute_smoke_rocm.cc; \
    for t in ${targets}; do \
      asm="$(ls /tmp/asm/*"${t}"*.s 2>/dev/null | head -n1)"; \
      if [ -z "${asm}" ]; then echo "no device assembly for ${t}:" >&2; ls /tmp/asm >&2; exit 1; fi; \
      case "${t}" in \
        gfx11*) wants='v_wmma_f32_16x16x16_bf16 v_wmma_f32_16x16x16_f16' ;; \
        gfx90a|gfx940|gfx941|gfx942|gfx950) wants='v_mfma_f32_16x16x16_?bf16 v_mfma_f32_16x16x16_?f16' ;; \
        *) wants='' ;; \
      esac; \
      for w in ${wants}; do \
        if ! grep -Eq "${w}" "${asm}"; then \
          echo "refusing to build: ${t}'s device code has no ${w}, so its kernel would never run" >&2; exit 1; \
        fi; \
        echo "${t}: ${w} present"; \
      done; \
    done; \
    rm -rf /tmp/asm

RUN LD_LIBRARY_PATH=/opt/rocm/lib ldd /out/compute-smoke-rocm | tee /out/ldd.txt \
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
    LD_LIBRARY_PATH=/opt/rocm/lib ldd /out/compute-smoke-rocm | awk '{print $3}' | \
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
FROM docker.io/library/ubuntu:24.04@sha256:168a88cc61bdd95c8f871e3903d4e0a525e340c2b28a70dadd6d1503ecc7c391

# libnuma is a HIP dependency that comes from the DISTRO rather than from ROCm.
# No ROCm apt repository is configured: see the collection step above.
RUN apt-get update && apt-get install -y --no-install-recommends \
      libnuma1 ca-certificates \
  && rm -rf /var/lib/apt/lists/*

COPY --from=build /rocm-runtime/ /opt/rocm/lib/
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

# Runner image for the "compute-smoke" TestKind on NVIDIA DATACENTER Blackwell:
# a fast, arch-correct kernel that proves the accelerator's tensor cores actually
# compute.  This variant targets SM100/SM103 (B200 and GB200 at CC 10.0, B300 and
# GB300 at CC 10.3) and exercises NVFP4 by the tcgen05.mma + TMEM path.  It is
# the SM10x sibling of runners/compute-smoke (SM120/SM121: GB10, RTX PRO 6000),
# issue #10 — same TestKind, same output contract, a different CUTLASS kernel.
#
# The image is built for linux/amd64 AND linux/arm64: x86 HGX B200/B300 hosts and
# Grace GB200/GB300 hosts both exist.  Those are HOST architectures and say
# nothing about which GPU the image can measure; see the CUDA_ARCH block below,
# which is where that decision is made.
#
# Licensing note — this is why the build is multi-stage.  The CUDA toolchain is
# used at BUILD time only; none of its layers are shipped.  The final image
# contains our Apache-2.0 binary on a distroless base and NO NVIDIA-licensed
# redistributable libraries.  libcuda.so.1 is injected at runtime from the host
# driver by the NVIDIA Container Toolkit, so it is never baked in.
#   - our source        Apache-2.0
#   - NVIDIA CUTLASS    BSD-3-Clause, header-only (compiled in, not redistributed)

# CUDA 13.0.1's nvcc emits sm_100f and sm_103 (its GPU feature list names sm_100,
# sm_100f, sm_100a, sm_103, sm_103f and sm_103a).  Both bases are named by digest,
# the same digests compute-smoke and gemm-sweep-sm10x build on.
ARG CUDA_IMAGE=nvcr.io/nvidia/cuda:13.0.1-devel-ubuntu24.04@sha256:7d2f6a8c2071d911524f95061a0db363e24d27aa51ec831fcccf9e76eb72bc92
FROM ${CUDA_IMAGE} AS build

# BuildKit supplies this; it must still be declared to be visible in the stage.
# The nvcc stage runs EMULATED on the platform it is not native to, which is why
# amd64 (native on GitHub's hosted runners) is the cheap half of this matrix and
# arm64 is the 14-minute QEMU half.
ARG TARGETARCH

# v4.5.0 is the floor: its changelog is the first to report block-scaled MMA
# working on Spark (SM121).  Earlier releases mis-handle this exact card.
ARG CUTLASS_REF=v4.6.1
# A tag is not an identity: it can be moved.  A published runner image is what a
# node's readiness gate executes and its tag is immutable, so a moved upstream
# tag would change what that image computes with no audit trail — and CUTLASS is
# the kernel itself here, not a peripheral dependency.  Bumping CUTLASS_REF means
# bumping CUTLASS_SHA with it; resolve the new value with
# `git ls-remote https://github.com/NVIDIA/cutlass.git 'refs/tags/<ref>' 'refs/tags/<ref>^{}'`,
# taking the PEELED `^{}` value where the tag is annotated — that is the commit
# a shallow clone leaves at HEAD, and therefore what the assertion compares
# against. CUTLASS's tags happen to be lightweight, so the unpeeled form gives
# the right answer here by luck; it is the wrong command to learn, and the
# build below diagnoses the mistake if you make it.
ARG CUTLASS_SHA=e05f953a5b3d38adc240df2ff928e0421c2abba3

# ── CPU architecture and GPU architecture are ORTHOGONAL ─────────────────────
#
# TARGETARCH is the HOST the container runs on (linux/amd64 vs linux/arm64).
# CUDA_ARCH is the GPU gencode.  Unlike compute-smoke, the GPU target does NOT
# vary with the host: B200/B300 sit in x86 HGX boards and GB200/GB300 in Grace
# racks, and all of them are CC 10.x, so one value serves both platforms.
#
# The default is sm_100f, the FAMILY-specific target.  It is a cubin, not PTX,
# and covers CC 10.0 AND every later 10.x minor — B200/GB200 (10.0) and
# B300/GB300 (10.3) from one binary — which is why it is not sm_100a: an "a"
# target covers EXACTLY its own capability, and an sm_100a cubin LOADS on a CC
# 10.3 part (same family) and then fails inside the kernel, the wrong-image
# trap arch_match.h was written for.  Pinning an "a" target is still possible
# (--build-arg CUDA_ARCH=sm_103a for a B300-only image) and the runtime gate
# then refuses the other member before launching rather than letting it assert.
#
# A family or "a" target emits device code for the SM10x family ONLY — no
# compute_80-style PTX fallback — which is the whole proof this runner offers: a
# pass means the real block-scaled tcgen05 instruction path executed rather than
# something JIT-compiled or emulated.  Do not "fix" a build by adding PTX here.
#
# WHAT THIS RUNNER CANNOT DO: it carries ONLY the CUTLASS `arch::Sm100` kernel.
#
#   GB10, RTX PRO 6000  (CC 12.x)   exit 3, Error, UNJUDGED.  They DO have NVFP4,
#                                   by the SM12x path; use the compute-smoke
#                                   image.  Never a Skip: the test applies.
#   H100, A100, L40S …              exit 2, Skip.  No block-scaled FP4 at all.
#
# --build-arg CUDA_ARCH=sm_121a would compile THIS Sm100 kernel and emit it for a
# part that cannot run it; the build refuses anything that is not an sm_10X
# target for exactly that reason.  That matters because publish-runner.yml's
# cuda_arch choice list is shared by every runner and offers sm_121a/sm_120a.
#
# Empty means "this image's default" (sm_100f): publish-runner.yml passes an
# empty CUDA_ARCH for its `default` choice, and an ARG default would be
# overridden by that empty string rather than applied.  Resolved in the RUN
# below, where the value is validated.
ARG CUDA_ARCH=

RUN apt-get update && apt-get install -y --no-install-recommends git ca-certificates \
    && rm -rf /var/lib/apt/lists/*

RUN git clone --depth 1 -b ${CUTLASS_REF} https://github.com/NVIDIA/cutlass.git /cutlass

RUN got="$(git -C /cutlass rev-parse HEAD)"; \
    if [ "${got}" != "${CUTLASS_SHA}" ]; then \
      echo "refusing to build: ${CUTLASS_REF} is ${got}, expected ${CUTLASS_SHA}" >&2; \
      if [ "$(cd /cutlass && git cat-file -t "${CUTLASS_SHA}" 2>/dev/null)" = "tag" ]; then \
        echo "  ${CUTLASS_SHA} is the ANNOTATED TAG OBJECT, not the commit it points to." >&2; \
        echo "  Use the peeled value: $(cd /cutlass && git rev-parse "${CUTLASS_SHA}^{commit}")" >&2; \
        echo "  Resolve it with: git ls-remote <repo> 'refs/tags/<ref>^{}'" >&2; \
      fi; \
      exit 1; \
    fi; \
    echo "CUTLASS ${CUTLASS_REF} = ${got}: OK"

COPY fp4_smoke.cu /src/fp4_smoke.cu
# Host-only and CUDA-free: it decides whether this part is in scope at all and
# whether CUDA_ARCH covers it, which is why both can be unit-tested with a plain
# C++ compiler and no GPU (arch_match_test.cc, run by `make test` via
# runners/cxxtests_test.go).
COPY arch_match.h /src/arch_match.h
# Shared across every runner that iterates devices (docs/dev/multi-device.md);
# one copy, in runners/common, taken through the named build context (#693).
COPY --from=common device_fold.h /src/device_fold.h
# Memory health around the run (#952): ECC, the row remapper, the PCIe link
# (NVML, dlopened at runtime, so nothing NVIDIA is linked) and the kernel log's
# Xid lines. Shared with vram-pattern, memory-bw, clockprobe and gemm-sweep
# through runners/common.
COPY --from=common mem_health.h ecc_gate.h nvml_dynamic.h /src/
COPY --from=common kmsg/kmsg_watch.h kmsg/kernsig_table.h /src/kmsg/

# -cudart static is nvcc's default on Linux but stated explicitly so the intent
# survives a toolchain change.  -static-libstdc++/-static-libgcc are host-compiler
# flags and MUST go through -Xcompiler; passed bare, nvcc fails outright.  Linking
# them drops the libstdc++/libgcc_s ABI dependency, leaving only glibc.
#
# -DBURNIN_CUDA_ARCH bakes the arch string into the binary so it can print
# built_cuda_arch= and name itself in a wrong-image error.  nvcc gives the runner
# no other way to report what it was compiled for: __CUDA_ARCH_LIST__ records
# 1000 for sm_100a and sm_100f alike (1030 for sm_103), and only the "f" form also
# runs on a later minor, so the macro cannot answer "does this image run on the part in front of me?".
#
# CUDA_ARCH is resolved HERE, and validated: an empty value is this image's
# default, an sm_10X target (sm_100a/f, sm_103a/f) is used verbatim, and
# anything else is refused, because the kernel below exists for CC 10.x and
# nothing else.
#
# The resolved value is written to /out/cuda_arch because later steps need it and
# a shell variable does not survive the end of a RUN.  The guard steps below must
# read THAT, never ${CUDA_ARCH}, which is empty on every default build (see
# runners/pins_test.go's TestNoRunnerCompilesAgainstAnUnresolvedArch).
RUN set -eu; \
    arch="${CUDA_ARCH:-}"; \
    if [ -z "${arch}" ]; then arch=sm_100f; fi; \
    case "${arch}" in \
      sm_100a|sm_100f|sm_103a|sm_103f) ;; \
      *) echo "compute-smoke-sm10x: CUDA_ARCH=${arch} is not an SM10x target." >&2; \
         echo "  This image carries the cutlass::arch::Sm100 kernel, which exists for CC 10.x" >&2; \
         echo "  only (sm_100a/sm_100f/sm_103a/sm_103f); building it for another arch emits a" >&2; \
         echo "  kernel for a part that cannot run it. SM12x parts use the compute-smoke image." >&2; \
         exit 1 ;; \
    esac; \
    echo "compute-smoke-sm10x: TARGETARCH=${TARGETARCH} -> CUDA_ARCH=${arch}"; \
    mkdir -p /out && printf '%s' "${arch}" > /out/cuda_arch; \
    /usr/local/cuda/bin/nvcc \
      -std=c++17 -O3 -arch="${arch}" --expt-relaxed-constexpr \
      -DBURNIN_CUDA_ARCH="\"${arch}\"" \
      -cudart static -Xcompiler -static-libstdc++ -Xcompiler -static-libgcc \
      -I /cutlass/include -I /cutlass/tools/util/include \
      -o /out/fp4_smoke /src/fp4_smoke.cu

# Fail the build rather than ship an image that silently drags in an NVIDIA .so.
RUN ldd /out/fp4_smoke | tee /out/ldd.txt \
    && ! grep -qiE 'libcud(art|a)|libnv' /out/ldd.txt

# This image pins ONE family-specific target on purpose, so the check is that
# the binary carries exactly that target; the catalog parts it does not cover
# are printed, and the runtime gate turns them into an Error naming the target.
COPY --from=common assert-cuda-arch.sh /assert-cuda-arch.sh
RUN sh /assert-cuda-arch.sh /out/fp4_smoke "$(cat /out/cuda_arch)"

# ── both sides of the block-scaled-MMA guard get compiled, every build ────────
#
# fp4_smoke.cu's kernel is wrapped in
#   #if defined(CUTLASS_ARCH_MMA_SM100_SUPPORTED)
# with an #else that reports the part UNJUDGED.  Every build so far took the #if
# side, so the #else had never been compiled at all and a syntax or logic error
# in it would have surfaced only on a CUTLASS or CUDA downgrade — on a fleet
# (issue #9).  These two checks are cheap and they close it from both directions.
#
# 1. The #else compiles.  It is forced with BURNIN_FP4_ASSUME_NO_BLOCK_SCALED_MMA
#    rather than by building for an older arch, because the arch flag does not
#    reach it: in CUTLASS v4.6.1's arch/config.h CUTLASS_ARCH_MMA_SM100_SUPPORTED
#    is keyed on the CUDA toolkit version (>= 12.8) alone, so a build for any
#    other arch still takes the #if side.  Only an older toolkit leaves it
#    undefined, and installing a second stale toolchain into every build to
#    compile eight lines is the worse trade.
#
#    Everything else is identical to the release compile above, so this really is
#    the shipped source on the shipped toolchain.  The binary is a compile
#    artefact: written to /tmp, asserted, deleted, never copied into the final
#    image.  grep -a because the marker is a string literal inside an ELF.
ARG GUARD_MARK="was not compiled with SM100/SM103 block-scaled MMA support"
RUN set -eu; \
    arch="$(cat /out/cuda_arch)"; \
    /usr/local/cuda/bin/nvcc \
      -std=c++17 -O3 -arch="${arch}" --expt-relaxed-constexpr \
      -DBURNIN_CUDA_ARCH="\"${arch}\"" -DBURNIN_FP4_ASSUME_NO_BLOCK_SCALED_MMA \
      -cudart static -Xcompiler -static-libstdc++ -Xcompiler -static-libgcc \
      -I /cutlass/include -I /cutlass/tools/util/include \
      -o /tmp/fp4_smoke_no_mma /src/fp4_smoke.cu \
    && grep -aq "${GUARD_MARK}" /tmp/fp4_smoke_no_mma \
    && echo "#else branch compiled and linked: OK" \
    && rm -f /tmp/fp4_smoke_no_mma
#
# 2. The SHIPPED binary took the #if side.  This is the one with teeth: if a
#    CUTLASS bump ever stopped defining those macros for our real arch, the
#    build above would still succeed and we would publish an immutable tag that
#    reports "not compiled with block-scaled MMA support" — an Error — on every
#    node in a fleet.  The #else message can only be in the binary if the #else
#    was compiled, so its ABSENCE is the proof the kernel is really in there.
RUN set -eu; \
    arch="$(cat /out/cuda_arch)"; \
    if grep -aq "${GUARD_MARK}" /out/fp4_smoke; then \
      echo "refusing to build: ${arch} did not enable block-scaled MMA, so this image would report every node UNJUDGED" >&2; \
      exit 1; \
    fi; \
    echo "block-scaled MMA kernel compiled in for ${arch}: OK"

# 3. The SHIPPED binary carries device code for the part it is for, and for NO
#    other family.  Checking the marker above proves the #if side compiled; this
#    proves nvcc then emitted an SM10x cubin rather than, say, PTX alone, and
#    that no stray SM12x/SM9x cubin rode along (the "no fallback" claim in the
#    CUDA_ARCH block above is only a claim until something reads the ELF).
#    cuobjdump ships in the devel image this stage already uses.
RUN set -eu; \
    arch="$(cat /out/cuda_arch)"; \
    /usr/local/cuda/bin/cuobjdump --list-elf /out/fp4_smoke | tee /out/elf.txt; \
    grep -q 'sm_10[03]' /out/elf.txt \
      || { echo "refusing to build: no sm_100/sm_103 cubin in the binary built for ${arch}" >&2; exit 1; }; \
    if grep -qE 'sm_(8|9|11|12)[0-9]' /out/elf.txt; then \
      echo "refusing to build: a non-SM10x cubin is present; this runner's pass must mean the tcgen05 path ran" >&2; exit 1; \
    fi; \
    echo "device code is SM10x only: OK"

# ── final: no NVIDIA layers ───────────────────────────────────────────────────
# cc-debian13 carries a glibc at least as new as the ubuntu24.04 build stage.
# An older base (cc-debian12, glibc 2.36) fails at runtime with GLIBC_2.38 errors.
# A scratch/musl base will not work: the binary dlopen()s the driver and needs glibc.
FROM gcr.io/distroless/cc-debian13@sha256:d3060f1f46d2e4b2e11b5dfc1244df4402ec9f3e3cc2ecca5eae6bd1ee76890a

# The NVIDIA-provided CUDA images set these; leaving that base means we must set
# them ourselves.  Without "compute", the toolkit does not mount libcuda.so.1 and
# the binary cannot see the GPU at all.
ENV NVIDIA_VISIBLE_DEVICES=all \
    NVIDIA_DRIVER_CAPABILITIES=compute,utility

COPY --from=build /out/fp4_smoke /usr/local/bin/fp4_smoke
USER 65532:65532
ENTRYPOINT ["/usr/local/bin/fp4_smoke"]

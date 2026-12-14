# Runner image for the "gemm-sweep" TestKind on NVIDIA DATACENTRE Blackwell:
# B200 / GB200 (compute capability 10.0) and B300 / GB300 (10.3).  Issue #651.
#
# It builds gemm_sweep.cu — byte-identical to runners/gemm-sweep's, a test holds
# the two together — with BURNIN_GEMM_KERNEL_FAMILY=10, which compiles the fp4
# and fp8 cells as CUTLASS arch::Sm100 kernels (tcgen05.mma, accumulating in
# TMEM).  That is a different instruction path from the arch::Sm120 kernels the
# gemm-sweep image carries for GB10 and RTX PRO 6000, not a different gencode of
# them: building runners/gemm-sweep with an sm_100 CUDA_ARCH would compile the
# Sm120 kernels for a part that cannot run them, which is why its Dockerfile
# refuses that and this image exists.  bf16, tf32 and fp64 are CUTLASS 2.x Sm80
# kernels whose instructions exist on both families; the same code runs here.
#
# NOT YET RUN ON SILICON.  The image build is the only thing that has compiled
# this.  It is published unpinned (no entry in pkg/runnerimages/images.go) until
# every cell has passed on a CC 10.0 and a CC 10.3 part; a pin is a hardware-
# verification claim.
#
# The image is built for linux/amd64 (x86 HGX B200 / B300) AND linux/arm64
# (Grace GB200 / GB300).  Those are HOST architectures; the GPU target is the
# same on both, see the CUDA_ARCH block below.
#
# Licensing is gemm-sweep's: multi-stage, the CUDA toolchain at BUILD time only,
# our Apache-2.0 binary on a distroless base with NO NVIDIA-licensed
# redistributable libraries (libcuda.so.1 is injected at runtime by the NVIDIA
# Container Toolkit), and CUTLASS (BSD-3-Clause, header-only) compiled in and
# asserted from the LICENSE.txt of the exact commit fetched.

ARG CUDA_IMAGE=nvcr.io/nvidia/cuda:13.0.1-devel-ubuntu24.04@sha256:7d2f6a8c2071d911524f95061a0db363e24d27aa51ec831fcccf9e76eb72bc92
FROM ${CUDA_IMAGE} AS build

# BuildKit supplies this; it must still be declared to be visible in the stage.
# The nvcc stage runs EMULATED on the platform it is not native to, which is why
# amd64 (native on GitHub's hosted runners) is the cheap half of this matrix and
# arm64 is the slow QEMU half.
ARG TARGETARCH

# The same pin as gemm-sweep and compute-smoke-sm10x, deliberately: the images
# answer related questions about the same silicon, and measuring them with two
# different CUTLASS versions would make a divergence between their verdicts a
# toolchain artifact rather than a finding.
ARG CUTLASS_REF=v4.6.1
# A tag is not an identity: it can be moved.  A published runner image is what a
# node's readiness gate executes and its tag is immutable, so a moved upstream
# tag would change what that image computes with no audit trail.  Bumping
# CUTLASS_REF means bumping CUTLASS_SHA with it; resolve the new value with
#   git ls-remote https://github.com/NVIDIA/cutlass.git \
#       'refs/tags/<ref>' 'refs/tags/<ref>^{}'
# and take the PEELED (^{}) value if one is listed — an annotated tag has two
# SHAs, and a shallow clone leaves the COMMIT at HEAD, which is what the check
# below compares against.  Recording the unpeeled tag-object SHA fails every
# build (see issue #238).
ARG CUTLASS_SHA=e05f953a5b3d38adc240df2ff928e0421c2abba3

# ── CPU architecture and GPU architecture are ORTHOGONAL ─────────────────────
#
# TARGETARCH is the HOST the container runs on; CUDA_ARCH is the GPU gencode.
# Unlike gemm-sweep, the GPU target does NOT vary with the host here: x86 HGX
# and Grace GB-series trays carry the same two capabilities, so both platforms
# default to sm_100f.
#
# sm_100f is the family-specific target: a real cubin for CC 10.0 AND every
# later 10.x minor (B300 / GB300 are 10.3), with no PTX fallback to an
# unrelated family, so a pass still proves the tcgen05 path ran.  It is the
# default rather than sm_100a because an "a" target covers exactly its own
# capability: an sm_100a cubin LOADS on a CC 10.3 part and fails inside the
# kernel, the same trap gemm-sweep documents for sm_120a on a GB10.
# precision.h's archCovers refuses that pairing BEFORE launching.
#
# CUDA_ARCH accepts sm_100a, sm_100f, sm_103a and sm_103f, and refuses anything
# else: the fp4/fp8 kernels in this build exist for CC 10.x only.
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

# The licence is asserted from the exact commit fetched, not from a comment that
# cannot notice the dependency moving.  If CUTLASS ever stops being BSD-3-Clause
# this build fails rather than quietly compiling in something this project may
# not publish.  The strings are the FILE'S OWN, measured rather than assumed:
# CUTLASS's LICENSE.txt carries no "BSD 3-Clause License" heading — it
# identifies itself by its SPDX tag — and a first version of this step grepped
# for the heading and refused every build.  (CUTLASS's python/CuTeDSL
# subdirectory is under the NVIDIA EULA and is not touched by this build; the
# headers compiled in are BSD-3-Clause.)
RUN set -e; \
    test -f /cutlass/LICENSE.txt; \
    grep -q "SPDX-License-Identifier: BSD-3-Clause" /cutlass/LICENSE.txt; \
    grep -q "Redistribution and use in source and binary forms" /cutlass/LICENSE.txt; \
    echo "CUTLASS ${CUTLASS_REF} is BSD-3-Clause: OK"

COPY gemm_sweep.cu /src/gemm_sweep.cu
# Host-only and CUDA-free: every decision that can produce a wrong verdict —
# which precision was asked for, whether this part supports it, whether this
# image covers this part — lives here so it can be unit-tested with a plain C++
# compiler and no GPU (precision_test.cc, run by `make test` via
# runners/cxxtests_test.go).
COPY --from=common precision.h /src/precision.h
# Shared across every runner that iterates devices (docs/dev/multi-device.md);
# one copy, in runners/common, taken through the named build context (#693).
COPY --from=common device_fold.h /src/device_fold.h
COPY --from=common load_envelope.h nvml_dynamic.h mem_health.h ecc_gate.h /src/
COPY --from=common kmsg/kmsg_watch.h kmsg/kernsig_table.h /src/kmsg/

# -cudart static is nvcc's default on Linux but stated explicitly so the intent
# survives a toolchain change.  -static-libstdc++/-static-libgcc are host-compiler
# flags and MUST go through -Xcompiler; passed bare, nvcc fails outright.
#
# -DBURNIN_CUDA_ARCH bakes the arch string into the binary so it can print
# built_cuda_arch= and refuse a part it was not built for BEFORE launching;
# nvcc gives the runner no other way to know (__CUDA_ARCH_LIST__ records 1000
# for both sm_100a and sm_100f, and only the "f" form also runs on 10.3).
#
# -DBURNIN_GEMM_KERNEL_FAMILY=10 is what makes this image's fp4/fp8 cells the
# Sm100 kernels, and is the ONLY thing that differs from gemm-sweep's compile.
#
# CUDA_ARCH is resolved and validated HERE.  The resolved value is written to
# /out/cuda_arch because the guard steps below need it and a shell variable does
# not survive the end of a RUN (runners/pins_test.go's
# TestNoRunnerCompilesAgainstAnUnresolvedArch).
RUN set -eu; \
    arch="${CUDA_ARCH:-}"; \
    if [ -z "${arch}" ]; then arch=sm_100f; fi; \
    case "${arch}" in \
      sm_100a|sm_100f|sm_103a|sm_103f) ;; \
      *) echo "gemm-sweep-sm10x: CUDA_ARCH=${arch} is not an SM10x target." >&2; \
         echo "  This image compiles the cutlass::arch::Sm100 fp4/fp8 kernels, which exist for" >&2; \
         echo "  CC 10.x only (sm_100a/sm_100f/sm_103a/sm_103f). SM12x parts use the gemm-sweep image." >&2; \
         exit 1 ;; \
    esac; \
    echo "gemm-sweep-sm10x: TARGETARCH=${TARGETARCH} -> CUDA_ARCH=${arch}"; \
    mkdir -p /out && printf '%s' "${arch}" > /out/cuda_arch; \
    /usr/local/cuda/bin/nvcc \
      -std=c++17 -O3 -arch="${arch}" --expt-relaxed-constexpr \
      -DBURNIN_CUDA_ARCH="\"${arch}\"" -DBURNIN_GEMM_KERNEL_FAMILY=10 \
      -cudart static -Xcompiler -static-libstdc++ -Xcompiler -static-libgcc \
      -I /cutlass/include -I /cutlass/tools/util/include \
      -o /out/gemm_sweep /src/gemm_sweep.cu

# Fail the build rather than ship an image that silently drags in an NVIDIA .so.
RUN ldd /out/gemm_sweep | tee /out/ldd.txt \
    && ! grep -qiE 'libcud(art|a)|libnv' /out/ldd.txt

# This image pins ONE family-specific target on purpose, so the check is that the
# binary carries exactly that target; the catalog parts it does not cover are
# printed, and the runtime gate turns them into an Error naming the target.
COPY --from=common assert-cuda-arch.sh /assert-cuda-arch.sh
RUN sh /assert-cuda-arch.sh /out/gemm_sweep "$(cat /out/cuda_arch)"

# ── both sides of the SM100-MMA guard get compiled, every build ───────────────
#
# gemm_sweep.cu's fp4 and fp8 cells sit behind, for BURNIN_GEMM_KERNEL_FAMILY=10,
#   #if defined(CUTLASS_ARCH_MMA_SM100_SUPPORTED)
# with an #else that reports the part UNJUDGED.  Every build takes the #if side
# (on CUTLASS v4.6.1 the macro is keyed on the CUDA toolkit version alone; see
# compute-smoke-sm10x), so without these steps the #else would never be
# compiled at all.  Same guard, same reasoning, as gemm-sweep's and
# compute-smoke-sm10x's.
#
# 1. The #else compiles, forced with BURNIN_GEMM_ASSUME_NO_SM100_MMA.  The
#    binary is a compile artefact: written to /tmp, asserted, deleted, never
#    copied into the final image.  grep -a because the marker is a string
#    literal inside an ELF.
ARG GUARD_MARK="was not compiled with SM100/SM103 tensor-core MMA support"
RUN set -eu; \
    arch="$(cat /out/cuda_arch)"; \
    /usr/local/cuda/bin/nvcc \
      -std=c++17 -O3 -arch="${arch}" --expt-relaxed-constexpr \
      -DBURNIN_CUDA_ARCH="\"${arch}\"" -DBURNIN_GEMM_KERNEL_FAMILY=10 -DBURNIN_GEMM_ASSUME_NO_SM100_MMA \
      -cudart static -Xcompiler -static-libstdc++ -Xcompiler -static-libgcc \
      -I /cutlass/include -I /cutlass/tools/util/include \
      -o /tmp/gemm_sweep_no_mma /src/gemm_sweep.cu \
    && grep -aq "${GUARD_MARK}" /tmp/gemm_sweep_no_mma \
    && echo "#else branch compiled and linked: OK" \
    && rm -f /tmp/gemm_sweep_no_mma
#
# 2. The SHIPPED binary took the #if side: the #else message can only be in the
#    binary if the #else was compiled, so its ABSENCE is the proof the real
#    Sm100 kernels are in there.
RUN set -eu; \
    arch="$(cat /out/cuda_arch)"; \
    if grep -aq "${GUARD_MARK}" /out/gemm_sweep; then \
      echo "refusing to build: ${arch} did not enable SM100 MMA, so this image would report every fp4/fp8 cell UNJUDGED" >&2; \
      exit 1; \
    fi; \
    echo "SM100/SM103 MMA kernels compiled in for ${arch}: OK"
#
# 3. The shipped binary carries device code for SM10x and for NO other family,
#    so a pass means the SM10x path ran (cuobjdump ships in the devel image).
RUN set -eu; \
    arch="$(cat /out/cuda_arch)"; \
    /usr/local/cuda/bin/cuobjdump --list-elf /out/gemm_sweep | tee /out/elf.txt; \
    grep -q 'sm_10[03]' /out/elf.txt \
      || { echo "refusing to build: no sm_100/sm_103 cubin in the binary built for ${arch}" >&2; exit 1; }; \
    if grep -qE 'sm_(8|9|11|12)[0-9]' /out/elf.txt; then \
      echo "refusing to build: a non-SM10x cubin is present" >&2; exit 1; \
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

COPY --from=build /out/gemm_sweep /usr/local/bin/gemm_sweep
USER 65532:65532
ENTRYPOINT ["/usr/local/bin/gemm_sweep"]

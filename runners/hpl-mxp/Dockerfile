# Runner image for the "hpl-mxp" TestKind on NVIDIA accelerators (#684): an
# in-house HPL-MxP class solve (hpl_mxp.cu) — FP32 panels, an FP16/BF16
# tensor-core trailing update, FP64 iterative refinement, HPL's residual check
# — over every accelerator of every target node, repeated for the duration
# budget.  The AMD image is runners/hpl-mxp-rocm.
#
# UNVERIFIED: this image has been BUILT, never run on hardware, and has no
# published tag and no default pin.  README.md lists what the first hardware
# session must establish.
#
# Licensing — why there is no cuBLAS here, and why the build is multi-stage.
# Every HPL-MxP implementation for NVIDIA parts computes through cuBLAS and
# cuSOLVER, which are NVIDIA redistributables a runner image may not ship, so
# the solver is this project's own, over CUTLASS.  The CUDA toolchain is used
# at BUILD time only; the final stage carries none of its layers, the runtime
# is linked statically, libcuda.so.1 is injected from the host driver by the
# NVIDIA Container Toolkit, and NVML is dlopen()ed.  The ldd guard below
# refuses the build if the solver links any NVIDIA library, cuBLAS and
# cuSOLVER named explicitly.
#   - our solver and wrapper   Apache-2.0
#   - Go standard library      BSD-3-Clause (linked into the wrapper)
#   - NVIDIA CUTLASS           BSD-3-Clause, header-only (compiled in, not
#                              redistributed; asserted below from the LICENSE.txt
#                              of the exact commit fetched)
#   - Open MPI, PMIx, PRRTE    BSD-3-Clause with the Open MPI patent disclaimer
#                              paragraph (SPDX BSD-3-Clause-Open-MPI), and Open
#                              MPI carries MPICH-derived code under the MPICH
#                              notice — the same build and the same licence
#                              decision as runners/hpl-mxp-rocm (see NOTICE).
#                              Built WITHOUT CUDA or UCX: the solver hands MPI
#                              host buffers only.
#   - hwloc, libevent          BSD-3-Clause (built into Open MPI)
#   - glibc, libstdc++         Ubuntu's, unmodified
#
# PLATFORM: linux/amd64 and linux/arm64 (GH200, GB200 and GB10 are Grace
# hosts).  The device code does not depend on the host: CUDA_GENCODE below is
# one list for both.

ARG CUDA_IMAGE=nvcr.io/nvidia/cuda:13.0.1-devel-ubuntu24.04
ARG UBUNTU_IMAGE=docker.io/library/ubuntu:24.04
ARG GO_IMAGE=golang:1.26-bookworm

# The same CUTLASS pin as gemm-sweep and compute-smoke, deliberately: a
# divergence between their verdicts should be a finding, not a toolchain
# artifact.  Bumping CUTLASS_REF means bumping CUTLASS_SHA with it, resolved
# with git ls-remote and PEELED for an annotated tag (see gemm-sweep).
ARG CUTLASS_REF=v4.6.1
ARG CUTLASS_SHA=e05f953a5b3d38adc240df2ff928e0421c2abba3

# ── the device code this image claims ────────────────────────────────────────
#
# Real cubins for every family an NVIDIA fleet runs, plus compute_120 PTX for
# whatever comes after.  The claim this kind makes — a mixed-precision solve
# on every accelerator produced the right answer under sustained load — does
# not depend on which SASS executed, so this is the soak family's choice of a
# LIST rather than compute-smoke's single "a" target:
#   sm_80   A100, A30, A40, L40S and the other CC 8.x parts (by minor-version
#           binary compatibility)
#   sm_90   H100, H200, GH200
#   sm_100  B200, B300, GB200, GB300 (CC 10.x)
#   sm_120  RTX PRO 6000 Blackwell and the other CC 12.0 parts, and GB10
#           (CC 12.1 runs CC 12.0 cubins)
# The tensor-core GEMM is CUTLASS's Sm80 mma.sync path, which every one of
# those executes.  The probe holds each device to this list (cuda_arch_gate.h,
# from built_targets.h written below) and then asks the loader, before
# anything launches, whether it can run this binary, and refuses (exit 3) if
# not.  assert-cuda-arch.sh proves at build time that the list covers the
# catalog.
ARG CUDA_GENCODE="-gencode=arch=compute_80,code=sm_80 -gencode=arch=compute_90,code=sm_90 -gencode=arch=compute_100,code=sm_100 -gencode=arch=compute_120,code=sm_120 -gencode=arch=compute_120,code=compute_120"

# ── Open MPI: the launcher and the host-buffer transport ─────────────────────
#
# The same Open MPI v5.0.7 the AMD image builds, configured for ob1 over
# shared memory and TCP only.
FROM ${UBUNTU_IMAGE} AS mpi-build

ARG OMPI_REPO=https://github.com/open-mpi/ompi.git
ARG OMPI_REF=v5.0.7
# Open MPI's tags are ANNOTATED; this is the peeled commit
# (git ls-remote <repo> 'refs/tags/v5.0.7^{}').  PMIx and PRRTE arrive as
# submodules, pinned by this superproject commit.
ARG OMPI_SHA=29341e55efaabf7a6968444b4bb6f1f1fb40d664

RUN apt-get update && apt-get install -y --no-install-recommends \
      autoconf automake libtool flex make g++ git perl python3 pkg-config \
      ca-certificates zlib1g-dev \
    && rm -rf /var/lib/apt/lists/*

RUN git clone --depth 1 --recursive --shallow-submodules -b "${OMPI_REF}" "${OMPI_REPO}" /src/ompi
RUN got="$(git -C /src/ompi rev-parse HEAD)"; \
    if [ "${got}" != "${OMPI_SHA}" ]; then \
      echo "refusing to build: Open MPI ${OMPI_REF} is ${got}, expected ${OMPI_SHA}" >&2; \
      if [ "$(cd /src/ompi && git cat-file -t "${OMPI_SHA}" 2>/dev/null)" = "tag" ]; then \
        echo "  ${OMPI_SHA} is the ANNOTATED TAG OBJECT, not the commit it points to." >&2; \
        echo "  Use the peeled value: $(cd /src/ompi && git rev-parse "${OMPI_SHA}^{commit}")" >&2; \
        echo "  Resolve it with: git ls-remote <repo> 'refs/tags/<ref>^{}'" >&2; \
      fi; \
      exit 1; \
    fi
# The licence this project checked: BSD three-clause wording AND the Open MPI
# patent paragraph (see NOTICE).
RUN grep -q "Redistribution and use in source and binary forms" /src/ompi/LICENSE \
    && grep -q "provide no reassurances that the source code" /src/ompi/LICENSE \
    && grep -q "Redistribution and use in source and binary forms" /src/ompi/3rd-party/openpmix/LICENSE \
    && grep -q "Redistribution and use in source and binary forms" /src/ompi/3rd-party/prrte/LICENSE

# --without-cuda and --without-ucx are the point: an MPI with no accelerator
# support links no NVIDIA library, and the solver never hands it a device
# pointer.  hwloc, libevent, PMIx and PRRTE are forced INTERNAL so whatever
# the build stage happens to have installed cannot become a runtime
# dependency the final image lacks.
RUN cd /src/ompi && ./autogen.pl \
    && mkdir build && cd build \
    && ../configure --prefix=/opt/ompi --without-cuda --without-rocm --without-ucx --without-ofi \
         --without-verbs --without-psm2 \
         --with-hwloc=internal --with-libevent=internal --with-pmix=internal --with-prrte=internal \
         --disable-man-pages \
    && make -j"$(nproc)" && make install
# The components the launch uses must really be there: ob1 with the shared-
# memory and TCP transports, and PRRTE's ssh launcher (which the launch relay
# stands in for).  Each check names itself and dumps what the tool did report.
RUN set -e; export LD_LIBRARY_PATH=/opt/ompi/lib; \
    test -x /opt/ompi/bin/mpirun; test -x /opt/ompi/bin/prted; \
    /opt/ompi/bin/ompi_info --parsable > /tmp/ompi_info.txt 2>&1 || { cat /tmp/ompi_info.txt; exit 1; }; \
    /opt/ompi/bin/prte_info > /tmp/prte_info.txt 2>&1 || { cat /tmp/prte_info.txt; exit 1; }; \
    for want in 'mca:pml:ob1' 'mca:btl:sm' 'mca:btl:tcp' 'mca:btl:self'; do \
      grep -q "$want" /tmp/ompi_info.txt || { echo "ompi_info lacks $want"; grep -E '^mca:(pml|btl):' /tmp/ompi_info.txt | cut -d: -f1-3 | sort -u; exit 1; }; \
    done; \
    if grep -qE '^mca:accelerator:(cuda|rocm)' /tmp/ompi_info.txt; then echo "Open MPI was built with an accelerator component" >&2; exit 1; fi; \
    grep -qE 'MCA plm: ssh' /tmp/prte_info.txt || { echo "prte_info lacks MCA plm: ssh"; grep -iE 'MCA' /tmp/prte_info.txt | head -40; exit 1; }; \
    rm -f /tmp/ompi_info.txt /tmp/prte_info.txt

RUN mkdir -p /opt/ompi/licenses \
    && cp /src/ompi/LICENSE /opt/ompi/licenses/openmpi-LICENSE \
    && cp /src/ompi/3rd-party/openpmix/LICENSE /opt/ompi/licenses/openpmix-LICENSE \
    && cp /src/ompi/3rd-party/prrte/LICENSE /opt/ompi/licenses/prrte-LICENSE

# ── the solver ───────────────────────────────────────────────────────────────
FROM ${CUDA_IMAGE} AS solver-build
ARG CUTLASS_REF
ARG CUTLASS_SHA
ARG CUDA_GENCODE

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

# The licence is asserted from the exact commit fetched (the strings are the
# file's own; see gemm-sweep for why there is no "BSD 3-Clause" heading to
# grep for).  CUTLASS's python/CuTeDSL is under the NVIDIA EULA and is not
# touched; the headers compiled in are BSD-3-Clause.
RUN set -e; \
    test -f /cutlass/LICENSE.txt; \
    grep -q "SPDX-License-Identifier: BSD-3-Clause" /cutlass/LICENSE.txt; \
    grep -q "Redistribution and use in source and binary forms" /cutlass/LICENSE.txt; \
    echo "CUTLASS ${CUTLASS_REF} is BSD-3-Clause: OK"

COPY --from=mpi-build /opt/ompi/ /opt/ompi/
# hplmxp_core.h is the CUDA-free maths (unit-tested by cxxtest/ under `make
# test`) and hplmxp_watch.h the CUDA-free NVML half of `watch` (driven against a
# stand-in libnvidia-ml by runners/hplmxpwatch_test.go); device_fold.h and
# nvml_dynamic.h are shared with the other NVIDIA runners through
# runners/common.
COPY hpl_mxp.cu hplmxp_core.h hplmxp_watch.h /src/
COPY --from=common device_fold.h nvml_dynamic.h /src/

# The gencode this binary is built with, recorded for its probe's own check
# (cuda_arch_gate.h): the list is read back out of the same string nvcc gets.
COPY --from=common cuda_arch_gate.h /src/cuda_arch_gate.h
RUN printf '#define BURNIN_BUILT_TARGETS "%s"\n' "$(printf '%s' "${CUDA_GENCODE}" \
      | grep -oE 'code=(sm|compute)_[0-9]+[a-z]?' | sed 's/^code=//' | tr '\n' ' ' | sed 's/ $//')" \
      > /src/built_targets.h && cat /src/built_targets.h

# -cudart static is nvcc's default on Linux, stated so the intent survives a
# toolchain change.  -static-libstdc++/-static-libgcc must go through
# -Xcompiler; passed bare, nvcc fails outright.  libmpi is found through the
# rpath at run time.
RUN set -eu; mkdir -p /out; \
    /usr/local/cuda/bin/nvcc -std=c++17 -O3 ${CUDA_GENCODE} --expt-relaxed-constexpr \
      -cudart static -Xcompiler -static-libstdc++ -Xcompiler -static-libgcc \
      -I /src -I /cutlass/include -I /opt/ompi/include \
      -o /out/hpl-mxp-solver /src/hpl_mxp.cu \
      -L /opt/ompi/lib -lmpi -Xlinker -rpath=/opt/ompi/lib

# Fail the build rather than ship an image that drags in an NVIDIA library.
# cuBLAS and cuSOLVER are named because they are what every other HPL-MxP
# links, and the reason this solver exists.
RUN set -eu; \
    LD_LIBRARY_PATH=/opt/ompi/lib ldd /out/hpl-mxp-solver | tee /out/ldd.txt; \
    ! grep -qiE 'libcud(art|a)|libnv|libcublas|libcusolver|libcusparse|libcurand|libnccl' /out/ldd.txt; \
    grep -q libmpi /out/ldd.txt; \
    ! grep -q 'not found' /out/ldd.txt; \
    for lib in /opt/ompi/lib/*.so*; do \
      if ldd "$lib" | grep -qiE 'libcud(art|a)|libnv|libcublas|libcusolver'; then echo "refusing: $lib links an NVIDIA library" >&2; exit 1; fi; \
    done

# The image must carry device code for every part in the catalog; the target
# list lives in assert-cuda-arch.sh, shared byte for byte by every CUDA runner.
COPY --from=common assert-cuda-arch.sh /assert-cuda-arch.sh
RUN sh /assert-cuda-arch.sh /out/hpl-mxp-solver

# Every cubin the image claims is really in the binary, and the PTX fallback
# too: a gencode flag that silently dropped one would ship an image that
# refuses a whole fleet at its probe.
RUN set -eu; \
    /usr/local/cuda/bin/cuobjdump --list-elf /out/hpl-mxp-solver > /tmp/elf.txt; \
    /usr/local/cuda/bin/cuobjdump --list-ptx /out/hpl-mxp-solver > /tmp/ptx.txt; \
    for sm in sm_80 sm_90 sm_100 sm_120; do \
      grep -q "\.${sm}\." /tmp/elf.txt || { echo "ERROR: no ${sm} cubin in the solver" >&2; cat /tmp/elf.txt >&2; exit 1; }; \
      echo "  solver carries ${sm}: OK"; \
    done; \
    grep -q "sm_120" /tmp/ptx.txt || { echo "ERROR: no compute_120 PTX in the solver" >&2; cat /tmp/ptx.txt >&2; exit 1; }; \
    echo "  solver carries compute_120 PTX: OK"; \
    rm -f /tmp/elf.txt /tmp/ptx.txt

# ── the wrapper ──────────────────────────────────────────────────────────────
FROM --platform=$BUILDPLATFORM ${GO_IMAGE} AS wrapper-build
ARG TARGETOS
ARG TARGETARCH
ARG CUTLASS_REF
ARG CUDA_GENCODE

# Standard library only, made a build-time fact by GOPROXY=off.
ENV CGO_ENABLED=0 GOPROXY=off GOFLAGS=-mod=mod
WORKDIR /src
COPY *.go ./
# The test files import pkg/contract and pkg/runner, outside this build
# context; they are stripped here and run by CI from the repository root.
RUN rm -f ./*_test.go && go mod init glimmer-burnin-hpl-mxp
RUN mkdir -p /out && GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build -trimpath \
      -ldflags="-s -w -X main.cutlassVersion=${CUTLASS_REF} -X 'main.builtGencode=${CUDA_GENCODE}'" \
      -o /out/hpl-mxp .

# ── final: the binaries and Open MPI; no NVIDIA layers ───────────────────────
FROM ${UBUNTU_IMAGE}

# The NVIDIA-provided CUDA images set these; leaving that base means setting
# them here.  Without "compute" the toolkit does not mount libcuda.so.1, and
# without "utility" it does not mount libnvidia-ml.so.1, which the watcher
# reads power and temperature through.  On a host whose legacy runtime injects
# from these variables (issue #52) they are what gives the pod a driver at all.
ENV NVIDIA_VISIBLE_DEVICES=all \
    NVIDIA_DRIVER_CAPABILITIES=compute,utility

COPY --from=mpi-build /opt/ompi/ /opt/ompi/
COPY --from=solver-build /out/hpl-mxp-solver /opt/hpl-mxp/bin/hpl-mxp-solver
COPY --from=wrapper-build /out/hpl-mxp /usr/local/bin/hpl-mxp
# mpirun starts the launch relay by this name wherever it would have run ssh
# (control.go); it is the same binary.
RUN ln -s /usr/local/bin/hpl-mxp /usr/local/bin/burnin-mpi-agent

# bash is the remote shell the launch relay runs prted under, and SHELL says
# so to PRRTE, which otherwise probes for one (plm_ssh_assume_same_shell).
ENV PATH=/opt/ompi/bin:/usr/local/bin:/usr/bin:/bin \
    LD_LIBRARY_PATH=/opt/ompi/lib \
    SHELL=/bin/bash \
    HOME=/tmp

RUN for bin in /opt/hpl-mxp/bin/hpl-mxp-solver /opt/ompi/bin/prted /opt/ompi/bin/mpirun; do \
      if ldd "$bin" | grep -q 'not found'; then \
        echo "ERROR: $bin has unresolved libraries in the runtime stage:" >&2; ldd "$bin" >&2; exit 1; \
      fi; \
    done; \
    found="$(find / -xdev \( -name 'libcuda*.so*' -o -name 'libnv*.so*' -o -name 'libcudart*' -o -name 'libcublas*' -o -name 'libcusolver*' \) 2>/dev/null || true)"; \
    if [ -n "${found}" ]; then echo "refusing to ship an NVIDIA library:" >&2; echo "${found}" >&2; exit 1; fi

USER 65532:65532
ENTRYPOINT ["/usr/local/bin/hpl-mxp"]

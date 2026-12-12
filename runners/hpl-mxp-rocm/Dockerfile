# Runner image for the "hpl-mxp" TestKind on AMD accelerators (#684) — selected
# per node via spec.runner.imagesByVendor ({vendor: amd}) or named explicitly
# in spec.runner.image; there is no NVIDIA image for this kind (README.md says
# why).  It runs rocHPL-MxP, a mixed-precision dense solve with an FP64
# residual check, over every accelerator of every target node, repeated for
# the duration budget.
#
# UNVERIFIED: this image has been BUILT, never run on hardware, and has no
# published tag and no default pin.  README.md lists what the first hardware
# session must establish.
#
# PLATFORM: linux/amd64 ONLY, as every -rocm runner here: AMD publishes the
# ROCm toolchain for amd64, and every AMD Instinct host is amd64.  ci.yml and
# publish-runner.yml both exclude the arm64 leg.
#
# Licensing of everything in the final image (verified against each upstream's
# own LICENSE at the pinned commit; the build re-asserts the ones it fetches):
#   - our wrapper (*.go)       Apache-2.0
#   - Go standard library      BSD-3-Clause (linked into the wrapper)
#   - rocHPL-MxP               BSD-2-Clause (RIKEN 2021, AMD modifications
#                              2022-2023).  NOT netlib HPL / rocHPL, which carry
#                              HPL's 4-clause BSD advertising clause.
#   - UCX                      BSD-3-Clause
#   - Open MPI, PMIx, PRRTE    BSD-3-Clause with the Open MPI patent
#                              disclaimer paragraph (SPDX BSD-3-Clause-Open-MPI),
#                              and Open MPI carries MPICH-derived code under the
#                              MPICH notice.  NEITHER EXACT SPDX ID IS ON
#                              hack/licenses-allowed.txt — see NOTICE.  Both are
#                              permissive with no reciprocal obligation; listing
#                              them is a policy decision this image does not make
#                              on its own, and it must be made before a publish.
#   - hwloc, libevent          BSD-3-Clause (built into Open MPI)
#   - rocBLAS                  MIT; rocSOLVER BSD-2-Clause; HIP runtime MIT
#                              (from AMD's apt repository, unmodified)
#   - glibc, libstdc++         Ubuntu's, dynamically linked and unmodified

ARG ROCM_IMAGE=docker.io/rocm/dev-ubuntu-24.04:7.2.3-complete
ARG GO_IMAGE=golang:1.26-bookworm
ARG ROCM_VERSION=7.2.3

# The upstream versions are global so the wrapper stage can stamp them.
#
# rocHPL-MxP publishes NO TAGS, so the ref is its branch and the pin is the
# commit: the build checks out exactly ROCHPLMXP_SHA from a full clone of
# ROCHPLMXP_REF and refuses if that commit is not reachable from it.
ARG ROCHPLMXP_REPO=https://github.com/ROCm/rocHPL-MxP.git
ARG ROCHPLMXP_REF=main
ARG ROCHPLMXP_SHA=a22a9870941366c29a980fe73eadfa8b46fe86ea

# The offload targets this image claims.  rocHPL-MxP's CMakeLists hard-codes
# its own CDNA list (gfx900 through gfx950); these are its Instinct members
# that thermal-soak-rocm/thermal_ceiling.h has a row for (the Vega-era
# gfx900/gfx906, and gfx908 until the table carries MI100's limits, are compiled
# but not claimed: runners/thermalceiling_test.go), and the build asserts each
# is really in the binary.  RDNA and the Strix Halo APU are NOT here:
# upstream does not build for them, and it is untested whether its kernels
# assume a 64-wide wavefront.  The wrapper refuses (exit 3) on any part not
# listed.
ARG GPU_TARGETS="gfx90a gfx942 gfx950"

# ── UCX + Open MPI: the transport and launcher, built with ROCm support ──────
#
# The same stack rocHPL-MxP's own install.sh builds (UCX v1.18.0, Open MPI
# v5.0.7), because the benchmark passes DEVICE pointers to MPI — including to
# MPI_Allreduce — and only a ROCm-aware MPI accepts those.
FROM ${ROCM_IMAGE} AS mpi-build

ARG UCX_REPO=https://github.com/openucx/ucx.git
ARG UCX_REF=v1.18.0
# UCX's release tags are lightweight: the tag IS the commit.
ARG UCX_SHA=693d02837894b9c346c9f91b105e4aff6f259c09
ARG OMPI_REPO=https://github.com/open-mpi/ompi.git
ARG OMPI_REF=v5.0.7
# Open MPI's tags are ANNOTATED; this is the peeled commit
# (git ls-remote <repo> 'refs/tags/v5.0.7^{}').  PMIx and PRRTE arrive as
# submodules, pinned by this superproject commit.
ARG OMPI_SHA=29341e55efaabf7a6968444b4bb6f1f1fb40d664

RUN apt-get update && apt-get install -y --no-install-recommends \
      autoconf automake libtool flex make g++ git perl python3 pkg-config \
      ca-certificates libnuma-dev zlib1g-dev \
    && rm -rf /var/lib/apt/lists/*

RUN git clone --depth 1 -b "${UCX_REF}" "${UCX_REPO}" /src/ucx
RUN got="$(git -C /src/ucx rev-parse HEAD)"; \
    if [ "${got}" != "${UCX_SHA}" ]; then \
      echo "refusing to build: UCX ${UCX_REF} is ${got}, expected ${UCX_SHA}" >&2; \
      if [ "$(cd /src/ucx && git cat-file -t "${UCX_SHA}" 2>/dev/null)" = "tag" ]; then \
        echo "  ${UCX_SHA} is the ANNOTATED TAG OBJECT, not the commit it points to." >&2; \
        echo "  Use the peeled value: $(cd /src/ucx && git rev-parse "${UCX_SHA}^{commit}")" >&2; \
        echo "  Resolve it with: git ls-remote <repo> 'refs/tags/<ref>^{}'" >&2; \
      fi; \
      exit 1; \
    fi
RUN grep -q "Redistribution and use in source and binary forms" /src/ucx/LICENSE \
    && grep -q "Neither the name of the copyright holder" /src/ucx/LICENSE

# configure-release, NOT upstream's configure-opt: the latter enables UCX's
# non-portable optimisations, which tune for the CI machine's CPU and can
# SIGILL on a node with a different one.
RUN cd /src/ucx && ./autogen.sh \
    && mkdir build && cd build \
    && ../contrib/configure-release --prefix=/opt/ompi --with-rocm=/opt/rocm \
         --without-knem --without-cuda --without-java --without-go \
    && make -j"$(nproc)" && make install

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
# patent paragraph, whose presence is what makes this BSD-3-Clause-Open-MPI
# rather than plain BSD-3-Clause (see NOTICE).
RUN grep -q "Redistribution and use in source and binary forms" /src/ompi/LICENSE \
    && grep -q "provide no reassurances that the source code" /src/ompi/LICENSE \
    && grep -q "Redistribution and use in source and binary forms" /src/ompi/3rd-party/openpmix/LICENSE \
    && grep -q "Redistribution and use in source and binary forms" /src/ompi/3rd-party/prrte/LICENSE

# --with-rocm builds Open MPI's ROCm accelerator component, so a reduction on a
# device buffer is done right rather than by dereferencing device memory on
# the host.  hwloc, libevent, PMIx and PRRTE are forced INTERNAL so whatever
# the devel image happens to have installed cannot become a runtime
# dependency the final image lacks.  Man pages are disabled because a git
# checkout carries none prebuilt (upstream's install.sh does the same).
RUN cd /src/ompi && ./autogen.pl \
    && mkdir build && cd build \
    && ../configure --prefix=/opt/ompi --with-ucx=/opt/ompi --with-rocm=/opt/rocm \
         --with-hwloc=internal --with-libevent=internal --with-pmix=internal --with-prrte=internal \
         --without-verbs --disable-man-pages --enable-mca-no-build=btl-uct \
         --enable-mca-static=accelerator-rocm \
    && make -j"$(nproc)" && make install
# The ROCm accelerator component is linked STATIC: as a DSO that failed to
# load (a missing HIP library) Open MPI silently falls back to the null
# accelerator and the device-buffer collectives go wrong at run time.  Each
# check names itself and dumps what the tool did report, so a CI failure
# says which component is missing.
RUN set -e; export LD_LIBRARY_PATH=/opt/ompi/lib:/opt/rocm/lib; \
    test -x /opt/ompi/bin/mpirun; test -x /opt/ompi/bin/prted; \
    /opt/ompi/bin/ompi_info --parsable > /tmp/ompi_info.txt 2>&1 || { cat /tmp/ompi_info.txt; exit 1; }; \
    /opt/ompi/bin/prte_info > /tmp/prte_info.txt 2>&1 || { cat /tmp/prte_info.txt; exit 1; }; \
    for want in 'mca:pml:ucx' 'mca:accelerator:rocm'; do \
      grep -q "$want" /tmp/ompi_info.txt || { echo "ompi_info lacks $want"; grep -E '^mca:(pml|accelerator):' /tmp/ompi_info.txt | cut -d: -f1-3 | sort -u; exit 1; }; \
    done; \
    grep -qE 'MCA plm: ssh' /tmp/prte_info.txt || { echo "prte_info lacks MCA plm: ssh"; grep -iE 'MCA' /tmp/prte_info.txt | head -40; exit 1; }; \
    rm -f /tmp/ompi_info.txt /tmp/prte_info.txt

RUN mkdir -p /opt/ompi/licenses \
    && cp /src/ucx/LICENSE /opt/ompi/licenses/ucx-LICENSE \
    && cp /src/ompi/LICENSE /opt/ompi/licenses/openmpi-LICENSE \
    && cp /src/ompi/3rd-party/openpmix/LICENSE /opt/ompi/licenses/openpmix-LICENSE \
    && cp /src/ompi/3rd-party/prrte/LICENSE /opt/ompi/licenses/prrte-LICENSE

# ── rocHPL-MxP ───────────────────────────────────────────────────────────────
FROM mpi-build AS bench-build
ARG ROCHPLMXP_REPO
ARG ROCHPLMXP_REF
ARG ROCHPLMXP_SHA
ARG GPU_TARGETS

RUN apt-get update && apt-get install -y --no-install-recommends cmake \
    && rm -rf /var/lib/apt/lists/*

RUN set -eu; \
    [ -x /opt/rocm/bin/hipcc ] || { echo "ERROR: /opt/rocm/bin/hipcc missing; not a ROCm devel image." >&2; exit 1; }; \
    for h in /opt/rocm/include/rocblas/rocblas.h /opt/rocm/include/rocsolver/rocsolver.h; do \
      [ -f "$h" ] || { echo "ERROR: $h is absent from this base image." >&2; exit 1; }; \
    done

RUN git clone -b "${ROCHPLMXP_REF}" "${ROCHPLMXP_REPO}" /src/rochplmxp \
    && git -C /src/rochplmxp checkout --quiet --detach "${ROCHPLMXP_SHA}"
RUN got="$(git -C /src/rochplmxp rev-parse HEAD)"; \
    if [ "${got}" != "${ROCHPLMXP_SHA}" ]; then \
      echo "refusing to build: rocHPL-MxP is ${got}, expected ${ROCHPLMXP_SHA}" >&2; \
      if [ "$(cd /src/rochplmxp && git cat-file -t "${ROCHPLMXP_SHA}" 2>/dev/null)" = "tag" ]; then \
        echo "  ${ROCHPLMXP_SHA} is the ANNOTATED TAG OBJECT, not the commit it points to." >&2; \
        echo "  Use the peeled value: $(cd /src/rochplmxp && git rev-parse "${ROCHPLMXP_SHA}^{commit}")" >&2; \
        echo "  Resolve it with: git ls-remote <repo> 'refs/tags/<ref>^{}'" >&2; \
      fi; \
      exit 1; \
    fi; \
    git -C /src/rochplmxp merge-base --is-ancestor "${ROCHPLMXP_SHA}" "origin/${ROCHPLMXP_REF}" || { \
      echo "refusing to build: ${ROCHPLMXP_SHA} is no longer on ${ROCHPLMXP_REF}" >&2; exit 1; }

# The licence this project checked is RIKEN's two-clause BSD with AMD's
# modifications — and specifically NOT HPL's, whose advertising clause ("All
# advertising materials mentioning features or use of this software must
# display ...") is not on the allow-list.  The second grep is the one with
# teeth: a future upstream that pulled HPL source in would fail it.
RUN grep -q "Copyright (c) 2021, RIKEN" /src/rochplmxp/LICENSE \
    && grep -q "Redistribution and use in source and binary forms" /src/rochplmxp/LICENSE \
    && ! grep -qi "advertising materials" /src/rochplmxp/LICENSE

# Release flags include -march=native for HOST code, which would tune the
# binary to whichever CI machine built it and SIGILL on a node with a
# different CPU.  Replace it with the x86-64-v2 baseline every Instinct host
# meets, and assert the replacement happened rather than trusting sed.
RUN cd /src/rochplmxp \
    && [ "$(grep -c -- '-march=native' CMakeLists.txt)" -ge 1 ] \
    && sed -i 's/-march=native/-march=x86-64-v2/g' CMakeLists.txt \
    && ! grep -q -- '-march=native' CMakeLists.txt

# ROCmCMakeBuildTools must come from ROCm itself, never from the network.
# Upstream's Dependencies.cmake looks it up QUIET and then tests ROCM_FOUND,
# which the renamed ROCmCMakeBuildTools package does not set, so it downloads
# rocm-cmake's unpinned master branch even when the package is installed.
# The patch makes the local lookup REQUIRED and tests the variable that the
# lookup actually sets.  The download branch then cannot run, and the check
# after configure still refuses an extern/ directory.  rocm-cmake is
# installed from AMD's apt repository, already configured in the devel image,
# only if the image lacks it.
# The same file reads rocSOLVER's path from IMPORTED_LOCATION_RELEASE.  AMD's
# package does not set that, so it printed
# "rocsolver_LIBRARIES-NOTFOUND".  LOCATION resolves whichever imported
# configuration the package provides.  Linking goes through roc::rocsolver
# either way, and the ldd check below asserts librocsolver.
RUN set -eu; \
    cfg="$(find /opt/rocm/ -name ROCmCMakeBuildToolsConfig.cmake 2>/dev/null | head -1)"; \
    if [ -z "$cfg" ]; then \
      apt-get update && apt-get install -y --no-install-recommends rocm-cmake && rm -rf /var/lib/apt/lists/*; \
      cfg="$(find /opt/rocm/ -name ROCmCMakeBuildToolsConfig.cmake 2>/dev/null | head -1)"; \
    fi; \
    [ -n "$cfg" ] || { echo "ERROR: no ROCmCMakeBuildToolsConfig.cmake under /opt/rocm" >&2; exit 1; }; \
    echo "ROCmCMakeBuildTools: $cfg"; \
    f=/src/rochplmxp/cmake/Dependencies.cmake; \
    grep -q 'find_package(ROCmCMakeBuildTools QUIET CONFIG PATHS ${CMAKE_PREFIX_PATH})' "$f"; \
    grep -q 'if(NOT ROCM_FOUND)' "$f"; \
    grep -q 'get_target_property(rocsolver_LIBRARIES roc::rocsolver IMPORTED_LOCATION_RELEASE)' "$f"; \
    sed -i \
      -e 's|find_package(ROCmCMakeBuildTools QUIET CONFIG PATHS ${CMAKE_PREFIX_PATH})|find_package(ROCmCMakeBuildTools REQUIRED CONFIG PATHS ${CMAKE_PREFIX_PATH})|' \
      -e 's|if(NOT ROCM_FOUND)|if(NOT ROCmCMakeBuildTools_FOUND)|' \
      -e 's|get_target_property(rocsolver_LIBRARIES roc::rocsolver IMPORTED_LOCATION_RELEASE)|get_target_property(rocsolver_LIBRARIES roc::rocsolver LOCATION)|' \
      "$f"; \
    grep -q 'find_package(ROCmCMakeBuildTools REQUIRED CONFIG' "$f"; \
    grep -q 'if(NOT ROCmCMakeBuildTools_FOUND)' "$f"; \
    grep -q 'roc::rocsolver LOCATION)' "$f"

RUN set -eu; cd /src/rochplmxp && mkdir build && cd build; \
    cmake .. -DCMAKE_BUILD_TYPE=Release -DCMAKE_INSTALL_PREFIX=/opt/rochplmxp \
         -DHPLMXP_MPI_DIR=/opt/ompi -DROCM_PATH=/opt/rocm \
         -DROCBLAS_PATH=/opt/rocm -DROCSOLVER_PATH=/opt/rocm \
         -DHPLMXP_PROGRESS_REPORT=OFF -DHPLMXP_VERBOSE_PRINT=OFF -DHPLMXP_DETAILED_TIMING=OFF \
      > /tmp/cmake.log 2>&1 || { cat /tmp/cmake.log; exit 1; }; \
    cat /tmp/cmake.log; \
    [ ! -d extern ] || { echo "ERROR: CMake downloaded rocm-cmake; an unpinned upstream is not acceptable." >&2; exit 1; }; \
    ! grep -qE 'roc(BLAS|SOLVER) libraries:.*NOTFOUND' /tmp/cmake.log || { echo "ERROR: CMake did not resolve rocBLAS/rocSOLVER" >&2; exit 1; }; \
    make -j"$(nproc)" && make install
RUN set -eu; \
    bin=/opt/rochplmxp/bin/rochplmxp; \
    [ -x "$bin" ] || bin="$(find /opt/rochplmxp -name rochplmxp -type f | head -1)"; \
    [ -n "$bin" ] && [ -x "$bin" ] || { echo "ERROR: rochplmxp was not installed" >&2; exit 1; }; \
    if [ "$bin" != /opt/rochplmxp/bin/rochplmxp ]; then mkdir -p /opt/rochplmxp/bin && cp "$bin" /opt/rochplmxp/bin/rochplmxp; fi; \
    for t in ${GPU_TARGETS}; do \
      if grep -aq "$t" /opt/rochplmxp/bin/rochplmxp; then echo "  rochplmxp carries code for $t: OK"; \
      else echo "ERROR: rochplmxp carries no device code for $t" >&2; exit 1; fi; \
    done; \
    LD_LIBRARY_PATH=/opt/ompi/lib:/opt/rocm/lib ldd /opt/rochplmxp/bin/rochplmxp | tee /tmp/ldd.txt; \
    grep -q librocblas /tmp/ldd.txt; grep -q librocsolver /tmp/ldd.txt; grep -q libmpi /tmp/ldd.txt; \
    ! grep -q 'not found' /tmp/ldd.txt; \
    mkdir -p /opt/rochplmxp/licenses && cp /src/rochplmxp/LICENSE /opt/rochplmxp/licenses/rochplmxp-LICENSE

# ── the wrapper ──────────────────────────────────────────────────────────────
FROM --platform=$BUILDPLATFORM ${GO_IMAGE} AS wrapper-build
ARG TARGETOS
ARG TARGETARCH
ARG ROCHPLMXP_SHA
ARG GPU_TARGETS

# Standard library only, made a build-time fact by GOPROXY=off.
ENV CGO_ENABLED=0 GOPROXY=off GOFLAGS=-mod=mod
WORKDIR /src
COPY *.go ./
# The test files import pkg/contract and pkg/runner, outside this build
# context; they are stripped here and run by CI from the repository root.
RUN rm -f ./*_test.go && go mod init glimmer-burnin-hpl-mxp-rocm
RUN mkdir -p /out && GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build -trimpath \
      -ldflags="-s -w -X main.rochplmxpVersion=${ROCHPLMXP_SHA} -X 'main.builtTargets=${GPU_TARGETS}'" \
      -o /out/hpl-mxp-rocm .

# ── final: the binaries, Open MPI, and AMD's runtime libraries ───────────────
FROM docker.io/library/ubuntu:24.04
ARG ROCM_VERSION

# Fingerprint of AMD's repository signing key (AMD MLSE DevOps), checked below
# against the key actually downloaded.  Changing it is a trust decision.
ARG ROCM_KEY_FPR=CA8BB4727A47B4D09B4EE8969386B48A1A693C5C
# The origin pin applies only to the ROCm package names (rocm-hip-runtime,
# rocBLAS and rocSOLVER at the pinned ROCM_VERSION, plus the family prefixes).
# A pin of `Package: *` at 1000 would let this repository replace ANY
# base-system package of the same name, libnuma1 and zlib1g included.
ARG ROCM_PIN_PACKAGES="rocm-* hip-* hsa-rocr* comgr rocminfo rocprofiler-* openmp-extras-* rocblas* rocsolver* hipblaslt*"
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
  # The origin pin: the runtime the binary loads must be the one it was
  # compiled against, not Ubuntu's own build of the same package names.
  && printf 'Package: %s\nPin: origin repo.radeon.com\nPin-Priority: 1000\n' "${ROCM_PIN_PACKAGES}" \
      > /etc/apt/preferences.d/rocm \
  && apt-get update && apt-get install -y --no-install-recommends \
      rocm-hip-runtime rocblas rocsolver libnuma1 zlib1g \
  && apt-get purge -y wget gnupg && apt-get autoremove -y \
  && rm -rf /var/lib/apt/lists/*

COPY --from=mpi-build /opt/ompi/ /opt/ompi/
COPY --from=bench-build /opt/rochplmxp/ /opt/rochplmxp/
COPY --from=wrapper-build /out/hpl-mxp-rocm /usr/local/bin/hpl-mxp-rocm
# mpirun starts the launch relay by this name wherever it would have run ssh
# (control.go); it is the same binary.
RUN ln -s /usr/local/bin/hpl-mxp-rocm /usr/local/bin/burnin-mpi-agent

# bash is the remote shell the launch relay runs prted under, and SHELL says
# so to PRRTE, which otherwise probes for one (plm_ssh_assume_same_shell).
ENV PATH=/opt/ompi/bin:/usr/local/bin:/usr/bin:/bin \
    LD_LIBRARY_PATH=/opt/ompi/lib:/opt/rocm/lib \
    SHELL=/bin/bash \
    HOME=/tmp

RUN if ldd /opt/rochplmxp/bin/rochplmxp | grep -q 'not found'; then \
      echo "ERROR: unresolved libraries in the runtime stage:" >&2; \
      ldd /opt/rochplmxp/bin/rochplmxp >&2; \
      exit 1; \
    fi; \
    if ldd /opt/ompi/bin/prted | grep -q 'not found'; then \
      echo "ERROR: prted has unresolved libraries in the runtime stage:" >&2; \
      ldd /opt/ompi/bin/prted >&2; \
      exit 1; \
    fi; \
    found="$(find / -xdev \( -name 'libcuda*.so*' -o -name 'libnv*.so*' -o -name 'libcudart*' -o -name 'libcublas*' \) 2>/dev/null || true)"; \
    if [ -n "${found}" ]; then echo "refusing to ship an NVIDIA library:" >&2; echo "${found}" >&2; exit 1; fi

USER 65532:65532
ENTRYPOINT ["/usr/local/bin/hpl-mxp-rocm"]

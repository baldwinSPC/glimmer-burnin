# Runner image for the "xpu-diag" TestKind — UNVERIFIED, see README.md and
# docs/dev/spike-intel-xpu-manager.md (#172). Nobody on this project has an
# Intel Data Center GPU. This Dockerfile is deliverable 4 of that spike: proof
# that CONSTRUCTION is not what stands between this kind and a real image —
# VERIFICATION on real hardware is. Do not publish a tag from this Dockerfile,
# and do not point pkg/runnerimages at it; neither happens automatically, but
# say so here too because a Dockerfile that builds is easy to mistake for one
# that has been proven correct.
#
# What this image contains and where each piece's licence comes from:
#   - our source                              Apache-2.0
#   - Intel XPU Manager (xpu-smi, DAEMONLESS)  MIT     (built from source, binary shipped)
#   - Level Zero loader (libze_loader)         MIT     (prebuilt .deb, binary shipped)
#   - Level Zero GPU driver (libze_intel_gpu,  MIT     (prebuilt .deb, binary shipped)
#     Intel compute-runtime)
#   - Intel Graphics Compiler (libigc,         MIT     (prebuilt .deb, binary shipped; the
#     libiga64)                                third-party notices for the LLVM and
#                                               Khronos code inside it ship alongside)
#   - Intel GMM library (libigdgmm)            MIT     (prebuilt .deb, binary shipped)
#   - zlib, zstd (libz, libzstd)               Zlib / BSD-3-Clause (Debian trixie, copied
#                                               unmodified: libigc links them)
#   - grpc, metee, igsc                        Apache-2.0 (built-from-source BUILD-TIME
#                                               dependencies of the xpumanager CMake
#                                               build; not known to be linked into the
#                                               DAEMONLESS xpu-smi binary specifically —
#                                               see the licence note in the final stage)
# Nothing here is NVIDIA- or AMD- licensed, and nothing here is copyleft: every
# Intel component above is MIT or Apache-2.0, and the compute-runtime release
# this image takes has no libnl dependency (the Intel apt-repository builds
# do, and libnl is LGPL-2.1 -- taking those would be a new maintainer decision,
# see README.md "Licensing"). The GPU user-mode driver IS baked in, unlike the
# NVIDIA runners' libcuda.so.1: Intel's Kubernetes GPU device plugin exposes
# only /dev/dri device nodes and injects no user-mode library, and its README
# says the user-mode driver inside the container must match the node's kernel
# driver. See README.md "Level Zero user-mode driver" for the sources.
#
# The build stage below is adapted from Intel's own OFFICIAL build recipe
# (builder/Dockerfile.builder-ubuntu22.04 and BUILDING.md in intel/xpumanager's
# v1.3.x line — the actively patched CMake/CLI architecture; see the spike
# report for why NOT the repository's default branch, which is a different,
# daemon-only rearchitecture with no bounded diagnostic invocation at all). It
# is adapted, not copied: this project needs one binary out of a build that
# normally also produces a .deb/.rpm installer and a systemd daemon, and needs
# its own final stage rather than Intel's installer packaging.

ARG GO_IMAGE=golang:1.26.12@sha256:5f240956f965ebed294243ca174e775f8357e25d3a7bce8923d69c0909b08f7f
# Pinned to the exact base Intel's own builder recipe uses, digest and all —
# deviating from a known-working recipe blind, with no hardware to notice a
# build that silently produced something subtly wrong, is not a place to
# improvise. jammy-20220801 is from 2022; bumping it is fine but should be
# done deliberately, with the build re-verified, not as a drive-by "newer is
# safer" edit.
ARG BUILDER_IMAGE=ubuntu:jammy-20220801@sha256:34fea4f31bf187bc915536831fd0afc9d214755bf700b5cdb1336c82516d154e
ARG RUNTIME_IMAGE=gcr.io/distroless/cc-debian13@sha256:d3060f1f46d2e4b2e11b5dfc1244df4402ec9f3e3cc2ecca5eae6bd1ee76890a
# Stage that assembles the Level Zero user-mode driver root. Same Debian 13
# (trixie) base as RUNTIME_IMAGE's distro, so the ldd check below resolves
# libraries against the glibc and libstdc++ the final image will really run
# with; it is also where libz and libzstd come from (distroless has neither).
# The digest is the one the other trixie-based runners here already pin.
ARG UMD_IMAGE=debian:trixie-slim@sha256:8aa5a7bf5a1955bddbe7d74fcdd0b91ab30e74362a8b73af672b0481b35b44a0

FROM ${BUILDER_IMAGE} AS xpumanager-build

# Pinned, and asserted below. A runner image is executed by a node's readiness
# gate, so the tag a gate pins must always mean the same measurement — and
# because this project's published tag is immutable, a moved upstream tag
# would change what a fleet is measured by with nothing here recording it.
# v1.3.8 is a LIGHTWEIGHT tag (git ls-remote shows no peeled ^{} value), so
# this SHA is already the commit — resolve a future bump with
# `git ls-remote https://github.com/intel/xpumanager.git 'refs/tags/<ref>' 'refs/tags/<ref>^{}'`
# and read the ^{} line if one appears.
ARG XPUMANAGER_REF=v1.3.8
ARG XPUMANAGER_SHA=a22960fe0c3479cb4237233c0863e5c4b6464b95

# Mirrors builder/Dockerfile.builder-ubuntu22.04's own dependency list at
# XPUMANAGER_REF: build tooling, plus the sources this project builds from
# source rather than trusting a prebuilt package for (grpc, metee, igsc).
ARG L0_DEV_DEB_URL=https://github.com/oneapi-src/level-zero/releases/download/v1.19.2/level-zero-devel_1.19.2+u22.04_amd64.deb
ARG L0_DEB_URL=https://github.com/oneapi-src/level-zero/releases/download/v1.19.2/level-zero_1.19.2+u22.04_amd64.deb
ARG CMAKE_INSTALLER_URL=https://cmake.org/files/v3.20/cmake-3.20.0-linux-x86_64.sh
ARG METEE_URL=https://github.com/intel/metee/archive/refs/tags/4.0.0.tar.gz
ARG IGSC_URL=https://github.com/intel/igsc/archive/refs/tags/V1.2.0.tar.gz
# SHA-256 of each file fetched above, checked with `sha256sum -c` before the
# file is installed, extracted or run (the installer is executed as root).
# Certificate checking stays ON: TLS proves who served the bytes, the checksum
# proves which bytes they were.  A mismatch fails the build; it is never a
# reason to bypass the check.  Bumping a URL means bumping its checksum, taken
# from the vendor's published value where one exists (cmake publishes
# cmake-3.20.0-SHA-256.txt) and otherwise from a download you inspected.
# GitHub generates the two source tarballs on request, so a change in GitHub's
# archive format would show up here as a mismatch rather than as a silently
# different build.
ARG CMAKE_INSTALLER_SHA256=20ab752634f0787edb9233f18d21d918e7b8a931a36a2be3bc5a76261d12de26
ARG L0_DEV_DEB_SHA256=4a2852402057e52f4919f65b643da565d34f3ff82828ccc5ef71873842e8501a
ARG L0_DEB_SHA256=e37c6116a027f7e57f30c86f2e9143b80fad21b76574fab83132639f4a2fe38e
ARG METEE_SHA256=173cd10bc8bbdd85b360c5bbdb1fd8b3df23b35ba1c23c33e061a95b5f452d87
ARG IGSC_SHA256=747e4bc012577097b5c697486d4a66732c7e4778d20f2e54ccc0b760354bd883
# grpc is `git clone`d rather than fetched as a tarball (its submodules need
# `git submodule update`), so — like XPUMANAGER below — a tag alone is not a
# pin: GRPC_REF is a lightweight tag (git ls-remote shows no peeled ^{}
# value), so GRPC_SHA is already the commit it names.
ARG GRPC_REF=v1.56.2
ARG GRPC_SHA=c0d1c393d9365664d47df41746e992ae97b651ef

ENV DEBIAN_FRONTEND=noninteractive

RUN apt-get update && apt-get install --no-install-recommends -y \
        autoconf automake build-essential ca-certificates ccache \
        dpkg-dev git gcc g++ libssl-dev libtool liblua5.2-0 libudev-dev \
        pkg-config python3 python3-dev python3-pip wget && \
    apt-get remove -y libpciaccess-dev libpciaccess0 && \
    rm -rf /var/lib/apt/lists/*

# --prefix requires the target to already exist — the installer only cd's
# into it, it does not create it. Intel's own official recipe omits --prefix
# entirely (extracting into the installer's own directory instead); this
# stays closer to that by pre-creating the directory rather than following
# the default extraction layout, which is the smaller deviation from a
# recipe with no hardware behind it to notice a subtler one going wrong.
RUN mkdir /cmake-install /cmake && cd /cmake-install && \
    wget -q "${CMAKE_INSTALLER_URL}" -O cmake.sh && \
    echo "${CMAKE_INSTALLER_SHA256}  cmake.sh" | sha256sum -c - && \
    chmod +x cmake.sh && ./cmake.sh --skip-license --prefix=/cmake && \
    rm -f cmake.sh
ENV PATH="/cmake/bin:${PATH}"

RUN mkdir /work && cd /work && \
    wget -q "${L0_DEV_DEB_URL}" -O level-zero-devel.deb && \
    wget -q "${L0_DEB_URL}" -O level-zero.deb && \
    echo "${L0_DEV_DEB_SHA256}  level-zero-devel.deb" | sha256sum -c - && \
    echo "${L0_DEB_SHA256}  level-zero.deb" | sha256sum -c - && \
    dpkg -i ./level-zero-devel.deb ./level-zero.deb && \
    rm -fr /work

# grpc is a build-time dependency of xpumanager's own CMake project (the
# daemon's telemetry export path uses it); built from source because there is
# no prebuilt package pinned to a commit the way the level-zero .deb is.
RUN git clone --depth 1 -b "${GRPC_REF}" https://github.com/grpc/grpc /grpc

RUN got="$(git -C /grpc rev-parse HEAD)"; \
    if [ "${got}" != "${GRPC_SHA}" ]; then \
      echo "refusing to build: ${GRPC_REF} is ${got}, expected ${GRPC_SHA}" >&2; \
      if [ "$(cd /grpc && git cat-file -t "${GRPC_SHA}" 2>/dev/null)" = "tag" ]; then \
        echo "  ${GRPC_SHA} is the ANNOTATED TAG OBJECT, not the commit it points to." >&2; \
        echo "  Use the peeled value: $(cd /grpc && git rev-parse "${GRPC_SHA}^{commit}")" >&2; \
      fi; \
      exit 1; \
    fi; \
    echo "grpc ${GRPC_REF} = ${got}: OK"

# The submodules are pinned by the commit above: a submodule is a gitlink
# recorded in grpc's own tree, so `git submodule update` can only check out
# the exact commits GRPC_SHA names (git verifies them by hash).  The status
# check refuses a checkout that did not land on its recorded commit (`+`) or
# was left uninitialised (`-`) or conflicted (`U`).
RUN cd /grpc && git submodule update --init --depth 1 && \
    if git submodule status | grep -q '^[-+U]'; then \
      echo "refusing to build: grpc submodules are not at the commits ${GRPC_SHA} records" >&2; \
      git submodule status >&2; exit 1; \
    fi && \
    mkdir -p cmake/build && cd cmake/build && \
    cmake -DgRPC_INSTALL=ON -DgRPC_BUILD_TESTS=OFF -DCMAKE_CXX_STANDARD=14 ../.. && \
    make -j"$(nproc)" && make install && \
    rm -rf /grpc

RUN wget -q "${METEE_URL}" -O metee.tar.gz && \
    echo "${METEE_SHA256}  metee.tar.gz" | sha256sum -c - && \
    tar -xzf metee.tar.gz && rm -f metee.tar.gz && \
    cd /metee-* && mkdir build && cd build && cmake .. && make -j"$(nproc)" && make install

RUN wget -q "${IGSC_URL}" -O igsc.tar.gz && \
    echo "${IGSC_SHA256}  igsc.tar.gz" | sha256sum -c - && \
    tar -xzf igsc.tar.gz && rm -f igsc.tar.gz && \
    cd /igsc-* && mkdir build && cd build && cmake .. && make -j"$(nproc)" && make install

RUN ln -sf "$(which python3)" /usr/bin/python && ldconfig

RUN git clone --depth 1 -b "${XPUMANAGER_REF}" https://github.com/intel/xpumanager.git /xpumanager

RUN got="$(git -C /xpumanager rev-parse HEAD)"; \
    if [ "${got}" != "${XPUMANAGER_SHA}" ]; then \
      echo "refusing to build: ${XPUMANAGER_REF} is ${got}, expected ${XPUMANAGER_SHA}" >&2; \
      if [ "$(cd /xpumanager && git cat-file -t "${XPUMANAGER_SHA}" 2>/dev/null)" = "tag" ]; then \
        echo "  ${XPUMANAGER_SHA} is the ANNOTATED TAG OBJECT, not the commit it points to." >&2; \
        echo "  Use the peeled value: $(cd /xpumanager && git rev-parse "${XPUMANAGER_SHA}^{commit}")" >&2; \
      fi; \
      exit 1; \
    fi; \
    echo "xpumanager ${XPUMANAGER_REF} = ${got}: OK"

# DAEMONLESS=ON is the CLI-only build: no systemd unit, no telemetry daemon,
# just xpu-smi. This is the artefact this runner wraps; the daemon half of
# XPU Manager is out of scope for a bounded, exec-once burn-in test the same
# way DCGM's host-engine daemon is handled differently from dcgmi.
RUN cd /xpumanager && ./build.sh -DDAEMONLESS=ON

RUN set -eu; \
    bin="$(find /xpumanager/build -maxdepth 2 -type f -name 'xpu-smi' | head -n1)"; \
    if [ -z "${bin}" ]; then \
      echo "build.sh -DDAEMONLESS=ON did not produce an xpu-smi binary under /xpumanager/build" >&2; \
      find /xpumanager/build -maxdepth 3 >&2 || true; \
      exit 1; \
    fi; \
    mkdir -p /out && install -m 0755 "${bin}" /out/xpu-smi

# ── Level Zero user-mode driver ────────────────────────────────────────────
# Intel's Kubernetes GPU device plugin hands a pod /dev/dri nodes and nothing
# else, so the GPU user-mode driver (UMD) has to be IN this image, and it has
# to match the node's kernel driver (KMD). Without libze_intel_gpu.so.1 the
# Level Zero loader finds no driver and zeInit fails. Sources are in README.md.
#
# The set below is one compute-runtime release and the exact IGC / GMM /
# loader builds ITS release notes name (intel/compute-runtime 26.44.40734.8:
# intel-graphics-compiler v2.43.9, intel-gmmlib 22.10.2, level-zero v1.34.0),
# not whatever the newest of each happens to be on build day. Bumping one means
# bumping the set and re-running the hardware step; the NEO build is the one
# that has to agree with the node's kernel driver (README.md).
FROM ${UMD_IMAGE} AS umd

ARG NEO_VERSION=26.44.40734.8
ARG NEO_L0_URL=https://github.com/intel/compute-runtime/releases/download/26.44.40734.8/libze-intel-gpu1_26.44.40734.8-0_amd64.deb
ARG GMM_URL=https://github.com/intel/compute-runtime/releases/download/26.44.40734.8/libigdgmm12_22.10.2_amd64.deb
ARG IGC_URL=https://github.com/intel/intel-graphics-compiler/releases/download/v2.43.9/intel-igc-core-2_2.43.9+23453_amd64.deb
ARG L0_LOADER_URL=https://github.com/oneapi-src/level-zero/releases/download/v1.34.0/libze1_1.34.0+u24.04_amd64.deb
ARG L0_LICENSE_URL=https://raw.githubusercontent.com/oneapi-src/level-zero/v1.34.0/LICENSE
# SHA-256 of each file fetched above, checked with `sha256sum -c` before dpkg
# touches it. The first three are the values Intel publishes (the release's
# ww44.sum for compute-runtime and gmm, the IGC release notes for IGC); the
# loader and licence values are from files inspected when pinning. A mismatch
# fails the build; it is never a reason to bypass the check.
ARG NEO_L0_SHA256=9e0a335ffeee6d38974b275d074ef2a95c48ddddbd507af810418857278e8142
ARG GMM_SHA256=053fceadb84a1d2f9a30a0d1bc9b16424b3f1a90cc49900fcd80aadcf25c8a4d
ARG IGC_SHA256=552916f771d8ec69a04e88f7c5a760f29c9cb2302dbf721ebde2144eae94817f
ARG L0_LOADER_SHA256=45210e4549cd965ad7b9f160eefe53cbcdba01af341bea7ac7ba0aedeeb613ba
ARG L0_LICENSE_SHA256=f2e82047a47ca742088331ae2bc85b97949ed1e97dfa057cdafd03e8709fc0a2

ENV DEBIAN_FRONTEND=noninteractive
RUN apt-get update && \
    apt-get install --no-install-recommends -y ca-certificates wget && \
    rm -rf /var/lib/apt/lists/*

# dpkg-deb -x unpacks without running maintainer scripts or resolving
# dependencies (the final image has no dpkg); the closure is checked by ldd
# below instead. IGC installs under /usr/local/lib, which is not on the glibc
# default search path in the final image (no ld.so.conf there), so its
# libraries move next to the others, in a directory both glibc and the Level
# Zero loader's driver discovery search.
RUN set -eu; mkdir /dl /umd; cd /dl; \
    wget -q "${NEO_L0_URL}" -O neo-l0.deb && \
    wget -q "${GMM_URL}" -O gmm.deb && \
    wget -q "${IGC_URL}" -O igc.deb && \
    wget -q "${L0_LOADER_URL}" -O loader.deb && \
    wget -q "${L0_LICENSE_URL}" -O L0-LICENSE && \
    echo "${NEO_L0_SHA256}  neo-l0.deb" | sha256sum -c - && \
    echo "${GMM_SHA256}  gmm.deb" | sha256sum -c - && \
    echo "${IGC_SHA256}  igc.deb" | sha256sum -c - && \
    echo "${L0_LOADER_SHA256}  loader.deb" | sha256sum -c - && \
    echo "${L0_LICENSE_SHA256}  L0-LICENSE" | sha256sum -c - && \
    for d in neo-l0 gmm igc loader; do dpkg-deb -x "${d}.deb" /umd; done && \
    mkdir -p /umd/usr/lib/x86_64-linux-gnu && \
    mv /umd/usr/local/lib/libigc.so.2* /umd/usr/local/lib/libiga64.so.2* /umd/usr/lib/x86_64-linux-gnu/ && \
    cp -L /usr/lib/x86_64-linux-gnu/libz.so.1 /usr/lib/x86_64-linux-gnu/libzstd.so.1 /umd/usr/lib/x86_64-linux-gnu/ && \
    mkdir -p /umd/usr/share/licenses/intel-umd && \
    cp /dl/L0-LICENSE /umd/usr/share/licenses/intel-umd/level-zero-LICENSE && \
    cp /umd/usr/local/lib/igc2/NOTICES.txt /umd/usr/share/licenses/intel-umd/intel-graphics-compiler-NOTICES.txt && \
    cp /umd/usr/share/doc/libze-intel-gpu1/copyright /umd/usr/share/licenses/intel-umd/compute-runtime-copyright && \
    cp /umd/usr/share/doc/libigdgmm12/copyright /umd/usr/share/licenses/intel-umd/gmmlib-copyright && \
    printf '%s\n' \
      "compute-runtime ${NEO_VERSION} (libze-intel-gpu1)" \
      "intel-graphics-compiler 2.43.9 (intel-igc-core-2)" \
      "intel-gmmlib 22.10.2 (libigdgmm12)" \
      "level-zero loader 1.34.0 (libze1)" \
      > /umd/usr/share/licenses/intel-umd/VERSIONS.txt && \
    rm -rf /umd/usr/local /umd/usr/share/doc /dl

# Fail the build if the driver's dependency closure does not resolve against
# this root plus the final image's glibc/libstdc++ family (Debian 13): a
# missing library or a symbol version newer than that glibc would otherwise
# only appear as a zeInit failure on a real node.
RUN set -eu; \
    for lib in libze_loader.so.1 libze_intel_gpu.so.1 libigc.so.2 libigdgmm.so.12; do \
      [ -e "/umd/usr/lib/x86_64-linux-gnu/${lib}" ] || { echo "umd root is missing ${lib}" >&2; exit 1; }; \
      out="$(LD_LIBRARY_PATH=/umd/usr/lib/x86_64-linux-gnu ldd "/umd/usr/lib/x86_64-linux-gnu/${lib}" 2>&1)"; \
      echo "== ${lib}"; echo "${out}"; \
      if echo "${out}" | grep -q 'not found'; then \
        echo "refusing to build: ${lib} has an unresolved dependency" >&2; exit 1; \
      fi; \
    done

# ── our wrapper ────────────────────────────────────────────────────────────
FROM ${GO_IMAGE} AS wrapper-build
WORKDIR /src
COPY *.go ./
# Test files exercise pure logic that needs nothing this stage lacks (unlike
# dcgm-diag's, which import this repository's pkg/contract and pkg/runner and
# so cannot even compile from a synthesised module) — but they still run from
# the repository root in CI, which is the right place for a check that
# compares this runner against the shared parser, so they are dropped here
# the same way every other Go runner in this project drops them.
RUN rm -f ./*_test.go

# No go.mod to copy: the wrapper is stdlib-only by design, which is what makes
# a synthesised module correct here and keeps this image free of any
# dependency whose licence would need separate verification.
RUN go mod init glimmer-burnin-xpu-diag

RUN CGO_ENABLED=0 go build -o /out/xpu-diag .

# ── final: minimal, no build toolchain ──────────────────────────────────────
# cc-debian13's glibc/libstdc++ cover xpu-smi's C++ runtime needs; it is the
# same base dcgm-diag and memory-bw use for the same reason.
#
# The Level Zero loader and the GPU user-mode driver ARE included (the `umd`
# stage above), because nothing injects them: see that stage's comment. What
# can never be baked in is the in-tree/DKMS kernel driver (i915 or xe), which
# belongs to the node; the user-mode driver here has to be one that speaks to
# the node's kernel driver (README.md says which).
FROM ${RUNTIME_IMAGE}

COPY --from=umd /umd/ /
COPY --from=xpumanager-build /out/xpu-smi /usr/local/bin/xpu-smi
COPY --from=wrapper-build /out/xpu-diag /usr/local/bin/xpu-diag

USER 65532:65532
ENTRYPOINT ["/usr/local/bin/xpu-diag"]

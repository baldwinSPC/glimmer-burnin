# Runner image for the "rvs-diag" TestKind: a wrapper that drives AMD's ROCm
# Validation Suite (`rvs -c <config> -j <file>`) and reports the result in the
# burn-in runner contract — key=value metrics on stdout and an exit code of
# 0 (pass) / 1 (fail) / 3 (unjudged).  There is no exit 2; see main.go.
#
# ── What this image contains ──────────────────────────────────────────────────
#
#   - our Apache-2.0 Go wrapper, statically linked
#   - RVS itself (`rvs`, librvslib, the module .so files and their conf),
#     BUILT FROM SOURCE here at a pinned commit of ROCm/ROCmValidationSuite
#   - the ROCm userland and distro libraries those binaries link, installed
#     unmodified from AMD's ROCm apt repository and the Ubuntu archive
#
# RVS is bundled by a deliberate licensing decision, recorded in CLAUDE.md
# ("Licensing rules"), NOTICE and README.md ("Licensing").  In short:
#
#   - RVS is MIT (Advanced Micro Devices).  Asserted below from LICENSE.
#   - Its mem module is rocm_memtest/cuda_memtest code under the University
#     of Illinois/NCSA licence.  Permissive; its text travels in the image.
#     Asserted below.
#   - Its babel module is NOT shipped: it is BabelStream code under
#     BabelStream's own STREAM-derived, non-OSI licence, which the maintainer
#     chose not to carry.  It is compiled (upstream has no switch) and then
#     left out of the image, and out of the module table RVS reads.  HBM
#     bandwidth is measured by memory-bw-rocm instead.
#   - Every RVS binary links libpci (pciutils, GPL-2.0-or-later).  It is NOT
#     compiled in: it is the Ubuntu archive's unmodified `libpci3` package,
#     linked dynamically, whose corresponding source the Ubuntu archive
#     carries.  The exact package version is recorded in the image.
#
# Licence texts land in /usr/share/licenses/rocm-validation-suite/.  The ROCm
# and Ubuntu packages keep their own copyright files where dpkg puts them.
#
# PLATFORM: linux/amd64 ONLY.  AMD publishes the ROCm toolchain and userland for
# amd64 alone, and every AMD accelerator host is amd64 — the same reasoning as
# the -rocm runners.  ci.yml excludes the arm64 leg.

# Every ARG a FROM expands is declared here, before the first FROM.
ARG GO_IMAGE=golang:1.26
# The ROCm line this image is built on.  RVS_REF below MUST be the same ROCm
# release: RVS is versioned with ROCm and builds against its headers.  Pinned
# by digest as well as tag, because the build stage's contents decide which
# packages the runtime stage installs.
ARG ROCM_IMAGE=docker.io/rocm/dev-ubuntu-24.04:7.2.4-complete@sha256:92f309c51b52cef8762867848f1529dee821624f23cd5df38455e819538f762f
ARG RUNTIME_BASE=docker.io/library/ubuntu:24.04

# ── stage 1: the wrapper ──────────────────────────────────────────────────────
FROM --platform=$BUILDPLATFORM ${GO_IMAGE} AS gobuild
ARG TARGETOS
ARG TARGETARCH
WORKDIR /src

COPY *.go ./
# The test files import this repository's pkg/contract and pkg/runner, which the
# publish workflow's directory-pinned build context does not contain.  They run
# from the repository root in CI.
RUN rm -f ./*_test.go

# No go.mod to copy, for the same context reason.  The wrapper is stdlib-only by
# design, which is what makes a synthesised module correct here.
RUN go mod init glimmer-burnin-rvs-diag

# Built for the TARGET platform: it ships, and the RVS stage (which is that
# platform) also runs it for the schema assertion.  CGO_ENABLED=0 keeps it
# independent of the runtime image's libc.
RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -trimpath -ldflags="-s -w" -o /out/rvs-diag .

# ── stage 2: RVS, from source ─────────────────────────────────────────────────
FROM ${ROCM_IMAGE} AS rvsbuild

# Build-only tools and the -dev halves of what RVS links.  libpci-dev and
# libyaml-cpp-dev come from the Ubuntu archive; the ROCm libraries (rocBLAS,
# hipBLASLt, hipRAND, rocRAND, amd_smi, HIP) are already in the -complete image.
RUN apt-get update && apt-get install -y --no-install-recommends \
      ca-certificates git cmake make g++ libpci-dev libyaml-cpp-dev \
  && rm -rf /var/lib/apt/lists/*

ARG RVS_REPO=https://github.com/ROCm/ROCmValidationSuite.git
# A real tag, never a branch, and the same ROCm release as ROCM_IMAGE.
ARG RVS_REF=rocm-7.2.4
# ROCm tags RVS with ANNOTATED tags, so this is the COMMIT the tag peels to
# (`git ls-remote <repo> 'refs/tags/rocm-7.2.4^{}'`), which is what a shallow
# clone leaves at HEAD — not the tag object's own sha, fe54196e.
ARG RVS_SHA=bbbb2699dd534bce6cbf7bb8be7baf1a866937d6
# RVS's configure step fetches one dependency itself (ExternalProject, in
# CMakeMXDataGeneratorDownload.cmake): ROCm/mxDataGenerator, header-only, MIT,
# pinned upstream by commit.  The build asserts upstream still names this
# commit and that the checkout really is it, so that fetch is pinned here too.
ARG MXDATAGENERATOR_SHA=12c016dc694139317feb2e23c59028fde70beaf4

RUN set -eu; \
    GIT_LFS_SKIP_SMUDGE=1 git clone --depth 1 -b "${RVS_REF}" "${RVS_REPO}" /rvs-src; \
    got="$(git -C /rvs-src rev-parse HEAD)"; \
    if [ "${got}" != "${RVS_SHA}" ]; then \
      echo "refusing to build: ${RVS_REF} is ${got}, expected ${RVS_SHA}" >&2; \
      if [ "$(cd /rvs-src && git cat-file -t "${RVS_SHA}" 2>/dev/null)" = "tag" ]; then \
        echo "  ${RVS_SHA} is the ANNOTATED TAG OBJECT, not the commit it points to." >&2; \
        echo "  Use the peeled value: $(cd /rvs-src && git rev-parse "${RVS_SHA}^{commit}")" >&2; \
        echo "  Resolve it with: git ls-remote <repo> 'refs/tags/<ref>^{}'" >&2; \
      fi; \
      exit 1; \
    fi; \
    echo "RVS ${RVS_REF} = ${got}: OK"; \
    \
    echo "-- the configure-time fetch must still be the pinned mxDataGenerator commit"; \
    grep -q "GIT_TAG[[:space:]]*${MXDATAGENERATOR_SHA}" /rvs-src/CMakeMXDataGeneratorDownload.cmake || { \
      echo "PIN ASSERTION FAILED: CMakeMXDataGeneratorDownload.cmake no longer fetches" >&2; \
      echo "  mxDataGenerator at ${MXDATAGENERATOR_SHA}. Read what it fetches now, check its" >&2; \
      echo "  licence, and update MXDATAGENERATOR_SHA and NOTICE together." >&2; \
      exit 1; }

# ── the licence facts NOTICE records, re-read from the pinned source ──────────
# Each is a fact the bundling decision rests on.  If one stops being true the
# build fails and says what to re-read, so NOTICE never outlives its premises.
RUN set -eu; \
    echo "-- licence: RVS itself must still be MIT"; \
    head -n 1 /rvs-src/LICENSE | grep -qx 'MIT License' || { \
      echo "LICENCE ASSERTION FAILED: /rvs-src/LICENSE no longer begins 'MIT License'." >&2; \
      echo "  Read it, then update README.md (Licensing) and NOTICE before changing this." >&2; \
      exit 1; }; \
    echo "-- licence: the mem module must still be Illinois/NCSA"; \
    grep -q 'University of Illinois/NCSA' /rvs-src/mem.so/README.md || { \
      echo "LICENCE ASSERTION FAILED: mem.so/README.md no longer names the Illinois/NCSA licence." >&2; \
      echo "  Read it, then update README.md (Licensing) and NOTICE." >&2; \
      exit 1; }; \
    echo "-- the licence texts that travel in the image"; \
    mkdir -p /out/licenses; \
    cp /rvs-src/LICENSE /out/licenses/LICENSE-rocm-validation-suite-MIT.txt; \
    sed -n '/^Illinois Open Source License/,/^DEALINGS WITH THE SOFTWARE\./p' /rvs-src/mem.so/README.md \
      > /out/licenses/LICENSE-mem-rocm_memtest-NCSA.txt; \
    grep -q 'University of Illinois\.  All rights reserved' /out/licenses/LICENSE-mem-rocm_memtest-NCSA.txt \
      && grep -q 'DEALINGS WITH THE SOFTWARE' /out/licenses/LICENSE-mem-rocm_memtest-NCSA.txt || { \
      echo "LICENCE ASSERTION FAILED: could not extract the whole NCSA text from mem.so/README.md." >&2; \
      exit 1; }

# ── the result schema: every key the reader depends on is in RVS's own schema ─
COPY --from=gobuild /out/rvs-diag /out/rvs-diag
RUN set -eu; \
    /out/rvs-diag --print-modules > /tmp/modules.txt; \
    while read -r mod keys; do \
      [ -n "$mod" ] || continue; \
      schema=/rvs-src/docs/schemas/${mod}.schema; \
      [ -f "$schema" ] || { echo "SCHEMA ASSERTION FAILED: $schema does not exist." >&2; exit 1; }; \
      for key in $keys; do \
        grep -qF "\"${key}\"" "$schema" || { \
          echo "SCHEMA ASSERTION FAILED: key \"${key}\" is not in ${schema}." >&2; \
          echo "  Fix the key in plan.go (and the reader). Do not delete this check." >&2; \
          exit 1; }; \
        echo "  ok ${mod}.${key}"; \
      done; \
    done < /tmp/modules.txt

# ── the offload list: upstream's, plus the architectures added here ──────────
# RVS compiles its own HIP kernels (mem's among them) only for the targets in
# ONE line of the pinned CMakeLists.txt, set(HCC_CXX_FLAGS ...), which every
# module's CMakeLists.txt appends to its flags.  Upstream's list has no gfx1151
# (Strix Halo): mem then finds no code object and rvs segfaults.  Each
# architecture in RVS_EXTRA_OFFLOAD_ARCHS is appended to that line as one more
# --offload-arch, and nothing else in the source changes.  An architecture is
# added here only once mem has been run on it with this image (README.md,
# "Measured on gfx1151").  The build refuses an entry upstream already carries,
# so a later RVS that adds it upstream makes this list shrink, not duplicate.
ARG RVS_EXTRA_OFFLOAD_ARCHS="gfx1151"
RUN set -eu; \
    f=/rvs-src/CMakeLists.txt; \
    [ "$(grep -cE '^set\(HCC_CXX_FLAGS "[^"]*"\)$' "$f")" = 1 ] || { \
      echo "ARCH PATCH FAILED: expected one set(HCC_CXX_FLAGS \"...\") line in CMakeLists.txt" >&2; exit 1; }; \
    for a in ${RVS_EXTRA_OFFLOAD_ARCHS}; do \
      if grep -E '^set\(HCC_CXX_FLAGS ' "$f" | grep -qE -- "--offload-arch=${a}[\" ]"; then \
        echo "ARCH PATCH FAILED: upstream already builds ${a}; drop it from RVS_EXTRA_OFFLOAD_ARCHS" >&2; exit 1; \
      fi; \
      sed -i -E "s/^(set\(HCC_CXX_FLAGS \"[^\"]*)\"\)\$/\1 --offload-arch=${a}\")/" "$f"; \
      grep -E '^set\(HCC_CXX_FLAGS ' "$f" | grep -qE -- "--offload-arch=${a}\"\)\$" || { \
        echo "ARCH PATCH FAILED: could not append --offload-arch=${a}" >&2; exit 1; }; \
    done; \
    grep -E '^set\(HCC_CXX_FLAGS ' "$f"

# ── the architecture gate: the wrapper's list is the list this build compiles ─
# rvs-diag refuses mem on a GPU whose architecture RVS's own kernels are not
# built for (arch.go).  That list must be exactly the targets this build
# compiles: upstream's HCC_CXX_FLAGS as patched above.  After the build the
# same list is checked again against the code objects in libmem.so.
RUN set -eu; \
    flags="$(grep -E '^set\(HCC_CXX_FLAGS ' /rvs-src/CMakeLists.txt)"; \
    [ "$(printf '%s\n' "$flags" | wc -l)" = 1 ] || { \
      echo "ARCH ASSERTION FAILED: expected one set(HCC_CXX_FLAGS ...) line in CMakeLists.txt" >&2; exit 1; }; \
    built="$(printf '%s\n' "$flags" | grep -o -- '--offload-arch=gfx[0-9a-z]*' | sed 's/^--offload-arch=//' | sort -u)"; \
    ours="$(/out/rvs-diag --print-offload-archs | sort -u)"; \
    if [ "$built" != "$ours" ]; then \
      echo "ARCH ASSERTION FAILED: this build compiles for:" >&2; echo "$built" >&2; \
      echo "  but memOffloadArchs in arch.go lists:" >&2; echo "$ours" >&2; \
      echo "  Update memOffloadArchs (and the README) to the built list." >&2; \
      exit 1; \
    fi; \
    echo "offload archs match the build: $(echo $ours)"

# ── build ─────────────────────────────────────────────────────────────────────
# RVS_BUILD_TESTS=FALSE also turns off the configure-time googletest download.
# Doxygen is not installed, so no documentation is generated.  The offload
# targets are upstream's list (HCC_CXX_FLAGS in CMakeLists.txt) plus
# RVS_EXTRA_OFFLOAD_ARCHS, appended above.
RUN set -eu; \
    cd /rvs-src; \
    cmake -B build \
      -DCMAKE_BUILD_TYPE=Release \
      -DRVS_BUILD_TESTS=FALSE \
      -DROCM_PATH=/opt/rocm \
      -DCMAKE_INSTALL_PREFIX=/opt/rocm \
      -DCPACK_PACKAGING_INSTALL_PREFIX=/opt/rocm; \
    got="$(git -C build/mxDataGenerator-src rev-parse HEAD)"; \
    [ "${got}" = "${MXDATAGENERATOR_SHA}" ] || { \
      echo "refusing to build: mxDataGenerator is ${got}, expected ${MXDATAGENERATOR_SHA}" >&2; exit 1; }; \
    head -n 1 build/mxDataGenerator-src/LICENSE.md | grep -qx 'MIT License' || { \
      echo "LICENCE ASSERTION FAILED: mxDataGenerator's LICENSE.md is missing or no longer MIT. Update NOTICE." >&2; \
      exit 1; }; \
    cp build/mxDataGenerator-src/LICENSE.md /out/licenses/LICENSE-mxDataGenerator-MIT.txt; \
    make -C build -j"$(nproc)"; \
    DESTDIR=/rvs-install cmake --install build; \
    \
    echo "-- libmem.so carries a code object for exactly the architectures the wrapper lists"; \
    lib="$(ls /rvs-install/opt/rocm/lib/rvs/libmem.so* | head -n 1)"; \
    got="$(grep -aoE 'amdgcn-amd-amdhsa--gfx[0-9a-z]+' "$lib" | sed 's/^amdgcn-amd-amdhsa--//' | sort -u)"; \
    want="$(/out/rvs-diag --print-offload-archs | sort -u)"; \
    if [ "$got" != "$want" ]; then \
      echo "ARCH ASSERTION FAILED: $lib carries code objects for:" >&2; echo "${got:-<none found>}" >&2; \
      echo "  but memOffloadArchs in arch.go lists:" >&2; echo "$want" >&2; \
      exit 1; \
    fi; \
    echo "libmem.so code objects: $(echo $got)"

# ── stage what ships, and work out what it needs at run time ──────────────────
# Only the executable, its library, the modules and their conf ship: no
# headers, cmake config, test scripts or the source tree.
#
# The runtime packages are DERIVED, not hand-listed: every library the shipped
# binaries resolve is mapped to the dpkg package that owns it, and the runtime
# stage installs exactly that set.  A new upstream link dependency therefore
# arrives as a new package in a visible list, never as a silently missing .so.
RUN set -eu; \
    mkdir -p /stage/opt/rocm/bin /stage/opt/rocm/lib /stage/opt/rocm/share/rocm-validation-suite; \
    src=/rvs-install/opt/rocm; \
    cp -a "$src/bin/rvs" /stage/opt/rocm/bin/; \
    cp -a "$src"/lib/librvslib.so* /stage/opt/rocm/lib/; \
    cp -a "$src/lib/rvs" /stage/opt/rocm/lib/rvs; \
    cp -a "$src/share/rocm-validation-suite/conf" /stage/opt/rocm/share/rocm-validation-suite/conf; \
    modcfg=/stage/opt/rocm/share/rocm-validation-suite/conf/.rvsmodules.config; \
    test -f "$modcfg"; \
    for m in gpup peqt mem pebb pbqt gst iet tst; do \
      test -e "/stage/opt/rocm/lib/rvs/lib${m}.so" || { echo "module lib${m}.so was not built" >&2; exit 1; }; \
    done; \
    echo "-- babel (BabelStream code) is not shipped: drop its library and its module-table entry"; \
    rm -f /stage/opt/rocm/lib/rvs/libbabel.so*; \
    sed -i '/^babel:/d' "$modcfg"; \
    if ls /stage/opt/rocm/lib/rvs/ | grep -q babel || grep -q babel "$modcfg"; then \
      echo "babel is still in the staged tree" >&2; exit 1; \
    fi; \
    if grep -rlq 'Tom Deakin' /stage; then \
      echo "BabelStream-copyrighted content is still in the staged tree:" >&2; grep -rl 'Tom Deakin' /stage >&2; exit 1; \
    fi; \
    \
    export LD_LIBRARY_PATH="/stage/opt/rocm/lib:/opt/rocm/lib:/opt/rocm/lib/llvm/lib${LD_LIBRARY_PATH:+:${LD_LIBRARY_PATH}}"; \
    : > /tmp/libs; \
    for f in /stage/opt/rocm/bin/rvs /stage/opt/rocm/lib/librvslib.so /stage/opt/rocm/lib/rvs/*.so; do \
      if ldd "$f" | grep -q 'not found'; then echo "unresolved in $f:" >&2; ldd "$f" >&2; exit 1; fi; \
      ldd "$f" | awk '/=> \//{print $3}' >> /tmp/libs; \
    done; \
    echo "-- libpci is linked, as NOTICE records"; \
    grep -q '/libpci\.so' /tmp/libs || { \
      echo "NOTICE ASSERTION: no shipped RVS binary links libpci any more. Good news, but NOTICE," >&2; \
      echo "  README.md (Licensing) and CLAUDE.md say it does: update them, then this check." >&2; \
      exit 1; }; \
    : > /tmp/pkgs; \
    for l in $(sort -u /tmp/libs); do \
      case "$l" in /stage/*) continue ;; esac; \
      r="$(readlink -f "$l")"; \
      owner=""; \
      for p in "$r" "$l" "${r#/usr}" "/usr$r"; do \
        owner="$(dpkg -S "$p" 2>/dev/null | head -n 1 | cut -d: -f1)"; \
        [ -z "$owner" ] || break; \
      done; \
      [ -n "$owner" ] || { echo "no dpkg package owns $l ($r); cannot ship it reproducibly" >&2; exit 1; }; \
      echo "  $l -> $owner"; \
      echo "$owner" >> /tmp/pkgs; \
    done; \
    sort -u /tmp/pkgs > /stage/runtime-packages.txt; \
    echo "-- runtime packages derived from the shipped binaries:"; cat /stage/runtime-packages.txt

# ── final ─────────────────────────────────────────────────────────────────────
FROM ${RUNTIME_BASE}

# Must name the same ROCm release as ROCM_IMAGE and RVS_REF.
ARG ROCM_VERSION=7.2.4
# Fingerprint of AMD's repository signing key (AMD MLSE DevOps), checked below
# against the key actually downloaded.  Changing it is a trust decision.
ARG ROCM_KEY_FPR=CA8BB4727A47B4D09B4EE8969386B48A1A693C5C
# The origin pin applies only to ROCm package names, never `Package: *`: a pin
# of every name at 1000 would let this repository replace ANY base-system
# package of the same name (libpci3 among the runtime packages here is
# Ubuntu's).  The ROCm libraries RVS links all fall under these prefixes.
ARG ROCM_PIN_PACKAGES="rocm-* hip-* hipblas* rocblas* hsa-* comgr rocminfo rocprofiler-* openmp-extras-* amd-smi-lib"

COPY --from=rvsbuild /stage/runtime-packages.txt /tmp/runtime-packages.txt
RUN set -eu; \
    apt-get update; \
    apt-get install -y --no-install-recommends ca-certificates wget gnupg; \
    wget -qO /tmp/rocm.gpg.key https://repo.radeon.com/rocm/rocm.gpg.key; \
    gpg --dearmor < /tmp/rocm.gpg.key > /usr/share/keyrings/rocm.gpg; \
    rm -f /tmp/rocm.gpg.key; \
    # Refuse a key that is not the one recorded here: TLS proves only that the
    # download came from repo.radeon.com, not that the key is the one AMD signs
    # with.  Exactly one primary key, and its fingerprint must match.
    keys="$(gpg --show-keys --with-colons /usr/share/keyrings/rocm.gpg)"; \
    [ "$(printf '%s\n' "${keys}" | grep -c '^pub:')" = 1 ]; \
    got="$(printf '%s\n' "${keys}" | awk -F: '/^fpr:/{print $10; exit}')"; \
    [ "${got}" = "${ROCM_KEY_FPR}" ] || { \
      echo "refusing to build: repo.radeon.com key is ${got}, expected ${ROCM_KEY_FPR}" >&2; exit 1; }; \
    echo "deb [arch=amd64 signed-by=/usr/share/keyrings/rocm.gpg] https://repo.radeon.com/rocm/apt/${ROCM_VERSION} noble main" \
      > /etc/apt/sources.list.d/rocm.list; \
    # The origin pin: Ubuntu ships its own builds of some ROCm package names,
    # and the runtime RVS loads must be the one it was compiled against.  See
    # clockprobe-rocm's README for the build this rule was learned from.
    printf 'Package: %s\nPin: origin repo.radeon.com\nPin-Priority: 1000\n' "${ROCM_PIN_PACKAGES}" \
      > /etc/apt/preferences.d/rocm; \
    apt-get update; \
    xargs -a /tmp/runtime-packages.txt apt-get install -y --no-install-recommends; \
    apt-get purge -y wget gnupg; apt-get autoremove -y; \
    rm -rf /var/lib/apt/lists/*

COPY --from=rvsbuild /stage/opt/rocm/ /opt/rocm/
COPY --from=rvsbuild /out/licenses/ /usr/share/licenses/rocm-validation-suite/
COPY --from=gobuild /out/rvs-diag /usr/local/bin/rvs-diag

# Where libpci's corresponding source is, and every runtime package with its
# version: recorded from what was installed, not asserted in prose.
RUN set -eu; \
    lic=/usr/share/licenses/rocm-validation-suite; \
    pci="$(dpkg-query -W -f='${binary:Package} ${Version} (source package: ${source:Package} ${source:Version})' libpci3)"; \
    { echo "libpci (pciutils) is GPL-2.0-or-later. RVS links it dynamically; it is not compiled in."; \
      echo "This image carries the Ubuntu archive's unmodified package:"; \
      echo "  ${pci}"; \
      echo "Its complete corresponding source is in the Ubuntu archive"; \
      echo "(apt-get source pciutils=<version>, or https://launchpad.net/ubuntu/+source/pciutils),"; \
      echo "and its licence is at /usr/share/doc/libpci3/copyright."; } > "$lic/libpci-SOURCE.txt"; \
    test -f /usr/share/doc/libpci3/copyright; \
    dpkg-query -W -f='${Package} ${Version}\n' $(cat /tmp/runtime-packages.txt) > "$lic/RUNTIME-PACKAGES.txt"; \
    rm /tmp/runtime-packages.txt; \
    cat "$lic/libpci-SOURCE.txt" "$lic/RUNTIME-PACKAGES.txt"

# The ${VAR:+:${VAR}} form keeps an unset LD_LIBRARY_PATH from leaving a
# trailing colon, which ld.so reads as "also search the current directory".  No
# NVIDIA_* variables: AMD devices (/dev/kfd, /dev/dri) arrive from the device
# plugin or spec.runner.hostPaths.
ENV TMPDIR=/tmp
ENV PATH=/opt/rocm/bin:${PATH}
ENV LD_LIBRARY_PATH=/opt/rocm/lib:/opt/rocm/lib/llvm/lib${LD_LIBRARY_PATH:+:${LD_LIBRARY_PATH}}

# Everything RVS needs resolves in THIS stage, it can find its modules, and the
# licence texts are where NOTICE says.  Written as `if …; then fail; fi` so no
# `|| true` can swallow a fault.
RUN set -eu; \
    for f in /opt/rocm/bin/rvs /opt/rocm/lib/librvslib.so /opt/rocm/lib/rvs/*.so; do \
      if ldd "$f" | grep -q 'not found'; then \
        echo "ERROR: unresolved libraries in the runtime stage for $f:" >&2; ldd "$f" >&2; exit 1; \
      fi; \
    done; \
    test -f /opt/rocm/share/rocm-validation-suite/conf/.rvsmodules.config; \
    if [ -e /opt/rocm/lib/rvs/libbabel.so ]; then echo "libbabel.so must not ship" >&2; exit 1; fi; \
    for f in LICENSE-rocm-validation-suite-MIT.txt LICENSE-mem-rocm_memtest-NCSA.txt \
             LICENSE-mxDataGenerator-MIT.txt libpci-SOURCE.txt RUNTIME-PACKAGES.txt; do \
      test -s "/usr/share/licenses/rocm-validation-suite/$f" || { echo "missing licence file $f" >&2; exit 1; }; \
    done

# Non-root, like every other image here.  A site whose nodes need a uid that can
# open /dev/kfd (the render/video group) sets it on the pod.
USER 65532:65532
ENTRYPOINT ["/usr/local/bin/rvs-diag"]

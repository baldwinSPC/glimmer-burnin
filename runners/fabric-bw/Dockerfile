# Runner image for the "fabric-bw" TestKind: libfabric bandwidth and latency
# across the link between TWO nodes, over whichever provider the node lands on.
# This is a Pair-scope runner; see README.md.
#
# ── Licensing of everything in the final image ───────────────────────────────
#   - our wrapper (*.go)            Apache-2.0
#   - ofiwg/libfabric (libfabric.so dual GPL-2.0 OR BSD-2-Clause, and this
#     and fi_info)                  project consumes it UNDER THE BSD OPTION
#                                   ONLY.  The build asserts below that the
#                                   source it fetched still offers that option
#                                   and copies the licence into /licenses.
#   - libfabric fabtests            the same dual licence, the same BSD choice,
#     (fi_rdm_bw, fi_rdm_pingpong)  asserted separately: fabtests carries its
#                                   own COPYING.  Some fabtests sources are
#                                   third-party MIT, which the allow-list admits.
#   - rdma-core (libibverbs,        dual GPL-2.0 OR BSD-2-Clause / OpenIB BSD,
#     librdmacm, ibverbs-providers) consumed under the BSD option; supplied
#                                   unmodified by the base distribution, exactly
#                                   as runners/ib-write-bw does
#   - libnl-3 / libnl-route-3       LGPL-2.1-or-later, pulled in by
#                                   ibverbs-providers, dynamically linked and
#                                   unmodified — the arrangement ib-write-bw
#                                   already ships
#   - Go standard library           BSD-3-Clause (linked into the wrapper)
#   - glibc (base image)            LGPL-2.1-or-later, dynamically linked
#
# ── Which providers are built, and which are not ────────────────────────────
# --enable-only builds exactly: verbs (with ofi_rxm on top), efa, tcp, udp,
# rxm, rxd and shm.  Every one of them links only rdma-core and glibc.  NOT
# built, and why:
#   cxi    needs HPE's libcxi and Cassini headers, which no distribution this
#          image builds from carries.  A Slingshot site rebuilds with them.
#   psm2/psm3/opx/usnic/ucx/lpp  vendor stacks with their own dependencies.
# No FI_HMEM interface (CUDA, ROCr, Level Zero, Neuron, SynapseAI, gdrcopy) is
# built: this runner never touches an accelerator, and the ldd assertion below
# fails the build if a GPU library is linked.
#
# The Ultra Ethernet providers are not in libfabric v2.7.0.  When one lands
# upstream it is a REF/SHA bump plus one --enable line here; the runner itself
# takes any provider name.

ARG BUILD_IMAGE=debian:trixie-slim
ARG GO_IMAGE=golang:1.26-trixie
# The runtime base is the SAME Debian release as the build stage, so the glibc
# and rdma-core libfabric was linked against are what it runs on.
ARG RUNTIME_IMAGE=debian:trixie-slim

# ── libfabric and fabtests: built from source, never vendored ─────────────────
FROM ${BUILD_IMAGE} AS libfabric-build

ARG LIBFABRIC_REPO=https://github.com/ofiwg/libfabric.git
ARG LIBFABRIC_REF=v2.7.0
# v2.7.0 is an ANNOTATED tag (object 5c58427b…); this is the commit it points
# to, which is what a shallow clone leaves at HEAD.  Bumping LIBFABRIC_REF means
# bumping LIBFABRIC_SHA with it.
ARG LIBFABRIC_SHA=9011331bb34bb90b38a7aad53857df4430c5db45

RUN apt-get update && apt-get install -y --no-install-recommends \
      ca-certificates git \
      autoconf automake libtool make gcc libc6-dev \
      libibverbs-dev librdmacm-dev \
    && rm -rf /var/lib/apt/lists/*

RUN git clone --depth 1 -b "${LIBFABRIC_REF}" "${LIBFABRIC_REPO}" /src
WORKDIR /src

RUN got="$(git rev-parse HEAD)"; \
    if [ "${got}" != "${LIBFABRIC_SHA}" ]; then \
      echo "refusing to build: ${LIBFABRIC_REF} is ${got}, expected ${LIBFABRIC_SHA}" >&2; \
      if [ "$(cd /src && git cat-file -t "${LIBFABRIC_SHA}" 2>/dev/null)" = "tag" ]; then \
        echo "  ${LIBFABRIC_SHA} is the ANNOTATED TAG OBJECT, not the commit it points to." >&2; \
        echo "  Use the peeled value: $(cd /src && git rev-parse "${LIBFABRIC_SHA}^{commit}")" >&2; \
        echo "  Resolve it with: git ls-remote <repo> 'refs/tags/<ref>^{}'" >&2; \
      fi; \
      exit 1; \
    fi

# THE LICENCE CHOICE IS A BUILD-TIME ASSERTION.  libfabric and fabtests are each
# offered under GPL-2.0 OR BSD; this project may only ship the BSD option, so
# the build fails if either COPYING stops offering the choice or the BSD text.
RUN set -e; \
    for lic in COPYING fabtests/COPYING; do \
      grep -q "choice of one of two" "${lic}"; \
      grep -q "BSD license" "${lic}"; \
      grep -q "Redistribution and use in source and binary forms" "${lic}"; \
      echo "${lic} offers a BSD option: OK"; \
    done

RUN ./autogen.sh \
    && ./configure --prefix=/usr/local --disable-static \
         --enable-only \
         --enable-verbs=yes --enable-efa=yes --enable-tcp=yes --enable-udp=yes \
         --enable-rxm=yes --enable-rxd=yes --enable-shm=yes \
         --without-cuda --without-rocr --without-ze --without-neuron \
         --without-synapseai --without-gdrcopy --without-uring --without-lttng \
       | tee /tmp/configure.out \
    && for p in verbs efa tcp rxm shm; do \
         grep -E "Built-in providers:.*\b${p}\b" /tmp/configure.out \
           || { echo "provider ${p} was not configured" >&2; exit 1; }; \
       done \
    && make -j"$(nproc)" \
    && make install \
    && make install DESTDIR=/out

# fabtests builds dozens of programs; this runner runs two.  Overriding
# bin_PROGRAMS builds and installs only those, through libtool, so what lands in
# /out is the real binary and not a build-tree wrapper script.
WORKDIR /src/fabtests
RUN ./autogen.sh \
    && ./configure --prefix=/usr/local --with-libfabric=/usr/local \
    && make -j"$(nproc)" \
         bin_PROGRAMS="benchmarks/fi_rdm_bw benchmarks/fi_rdm_pingpong" \
         install-binPROGRAMS DESTDIR=/out

# No accelerator library and no copyleft library beyond the LGPL runtime the
# base already carries.  A provider or FI_HMEM backend sneaking in through
# auto-detection would show up here first.
RUN set -e; for f in /out/usr/local/bin/fi_info /out/usr/local/bin/fi_rdm_bw \
               /out/usr/local/bin/fi_rdm_pingpong /out/usr/local/lib/libfabric.so.1; do \
      LD_LIBRARY_PATH=/out/usr/local/lib ldd "$f"; \
    done | tee /out/ldd.txt; \
    ! grep -qiE 'libcud(art|a)|libnv|libnccl|libhsa|libze_|libnuma|libhwloc|libpci|liburing|liblttng|libpsm|libucp|libucs|libcxi' /out/ldd.txt

RUN mkdir -p /out/licenses \
    && cp /src/COPYING /out/licenses/libfabric-COPYING \
    && cp /src/fabtests/COPYING /out/licenses/fabtests-COPYING \
    && printf '%s\n' \
        'ofiwg/libfabric and its fabtests are each dual-licensed GPL-2.0 OR BSD-2-Clause.' \
        'glimmer-burnin consumes and redistributes both under the BSD option ONLY.' \
        "Version: ${LIBFABRIC_REF} (${LIBFABRIC_SHA})" \
        > /out/licenses/libfabric-LICENSE-CHOICE.txt

# ── the wrapper: rendezvous, exit codes, metrics ──────────────────────────────
FROM --platform=$BUILDPLATFORM ${GO_IMAGE} AS wrapper-build
ARG TARGETOS
ARG TARGETARCH
ARG LIBFABRIC_REF=v2.7.0

# CGO_ENABLED=0: the wrapper links nothing.  GOPROXY=off: its non-test sources
# import only the standard library, and the build must fail rather than fetch.
ENV CGO_ENABLED=0 GOPROXY=off GOFLAGS=-mod=mod

WORKDIR /src
COPY *.go ./
# The test files import pkg/contract and pkg/runner, outside this context.
RUN rm -f ./*_test.go && go mod init glimmer-burnin-fabric-bw
RUN mkdir -p /out && GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build -trimpath \
      -ldflags="-s -w -X main.libfabricRef=${LIBFABRIC_REF}" \
      -o /out/burnin-fabric-bw .

# ── final: minimal, non-root, no toolchain ────────────────────────────────────
FROM ${RUNTIME_IMAGE}

# ibverbs-providers owns the hardware plugins libibverbs dlopen()s, libefa
# among them.  Without it the verbs and efa providers find no device and
# libfabric quietly falls back to tcp — the very failure this runner reports.
RUN apt-get update && apt-get install -y --no-install-recommends \
      libibverbs1 librdmacm1 ibverbs-providers \
    && rm -rf /var/lib/apt/lists/* /usr/share/doc /usr/share/man

COPY --from=libfabric-build /out/usr/local/lib/libfabric.so* /usr/local/lib/
COPY --from=libfabric-build /out/usr/local/bin/fi_info /out/usr/local/bin/fi_rdm_bw /out/usr/local/bin/fi_rdm_pingpong /usr/local/bin/
COPY --from=libfabric-build /out/licenses/ /licenses/
COPY --from=wrapper-build  /out/burnin-fabric-bw /usr/local/bin/burnin-fabric-bw

# The loader must find libfabric where it was installed; fail the build here
# rather than on a fleet if it does not.
RUN ldconfig && fi_info --version

# Non-root.  Verbs and efa need /dev/infiniband and a memlock limit, not
# CAP_SYS_ADMIN; see README.md for the pod spec.
USER 65532:65532
ENTRYPOINT ["/usr/local/bin/burnin-fabric-bw"]

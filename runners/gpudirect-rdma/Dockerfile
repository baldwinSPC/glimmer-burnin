# Runner image for the "gpudirect-rdma" TestKind: RDMA write bandwidth measured
# straight into ACCELERATOR memory across the link between TWO nodes.  Pair
# scope; see README.md.
#
# This is runners/ib-write-bw's tool built with --enable-cuda.  The two are
# separate images on purpose: ib-write-bw must keep working on a node with no
# accelerator and no CUDA stack at all, and folding the CUDA build into it would
# make every fabric test depend on the GPU being idle and the driver being sane.
#
# ── Licensing of everything in the final image ───────────────────────────────
#   - our wrapper (*.go) and         Apache-2.0
#     gpudirect-probe (probe/)
#   - linux-rdma/perftest           dual GPL-2.0-only OR BSD-2-Clause, consumed
#                                   and redistributed UNDER THE BSD-2-Clause
#                                   OPTION ONLY (asserted at build time below)
#   - libpci (pciutils)             GPL-2.0-or-later.  perftest v4.5 LINKS it and
#                                   cannot be built without it.  Shipped by the
#                                   maintainer's licensing exception for this
#                                   image (CLAUDE.md, "Licensing rules"; #656):
#                                   the Ubuntu archive's unmodified libpci3,
#                                   dynamically linked, never compiled in; its
#                                   exact version and where its corresponding
#                                   source is are written into the image
#                                   (/licenses/libpci-SOURCE.txt) below.
#   - pci.ids                       GPL-2.0-or-later OR BSD-3-Clause (the PCI ID
#                                   database libpci3 depends on), unmodified
#                                   Ubuntu package
#   - rdma-core (libibverbs,        dual GPL-2.0 OR BSD-2-Clause / OpenIB BSD,
#     librdmacm, libibumad,         consumed under the BSD option; supplied
#     ibverbs-providers)            unmodified by the base distribution
#   - libnl-3 / libnl-route-3,      LGPL-2.1-or-later, dynamically linked
#     libudev1
#   - zlib, libcap2                 Zlib / BSD-3-Clause, dynamically linked
#   - Go standard library           BSD-3-Clause (linked into the wrapper)
#   - glibc (base image)            LGPL-2.1-or-later, dynamically linked
#
# ── The NVIDIA rule, and the one distinction that matters here ───────────────
# The rule is that NO NVIDIA-LICENSED REDISTRIBUTABLE LIBRARY ships in a runner
# image.  libcuda.so.1 is NOT one: it is the DRIVER, it belongs to the host, and
# the NVIDIA Container Toolkit injects it at runtime — which is exactly the
# arrangement runners/compute-smoke already relies on.  So this image may LINK
# against libcuda.so.1 while CONTAINING no NVIDIA library at all.
#
# That distinction is why the guard below is a `find` over the finished
# filesystem and not only an `ldd` over the binary: ldd cannot tell "links a
# library the host will provide" from "ships one", and for this runner the answer
# differs between those two questions.  libcudart (the CUDA runtime, a
# redistributable) is separately forbidden as a link dependency, because nothing
# injects it and shipping it is the mistake the rule exists to prevent.

# The CUDA toolchain is BUILD-TIME ONLY; none of its layers are shipped.
ARG CUDA_IMAGE=nvcr.io/nvidia/cuda:12.9.1-devel-ubuntu24.04@sha256:020bc241a628776338f4d4053fed4c38f6f7f3d7eb5919fecb8de313bb8ba47c
ARG GO_IMAGE=golang:1.26-bookworm@sha256:3b99e9aac875be108f84977411858dff8155b1ee26f154a4c025139f7b3353ff
# The runtime base is the same distribution release as the CUDA build image
# (Ubuntu 24.04), so the glibc perftest was linked against is the one it runs on.
ARG RUNTIME_IMAGE=ubuntu:24.04@sha256:168a88cc61bdd95c8f871e3903d4e0a525e340c2b28a70dadd6d1503ecc7c391

# ── perftest, built with CUDA ─────────────────────────────────────────────────
FROM ${CUDA_IMAGE} AS perftest-build

ARG PERFTEST_REPO=https://github.com/linux-rdma/perftest.git
# The v4.5 series, for dma-buf: HAVE_CUDA_DMABUF and --use_cuda_dmabuf first
# appear here (configure.ac needs ibv_reg_dmabuf_mr and
# cuMemGetHandleForAddressRange), and v4.4 has no dma-buf path at all (#656).
#
# The two reasons this image used to stay on v4.4-0.37, and what became of each:
#   1. LICENCE.  From v4.5 perftest's configure hard-requires pciutils (libpci,
#      GPL-2.0-or-later) with no way to turn it off.  The maintainer approved a
#      licensing exception for THIS image on the same terms as RVS's libpci
#      (CLAUDE.md, "Licensing rules"): the distro's unmodified libpci3,
#      dynamically linked, its version and source recorded below, and the
#      build failing if any of that stops being true.  runners/ib-write-bw is
#      NOT covered and stays on v4.4-0.37 behind assert-no-copyleft.sh.
#   2. BUILDABILITY.  Earlier v4.5 tags did not compile against stock rdma-core
#      (50.0 on Ubuntu 24.04).  v4.5-0.20 does, on amd64 and arm64, with no
#      patch and no other rdma-core: its AES-XTS crypto code is behind a
#      configure probe (HAVE_AES_XTS) that stock 50.0 satisfies.
# v4.5-0.20 is a LIGHTWEIGHT tag, so the SHA below is the commit itself.
ARG PERFTEST_REF=v4.5-0.20
ARG PERFTEST_SHA=9411e12bad57fb36754e6f77b9ce92a7af1eb22a

# libpci-dev is the -dev half of the exception above: headers and the link
# name.  It is build-only; the runtime stage installs libpci3 alone.
RUN apt-get update && apt-get install -y --no-install-recommends \
      ca-certificates git \
      autoconf automake libtool make gcc libc6-dev \
      libibverbs-dev librdmacm-dev libibumad-dev libpci-dev \
    && rm -rf /var/lib/apt/lists/*

RUN git clone --depth 1 -b "${PERFTEST_REF}" "${PERFTEST_REPO}" /src
WORKDIR /src

RUN got="$(git rev-parse HEAD)"; \
    if [ "${got}" != "${PERFTEST_SHA}" ]; then \
      echo "refusing to build: ${PERFTEST_REF} is ${got}, expected ${PERFTEST_SHA}" >&2; \
      if [ "$(cd /src && git cat-file -t "${PERFTEST_SHA}" 2>/dev/null)" = "tag" ]; then \
        echo "  ${PERFTEST_SHA} is the ANNOTATED TAG OBJECT, not the commit it points to." >&2; \
        echo "  Use the peeled value: $(cd /src && git rev-parse "${PERFTEST_SHA}^{commit}")" >&2; \
        echo "  Resolve it with: git ls-remote <repo> 'refs/tags/<ref>^{}'" >&2; \
      fi; \
      exit 1; \
    fi

# The licence choice, asserted rather than documented.
RUN set -e; \
    lic="$(ls COPYING LICENSE 2>/dev/null | head -1)"; \
    test -n "${lic}"; \
    grep -qi "Redistribution and use in source and binary forms" "${lic}"; \
    grep -qi "BSD" "${lic}" || grep -qi "OpenIB.org BSD license" "${lic}"; \
    echo "perftest licence file ${lic} offers a BSD option: OK"

# The copyleft facts NOTICE states, asserted.  assert-no-copyleft.sh is NOT run
# here: it exists to refuse libpci, and this image takes libpci under the
# exception.  What it is replaced by is narrower, not absent: libpci is the ONLY
# GPL library perftest may link (every linked library is checked against the
# list NOTICE describes, after the build below), and the
# source must still be the one whose configure asks for it — so a future tag
# that dropped libpci, or added another copyleft dependency, fails the build
# until NOTICE, README.md and CLAUDE.md are updated.
RUN set -e; \
    grep -q 'AC_CHECK_LIB(\[pci\], \[pci_init\]' configure.ac || { \
      echo "NOTICE ASSERTION: perftest no longer requires libpci. Good news: NOTICE, README.md and" >&2; \
      echo "  CLAUDE.md say it does, and the exception may no longer be needed. Update them, then this." >&2; \
      exit 1; }; \
    echo "perftest ${PERFTEST_REF} requires libpci, as NOTICE records: OK"

# CUDA is enabled by SETTING CUDA_H_PATH, not by a --enable-cuda flag:
# configure.ac declares it with AC_ARG_VAR and keys HAVE_CUDA off whether the
# variable is non-empty.  Passing --enable-cuda is silently accepted and does
# nothing ("configure: WARNING: unrecognized options"), which is exactly the
# sort of quiet no-op the assertion below exists to catch.
#
# LDFLAGS points at the CUDA STUB library.  Linking the stub records a
# DT_NEEDED on libcuda.so.1 without baking anything in; at runtime that entry is
# satisfied by the real driver library the NVIDIA Container Toolkit injects.
RUN ./autogen.sh \
    && ./configure --prefix=/usr/local \
         CUDA_H_PATH=/usr/local/cuda/include/cuda.h \
         LDFLAGS=-L/usr/local/cuda/lib64/stubs \
    && make -j"$(nproc)" \
    && make install DESTDIR=/out

# The binary must actually have the CUDA path, and the dma-buf path, compiled
# in.  A perftest that silently configured without CUDA would run, measure HOST
# memory, and report it under a metric name claiming device memory — a wrong
# answer that looks right.  One that configured without HAVE_CUDA_DMABUF would
# reject --use_cuda_dmabuf at run time on every node, and the runner's
# preferred path would be an Error everywhere.
#
# This is asserted STATICALLY rather than by running `ib_write_bw --help`,
# because the binary cannot start in this build stage: it needs libcuda.so.1,
# which only exists on a node with a driver.  A check that cannot run is not a
# check.
RUN set -e; \
    grep -q '#define HAVE_CUDA 1' config.h \
      || { echo "refusing to ship: configure did not enable CUDA (HAVE_CUDA absent from config.h)" >&2; exit 1; }; \
    grep -q '#define HAVE_CUDA_DMABUF 1' config.h \
      || { echo "refusing to ship: configure did not enable dma-buf (HAVE_CUDA_DMABUF absent from config.h)" >&2; exit 1; }; \
    for b in ib_write_bw ib_send_lat; do \
      for flag in --use_cuda_bus_id --use_cuda_dmabuf; do \
        grep -q -- "${flag}" "/out/usr/local/bin/${b}" \
          || { echo "refusing to ship: this ${b} has no ${flag}" >&2; exit 1; }; \
      done; \
    done; \
    echo "ib_write_bw and ib_send_lat were built with CUDA and dma-buf support: OK"

# The probe: the wrapper's one question sysfs cannot answer (does the driver
# say this GPU supports dma-buf, GPUDirect RDMA, or neither?).  Driver API only,
# linked against the stub like perftest.
COPY probe/gpudirect_probe.c /probe/gpudirect_probe.c
RUN gcc -O2 -Wall -Wextra -Werror -I/usr/local/cuda/include -o /out/usr/local/bin/gpudirect-probe \
      /probe/gpudirect_probe.c -L/usr/local/cuda/lib64/stubs -lcuda

# libcuda.so.1 (the driver) is EXPECTED here and is injected at runtime.
# libcudart (a redistributable) is not, and must never be linked.  libpci.so.3
# is expected too (the exception), and must be DYNAMIC: a static libpci would
# be compiled in, which the exception does not cover.
RUN set -e; \
    : > /out/ldd.txt; \
    for b in ib_write_bw ib_send_lat gpudirect-probe; do \
      ldd "/out/usr/local/bin/${b}" | tee -a /out/ldd.txt; \
    done; \
    ! grep -qi 'libcudart' /out/ldd.txt; \
    ! grep -qi 'libnccl' /out/ldd.txt; \
    grep -qi 'libcuda\.so' /out/ldd.txt; \
    for b in ib_write_bw ib_send_lat; do \
      ldd "/out/usr/local/bin/${b}" | grep -q 'libpci\.so\.3' \
        || { echo "NOTICE ASSERTION: ${b} no longer links libpci.so.3 dynamically; update NOTICE and README.md" >&2; exit 1; }; \
    done; \
    if ldd /out/usr/local/bin/gpudirect-probe | grep -q 'libpci'; then \
      echo "gpudirect-probe is our Apache-2.0 code and must not link libpci" >&2; exit 1; \
    fi; \
    if nm -D --defined-only /out/usr/local/bin/ib_write_bw 2>/dev/null | grep -qw 'pci_init'; then \
      echo "libpci appears to be compiled INTO ib_write_bw; the exception covers dynamic linking only" >&2; exit 1; \
    fi; \
    for b in ib_write_bw ib_send_lat; do \
      extra="$(ldd "/out/usr/local/bin/${b}" | awk '{print $1}' | sed -E 's#^.*/##; s/[.]so.*$//' \
        | grep -vxE 'linux-vdso|ld-linux-.*|libc|libm|libdl|libpthread|librt|libibverbs|librdmacm|libibumad|libmlx5|libefa|libnl-3|libnl-route-3|libpci|libz|libudev|libcap|libcuda' || true)"; \
      if [ -n "${extra}" ]; then \
        echo "NOTICE ASSERTION: ${b} links a library NOTICE does not list: ${extra}" >&2; \
        echo "  Check its licence (libpci is the ONLY GPL library the exception covers), then update NOTICE and this list." >&2; \
        exit 1; \
      fi; \
    done

RUN mkdir -p /out/licenses \
    && cp "$(ls COPYING LICENSE 2>/dev/null | head -1)" /out/licenses/perftest-COPYING \
    && printf '%s\n' \
        'linux-rdma/perftest is dual-licensed GPL-2.0-only OR BSD-2-Clause.' \
        'glimmer-burnin consumes and redistributes it under the BSD-2-Clause option ONLY.' \
        "Version: ${PERFTEST_REF} (${PERFTEST_SHA}), built with CUDA and dma-buf" \
        "Source: ${PERFTEST_REPO} at ${PERFTEST_SHA}" \
        > /out/licenses/perftest-LICENSE-CHOICE.txt

# ── the wrapper ───────────────────────────────────────────────────────────────
FROM --platform=$BUILDPLATFORM ${GO_IMAGE} AS wrapper-build
ARG TARGETOS
ARG TARGETARCH
ARG PERFTEST_REF=v4.5-0.20

ENV CGO_ENABLED=0 GOPROXY=off GOFLAGS=-mod=mod

WORKDIR /src
COPY *.go ./

# The test files import pkg/contract and pkg/runner, which are outside this build
# context; they are stripped here and run by CI from the repository root module.
RUN rm -f ./*_test.go && go mod init glimmer-burnin-gpudirect-rdma

RUN mkdir -p /out && GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build -trimpath \
      -ldflags="-s -w -X main.perftestRef=${PERFTEST_REF}" \
      -o /out/burnin-gpudirect-rdma .

RUN ldd /out/burnin-gpudirect-rdma > /out/wrapper-ldd.txt 2>&1 || true; \
    cat /out/wrapper-ldd.txt; \
    ! grep -qiE 'libcud(art|a)|libnv' /out/wrapper-ldd.txt

# ── final: no CUDA layers, non-root ───────────────────────────────────────────
FROM ${RUNTIME_IMAGE}

# libpci3 pulls in pci.ids, libudev1 and zlib1g; all are the Ubuntu archive's
# unmodified packages.
# Their copyright files are kept in /licenses before /usr/share/doc goes, with
# the GPL-2 text those files refer to.
RUN set -eu; \
    apt-get update; \
    apt-get install -y --no-install-recommends \
      libibverbs1 librdmacm1 libibumad3 ibverbs-providers libpci3; \
    mkdir -p /licenses; \
    cp /usr/share/doc/libpci3/copyright /licenses/libpci3-copyright; \
    cp /usr/share/doc/pci.ids/copyright /licenses/pci.ids-copyright; \
    cp /usr/share/common-licenses/GPL-2 /licenses/GPL-2; \
    rm -rf /var/lib/apt/lists/* /usr/share/doc /usr/share/man

COPY --from=perftest-build /out/usr/local/bin/ib_write_bw     /usr/local/bin/ib_write_bw
COPY --from=perftest-build /out/usr/local/bin/ib_send_lat     /usr/local/bin/ib_send_lat
COPY --from=perftest-build /out/usr/local/bin/gpudirect-probe /usr/local/bin/gpudirect-probe
COPY --from=perftest-build /out/licenses/ /licenses/
COPY --from=wrapper-build  /out/burnin-gpudirect-rdma /usr/local/bin/burnin-gpudirect-rdma

# THE GPL OBLIGATION, met from what was INSTALLED rather than asserted in prose:
# the exact libpci3 binary and source package versions, and where the complete
# corresponding source is, beside the licence texts kept above.
RUN set -eu; \
    pci="$(dpkg-query -W -f='${binary:Package} ${Version} (source package: ${source:Package} ${source:Version})' libpci3)"; \
    ids="$(dpkg-query -W -f='${binary:Package} ${Version} (source package: ${source:Package} ${source:Version})' pci.ids)"; \
    { echo "libpci (pciutils) is GPL-2.0-or-later. perftest's ib_write_bw and ib_send_lat link it"; \
      echo "dynamically; it is not compiled in, and this project's own code does not link it."; \
      echo "This image carries the Ubuntu archive's unmodified packages:"; \
      echo "  ${pci}"; \
      echo "  ${ids}   (pci.ids: GPL-2.0-or-later OR BSD-3-Clause)"; \
      echo "Their complete corresponding source is in the Ubuntu archive"; \
      echo "(apt-get source pciutils=<version>, or https://launchpad.net/ubuntu/+source/pciutils)."; \
      echo "Their copyright files are /licenses/libpci3-copyright and /licenses/pci.ids-copyright;"; \
      echo "the GPL-2 text they refer to is /licenses/GPL-2."; \
    } > /licenses/libpci-SOURCE.txt; \
    # Patterns, and only installed ("ii") rows: on 24.04 librdmacm1 is the
    # virtual name of librdmacm1t64, and a query by the virtual name prints no
    # version at all.
    dpkg-query -W -f='${db:Status-Abbrev} ${Package} ${Version}\n' \
        'libibverbs1*' 'librdmacm1*' 'libibumad3*' ibverbs-providers libpci3 pci.ids \
      | awk '$1 == "ii" { print $2, $3 }' > /licenses/RUNTIME-PACKAGES.txt; \
    test "$(wc -l < /licenses/RUNTIME-PACKAGES.txt)" -ge 6; \
    cat /licenses/libpci-SOURCE.txt /licenses/RUNTIME-PACKAGES.txt; \
    for f in perftest-COPYING perftest-LICENSE-CHOICE.txt libpci-SOURCE.txt RUNTIME-PACKAGES.txt \
             libpci3-copyright pci.ids-copyright GPL-2; do \
      test -s "/licenses/$f" || { echo "missing licence file $f" >&2; exit 1; }; \
    done; \
    for b in ib_write_bw ib_send_lat; do \
      if ldd "/usr/local/bin/$b" | grep -v 'libcuda' | grep -q 'not found'; then \
        echo "unresolved libraries for $b in the runtime stage:" >&2; ldd "/usr/local/bin/$b" >&2; exit 1; \
      fi; \
    done

# THE SHIPPING GUARD, as opposed to the linking one above: assert that the
# finished filesystem contains no NVIDIA library.  libcuda.so.1 must arrive from
# the host driver at runtime and must not be baked in.
RUN set -e; \
    found="$(find / -xdev \( -name 'libcuda*.so*' -o -name 'libnv*.so*' -o -name 'libcudart*' -o -name 'libnccl*' \) 2>/dev/null || true)"; \
    if [ -n "${found}" ]; then \
      echo "refusing to ship an NVIDIA library in a runner image:" >&2; echo "${found}" >&2; exit 1; \
    fi; \
    echo "no NVIDIA library in the image: OK"

# Without "compute", the NVIDIA Container Toolkit does not mount libcuda.so.1 and
# ib_write_bw --use_cuda cannot see the accelerator at all.
ENV NVIDIA_VISIBLE_DEVICES=all \
    NVIDIA_DRIVER_CAPABILITIES=compute,utility

USER 65532:65532
ENTRYPOINT ["/usr/local/bin/burnin-gpudirect-rdma"]

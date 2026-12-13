# Runner image for the "pcie-link-soak" TestKind on AMD accelerators (#942),
# selected per node via spec.runner.imagesByVendor ({vendor: amd}), never as a
# kind of its own. The same test as runners/pcie-link-soak, sharing its
# pcie_link.h byte for byte and the soak family's kmsg/ watch.
#
# PLATFORM: linux/amd64 ONLY, as every -rocm runner: ci.yml excludes the arm64
# leg and publish-runner.yml publishes amd64 alone.
#
# Licensing:
#   - our source        Apache-2.0   (pcie_link_soak_rocm.cc, pcie_link.h,
#                                     device_fold.h, kmsg/kmsg_watch.h,
#                                     kmsg/kernsig_table.h)
#   - third-party       none linked beyond the HIP runtime
#   - shipped runtime   MIT          (ROCm HIP runtime and its ROCm deps,
#                                     collected from the devel image)
#
# UNVERIFIED: not yet built with hipcc or run on AMD hardware. Do not publish
# a tag before both (docs/dev/new-testkind-playbook.md §9).
ARG ROCM_IMAGE=docker.io/rocm/dev-ubuntu-24.04:7.14.0-full@sha256:439edaa8f0c4be4a3728e528f87b8a2ea1f051f34cf10b27caa4bd94f562eda7
FROM ${ROCM_IMAGE} AS build

# No offload targets: the runner launches no kernel of its own. Every byte it
# moves is a hipMemcpyAsync on the DMA engines, which the runtime executes on any
# part it enumerates, so there is no code object a part could lack and nothing
# for check_offload.sh to find (as nccl-rocm's host code).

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

# rocm_targets is taken from runners/common as in every -rocm image, but this
# host-code build compiles no offload list and runs no check_offload.sh.
COPY pcie_link_soak_rocm.cc /src/
COPY --from=common rocm_targets /src/
COPY --from=common pcie_link.h device_fold.h amd_ras.h amd_health.h /src/
COPY --from=common kmsg/kmsg_watch.h kmsg/kernsig_table.h /src/kmsg/
RUN set -eu; \
    mkdir -p /out; cd /src; \
    /opt/rocm/bin/hipcc \
      -std=c++17 -O2 \
      -o /out/pcie-link-soak-rocm pcie_link_soak_rocm.cc

RUN LD_LIBRARY_PATH=/opt/rocm/lib ldd /out/pcie-link-soak-rocm | tee /out/ldd.txt \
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
    LD_LIBRARY_PATH=/opt/rocm/lib ldd /out/pcie-link-soak-rocm | awk '{print $3}' | \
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
FROM docker.io/library/ubuntu:24.10

# libnuma is a HIP dependency that comes from the DISTRO rather than from ROCm.
# No ROCm apt repository is configured: see the collection step above.
RUN apt-get update && apt-get install -y --no-install-recommends \
      libnuma1 ca-certificates \
  && rm -rf /var/lib/apt/lists/*

COPY --from=build /rocm-runtime/ /opt/rocm/lib/
ENV LD_LIBRARY_PATH=/opt/rocm/lib

COPY --from=build /out/pcie-link-soak-rocm /usr/local/bin/pcie-link-soak-rocm

RUN if ldd /usr/local/bin/pcie-link-soak-rocm | grep -q 'not found'; then \
      echo "ERROR: unresolved libraries in the runtime stage:" >&2; \
      ldd /usr/local/bin/pcie-link-soak-rocm >&2; \
      exit 1; \
    fi

USER 65532:65532
ENTRYPOINT ["/usr/local/bin/pcie-link-soak-rocm"]

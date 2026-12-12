# Runner image for the "p2p-link-soak" TestKind on AMD accelerators — selected
# per node via spec.runner.imagesByVendor ({vendor: amd}), never as a kind of
# its own.  It sustains GPU-to-GPU traffic over every XGMI/Infinity Fabric (or
# PCIe) peer link of the node for the whole duration budget, verifies every
# word that crosses, and judges each directed link.  See README.md.
#
# The engine (p2p_soak.h) is byte-identical with runners/p2p-link-soak;
# device_fold.h, gfx_offload.h, amd_health.h and kmsg/ are byte-identical
# copies of the ROCm soak family's.  runners/sharedsource_test.go and
# runners/thermal-soak/soak_contract_test.go fail if any copy drifts.
#
# PLATFORM: linux/amd64 ONLY, deliberately — the same reasoning as the other
# -rocm runners.  ci.yml excludes the arm64 leg and publish-runner.yml lists
# this runner as amd64-only.
#
# Licensing:
#   - our source        Apache-2.0   (p2p_link_soak_rocm.cc and every header here)
#   - third-party       none linked beyond the HIP runtime; no RCCL
#   - shipped runtime   MIT          (ROCm HIP runtime and its ROCm deps)
ARG ROCM_IMAGE=docker.io/rocm/dev-ubuntu-24.04:7.14.0-full@sha256:439edaa8f0c4be4a3728e528f87b8a2ea1f051f34cf10b27caa4bd94f562eda7
FROM ${ROCM_IMAGE} AS build

# The offload targets this image carries device code for: the shared
# rocm_targets list unless GPU_TARGETS overrides it. HIP has no JIT fallback,
# so a part absent from the list has no code here at all (and the runner
# refuses it before launching, see gfx_offload.h).
#
# XGMI is an Instinct feature (gfx90a, gfx942, gfx950); gfx1100 is RDNA3 for
# multi-GPU workstations (P2P over PCIe), and gfx1151 is carried because every
# -rocm image carries the one shared list.
#
#   gfx1151  Strix Halo / Ryzen AI Max
#   gfx1100  RDNA3 dGPU (7900 class)
#   gfx90a   Instinct MI210/MI250X
#   gfx942   Instinct MI300X/MI325X
#   gfx950   Instinct MI350X/MI355X
ARG GPU_TARGETS=""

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

COPY p2p_link_soak_rocm.cc xgmi_ras.h rocm_targets check_offload.sh /src/
COPY --from=common p2p_soak.h amd_ras.h amd_health.h gfx_offload.h device_fold.h /src/
COPY --from=common kmsg/kmsg_watch.h kmsg/kernsig_table.h /src/kmsg/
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
      -o /out/p2p-link-soak-rocm p2p_link_soak_rocm.cc; \
    sh check_offload.sh /out/p2p-link-soak-rocm ${targets}

RUN LD_LIBRARY_PATH=/opt/rocm/lib ldd /out/p2p-link-soak-rocm | tee /out/ldd.txt \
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
    LD_LIBRARY_PATH=/opt/rocm/lib ldd /out/p2p-link-soak-rocm | awk '{print $3}' | \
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
FROM docker.io/library/ubuntu:24.04

# libnuma is a HIP dependency that comes from the DISTRO rather than from ROCm.
# No ROCm apt repository is configured: see the collection step above.
RUN apt-get update && apt-get install -y --no-install-recommends \
      libnuma1 ca-certificates \
  && rm -rf /var/lib/apt/lists/*

COPY --from=build /rocm-runtime/ /opt/rocm/lib/
ENV LD_LIBRARY_PATH=/opt/rocm/lib

COPY --from=build /out/p2p-link-soak-rocm /usr/local/bin/p2p-link-soak-rocm

RUN if ldd /usr/local/bin/p2p-link-soak-rocm | grep -q 'not found'; then \
      echo "ERROR: unresolved libraries in the runtime stage:" >&2; \
      ldd /usr/local/bin/p2p-link-soak-rocm >&2; \
      exit 1; \
    fi

USER 65532:65532
ENTRYPOINT ["/usr/local/bin/p2p-link-soak-rocm"]

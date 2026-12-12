# Runner image for the "power-swing" TestKind on AMD accelerators — selected per
# node via spec.runner.imagesByVendor ({vendor: amd}), never as a kind of its
# own.  It alternates a heavy, correctness-checked SGEMM between "on" and "off"
# on a period and watches the seconds right after each ramp for a clock dip or a
# power spike — the signature of a power-delivery TRANSIENT a sustained soak is
# not aimed at catching.  See power_swing_rocm.cc and ../power-swing.
#
# The engine lives in soak_core_rocm.h, shared BYTE-IDENTICALLY with
# thermal-soak-rocm and gpu-burn-rocm; runners/sharedsource_test.go fails if the
# copies drift.  It is duplicated because each runner is its own Docker build
# context and COPY cannot reach outside it.
#
# PLATFORM: linux/amd64 ONLY, deliberately — same reasoning as the other -rocm
# runners.  ci.yml excludes the arm64 matrix leg and publish-runner.yml
# publishes amd64 alone for it (#319).
#
# Licensing:
#   - our source        Apache-2.0   (power_swing_rocm.cc, soak_core_rocm.h, gemm_index.h)
#   - third-party       none linked beyond the HIP runtime
#   - shipped runtime   MIT          (ROCm HIP runtime and its ROCm deps)
#
# Build from AMD's devel image rather than assembling ROCm from apt — the
# convention every NVIDIA runner here follows with nvcr.io/nvidia/cuda:*-devel,
# and the thing clockprobe-rocm's first two CI builds paid to learn.
ARG ROCM_IMAGE=docker.io/rocm/dev-ubuntu-24.04:7.14.0-full@sha256:439edaa8f0c4be4a3728e528f87b8a2ea1f051f34cf10b27caa4bd94f562eda7
FROM ${ROCM_IMAGE} AS build

# The offload targets this image carries device code for.  HIP has no JIT
# fallback, so a part absent from this list has no code here at all.
#
# Unlike compute-smoke-rocm this list INCLUDES CDNA: the load is a plain fp32
# SGEMM with no matrix-instruction dependency, so one image serves both tiers.
#
#   gfx1151  Strix Halo / Ryzen AI Max (the hardware this exists for)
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

COPY --from=common devlog.h /src/devlog.h
COPY power_swing_rocm.cc pulse_train_rocm.h rocm_targets check_offload.sh /src/
COPY --from=common soak_core_rocm.h gemm_index.h pulse_core.h rack_barrier.h device_fold.h device_handles.h gfx_offload.h hang_watch.h load_ramp.h hwmon_temp.h amd_health.h hwmon_labels.h vram_budget.h ecc_gate.h amd_ras.h /src/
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
      -o /out/power-swing-rocm power_swing_rocm.cc; \
    sh check_offload.sh /out/power-swing-rocm ${targets}

RUN LD_LIBRARY_PATH=/opt/rocm/lib ldd /out/power-swing-rocm | tee /out/ldd.txt \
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
    LD_LIBRARY_PATH=/opt/rocm/lib ldd /out/power-swing-rocm | awk '{print $3}' | \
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

COPY --from=build /out/power-swing-rocm /usr/local/bin/power-swing-rocm

# Written as `if grep; then fail; fi` rather than `grep && { …; exit 1; } || true`,
# where the `|| true` would catch the exit and pass the step with the fault intact.
RUN if ldd /usr/local/bin/power-swing-rocm | grep -q 'not found'; then \
      echo "ERROR: unresolved libraries in the runtime stage:" >&2; \
      ldd /usr/local/bin/power-swing-rocm >&2; \
      exit 1; \
    fi

USER 65532:65532
ENTRYPOINT ["/usr/local/bin/power-swing-rocm"]

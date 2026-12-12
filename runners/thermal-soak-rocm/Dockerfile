# Runner image for the "thermal-soak" TestKind on AMD accelerators — selected per
# node via spec.runner.imagesByVendor ({vendor: amd}), never as a kind of its
# own.  It holds a heavy, correctness-checked SGEMM on the part for the whole
# duration budget, sampling temperature, power and clocks from sysfs, and asks:
# does it stay at clock, and cool enough not to trip a protective throttle?
#
# The engine lives in soak_core_rocm.h, shared BYTE-IDENTICALLY with the other
# soak runner; runners/sharedsource_test.go fails if the two copies drift.  It
# is duplicated because each runner is its own Docker build context and COPY
# cannot reach outside it.
#
# PLATFORM: linux/amd64 ONLY, deliberately — same reasoning as the other -rocm
# runners.  ci.yml excludes the arm64 matrix leg; publish-runner.yml needs
# per-runner platform awareness before this is ever published (issue #319).
#
# Licensing:
#   - our source        Apache-2.0   (thermal_soak_rocm.cc, soak_core_rocm.h, hwmon_labels.h, thermal_ceiling.h)
#   - third-party       none linked beyond the HIP runtime
#   - shipped runtime   MIT          (ROCm HIP runtime and its ROCm deps)
#
# Build from AMD's devel image rather than assembling ROCm from apt — the
# convention every NVIDIA runner here follows with nvcr.io/nvidia/cuda:*-devel,
# and the thing clockprobe-rocm's first two CI builds paid to learn.
ARG ROCM_IMAGE=docker.io/rocm/dev-ubuntu-24.04:7.2.3-complete@sha256:ec1b59bf75ec1122e7a091c0be82301ba12458b038499ef96a5c115876bd78d2
FROM ${ROCM_IMAGE} AS build

# The offload targets this image carries device code for.  HIP has no JIT
# fallback, so a part absent from this list has no code here at all.
#
# Unlike compute-smoke-rocm this list INCLUDES CDNA: the load is a plain fp32
# SGEMM with no matrix-instruction dependency, so one image serves both tiers.
#
#   gfx1151  Strix Halo / Ryzen AI Max (the hardware this exists for)
#   gfx1100  RDNA3 dGPU (7900 class)
#   gfx942   Instinct MI300X/MI325X
ARG GPU_TARGETS="gfx1151 gfx1100 gfx942"

COPY devlog.h /src/devlog.h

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

COPY thermal_soak_rocm.cc soak_core_rocm.h device_fold.h device_handles.h gfx_offload.h load_ramp.h hwmon_temp.h amd_health.h amd_ras.h hwmon_labels.h thermal_ceiling.h vram_budget.h ecc_gate.h /src/
COPY kmsg/kmsg_watch.h kmsg/kernsig_table.h /src/kmsg/
RUN mkdir -p /out && cd /src && /opt/rocm/bin/hipcc \
      -std=c++17 -O3 \
      $(for t in ${GPU_TARGETS}; do printf -- '--offload-arch=%s ' "$t"; done) \
      -DBURNIN_BUILT_TARGETS="\"${GPU_TARGETS}\"" \
      -o /out/thermal-soak-rocm thermal_soak_rocm.cc

RUN ldd /out/thermal-soak-rocm | tee /out/ldd.txt \
    && grep -q libamdhip64 /out/ldd.txt \
    && ! grep -q 'not found' /out/ldd.txt

# ── final: the binary plus the MIT HIP runtime, nothing else ─────────────────
FROM docker.io/library/ubuntu:24.04@sha256:168a88cc61bdd95c8f871e3903d4e0a525e340c2b28a70dadd6d1503ecc7c391

ARG ROCM_VERSION=7.2.3
# Fingerprint of AMD's repository signing key (AMD MLSE DevOps), checked below
# against the key actually downloaded.  Changing it is a trust decision.
ARG ROCM_KEY_FPR=CA8BB4727A47B4D09B4EE8969386B48A1A693C5C
# The origin pin applies only to the ROCm package names (the closure of
# rocm-hip-runtime at the pinned ROCM_VERSION, plus the family prefixes).  A
# pin of `Package: *` at 1000 would let this repository replace ANY base-system
# package of the same name.
ARG ROCM_PIN_PACKAGES="rocm-* hip-* hsa-rocr* comgr rocminfo rocprofiler-* openmp-extras-*"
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
  # The origin pin: Ubuntu ships its own builds of ROCm package names, and the
  # runtime the binary loads must be the one it was compiled against.  See
  # clockprobe-rocm's README for the build this rule was learned from.
  && printf 'Package: %s\nPin: origin repo.radeon.com\nPin-Priority: 1000\n' "${ROCM_PIN_PACKAGES}" \
      > /etc/apt/preferences.d/rocm \
  && apt-get update && apt-get install -y --no-install-recommends \
      rocm-hip-runtime \
  && apt-get purge -y wget gnupg && apt-get autoremove -y \
  && rm -rf /var/lib/apt/lists/*

ENV LD_LIBRARY_PATH=/opt/rocm/lib

COPY --from=build /out/thermal-soak-rocm /usr/local/bin/thermal-soak-rocm

# Written as `if grep; then fail; fi` rather than `grep && { …; exit 1; } || true`,
# where the `|| true` would catch the exit and pass the step with the fault intact.
RUN if ldd /usr/local/bin/thermal-soak-rocm | grep -q 'not found'; then \
      echo "ERROR: unresolved libraries in the runtime stage:" >&2; \
      ldd /usr/local/bin/thermal-soak-rocm >&2; \
      exit 1; \
    fi

USER 65532:65532
ENTRYPOINT ["/usr/local/bin/thermal-soak-rocm"]

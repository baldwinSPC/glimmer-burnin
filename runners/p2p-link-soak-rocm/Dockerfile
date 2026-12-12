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
ARG ROCM_IMAGE=docker.io/rocm/dev-ubuntu-24.04:7.2.3-complete@sha256:ec1b59bf75ec1122e7a091c0be82301ba12458b038499ef96a5c115876bd78d2
FROM ${ROCM_IMAGE} AS build

# The offload targets this image carries device code for.  HIP has no JIT
# fallback, so a part absent from this list has no code here at all (and the
# runner refuses it before launching, see gfx_offload.h).
#
# XGMI is an Instinct feature, so the list leads with CDNA:
#   gfx942   Instinct MI300X/MI325X
#   gfx950   Instinct MI350X/MI355X
#   gfx90a   Instinct MI210/MI250X
#   gfx1100  RDNA3 dGPU (multi-GPU workstations: P2P over PCIe)
ARG GPU_TARGETS="gfx942 gfx950 gfx90a gfx1100"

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

COPY p2p_link_soak_rocm.cc p2p_soak.h xgmi_ras.h amd_health.h gfx_offload.h device_fold.h /src/
COPY kmsg/kmsg_watch.h kmsg/kernsig_table.h /src/kmsg/
RUN mkdir -p /out && cd /src && /opt/rocm/bin/hipcc \
      -std=c++17 -O3 \
      $(for t in ${GPU_TARGETS}; do printf -- '--offload-arch=%s ' "$t"; done) \
      -DBURNIN_BUILT_TARGETS="\"${GPU_TARGETS}\"" \
      -o /out/p2p-link-soak-rocm p2p_link_soak_rocm.cc

RUN ldd /out/p2p-link-soak-rocm | tee /out/ldd.txt \
    && grep -q libamdhip64 /out/ldd.txt \
    && ! grep -q 'not found' /out/ldd.txt

# ── final: the binary plus the MIT HIP runtime, nothing else ─────────────────
FROM docker.io/library/ubuntu:24.04@sha256:168a88cc61bdd95c8f871e3903d4e0a525e340c2b28a70dadd6d1503ecc7c391

ARG ROCM_VERSION=7.2.3
# Fingerprint of AMD's repository signing key (AMD MLSE DevOps), checked below
# against the key actually downloaded.  Changing it is a trust decision.
ARG ROCM_KEY_FPR=CA8BB4727A47B4D09B4EE8969386B48A1A693C5C
# The origin pin applies only to the ROCm package names; see gpu-burn-rocm.
ARG ROCM_PIN_PACKAGES="rocm-* hip-* hsa-rocr* comgr rocminfo rocprofiler-* openmp-extras-*"
RUN apt-get update && apt-get install -y --no-install-recommends \
      ca-certificates wget gnupg \
  && wget -qO /tmp/rocm.gpg.key https://repo.radeon.com/rocm/rocm.gpg.key \
  && gpg --dearmor < /tmp/rocm.gpg.key > /usr/share/keyrings/rocm.gpg \
  && rm -f /tmp/rocm.gpg.key \
  && keys="$(gpg --show-keys --with-colons /usr/share/keyrings/rocm.gpg)" \
  && [ "$(printf '%s\n' "${keys}" | grep -c '^pub:')" = 1 ] \
  && got="$(printf '%s\n' "${keys}" | awk -F: '/^fpr:/{print $10; exit}')" \
  && { [ "${got}" = "${ROCM_KEY_FPR}" ] || { \
         echo "refusing to build: repo.radeon.com key is ${got}, expected ${ROCM_KEY_FPR}" >&2; \
         exit 1; }; } \
  && echo "deb [arch=amd64 signed-by=/usr/share/keyrings/rocm.gpg] https://repo.radeon.com/rocm/apt/${ROCM_VERSION} noble main" \
      > /etc/apt/sources.list.d/rocm.list \
  && printf 'Package: %s\nPin: origin repo.radeon.com\nPin-Priority: 1000\n' "${ROCM_PIN_PACKAGES}" \
      > /etc/apt/preferences.d/rocm \
  && apt-get update && apt-get install -y --no-install-recommends \
      rocm-hip-runtime \
  && apt-get purge -y wget gnupg && apt-get autoremove -y \
  && rm -rf /var/lib/apt/lists/*

ENV LD_LIBRARY_PATH=/opt/rocm/lib

COPY --from=build /out/p2p-link-soak-rocm /usr/local/bin/p2p-link-soak-rocm

# Written as `if grep; then fail; fi` rather than `grep && { …; exit 1; } || true`,
# where the `|| true` would catch the exit and pass the step with the fault intact.
RUN if ldd /usr/local/bin/p2p-link-soak-rocm | grep -q 'not found'; then \
      echo "ERROR: unresolved libraries in the runtime stage:" >&2; \
      ldd /usr/local/bin/p2p-link-soak-rocm >&2; \
      exit 1; \
    fi

USER 65532:65532
ENTRYPOINT ["/usr/local/bin/p2p-link-soak-rocm"]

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
#   - shipped runtime   MIT          (ROCm HIP runtime and its ROCm deps)
#
# UNVERIFIED: not yet built with hipcc or run on AMD hardware. Do not publish
# a tag before both (docs/dev/new-testkind-playbook.md §9).
ARG ROCM_IMAGE=docker.io/rocm/dev-ubuntu-24.04:7.2.3-complete
FROM ${ROCM_IMAGE} AS build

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

# No offload targets: the runner has no device code. Every byte it moves is a
# hipMemcpyAsync, which the runtime's DMA engines execute on any part it
# enumerates, so there is no code object a part could lack.
COPY pcie_link_soak_rocm.cc pcie_link.h device_fold.h /src/
COPY kmsg/kmsg_watch.h kmsg/kernsig_table.h /src/kmsg/
RUN mkdir -p /out && cd /src && /opt/rocm/bin/hipcc \
      -std=c++17 -O2 \
      -o /out/pcie-link-soak-rocm pcie_link_soak_rocm.cc

RUN ldd /out/pcie-link-soak-rocm | tee /out/ldd.txt \
    && grep -q libamdhip64 /out/ldd.txt \
    && ! grep -q 'not found' /out/ldd.txt

# ── final: the binary plus the MIT HIP runtime, nothing else ─────────────────
FROM docker.io/library/ubuntu:24.04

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

COPY --from=build /out/pcie-link-soak-rocm /usr/local/bin/pcie-link-soak-rocm

RUN if ldd /usr/local/bin/pcie-link-soak-rocm | grep -q 'not found'; then \
      echo "ERROR: unresolved libraries in the runtime stage:" >&2; \
      ldd /usr/local/bin/pcie-link-soak-rocm >&2; \
      exit 1; \
    fi

USER 65532:65532
ENTRYPOINT ["/usr/local/bin/pcie-link-soak-rocm"]

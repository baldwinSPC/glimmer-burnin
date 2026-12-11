# Runner image for the "vram-pattern" TestKind on AMD accelerators (#649),
# selected per node via spec.runner.imagesByVendor ({vendor: amd}), never as a
# kind of its own. The same test as runners/vram-pattern, sharing its
# vram_pattern.h and vram_budget.h byte for byte.
#
# PLATFORM: linux/amd64 ONLY, as every -rocm runner: ci.yml excludes the arm64
# leg and publish-runner.yml publishes amd64 alone.
#
# Licensing:
#   - our source        Apache-2.0   (vram_pattern_rocm.cc, vram_pattern.h,
#                                     vram_budget.h, device_fold.h, gfx_offload.h)
#   - third-party       none linked beyond the HIP runtime
#   - shipped runtime   MIT          (ROCm HIP runtime and its ROCm deps)
#
# UNVERIFIED: not yet built with hipcc or run on AMD hardware. Do not publish
# a tag before both (docs/dev/new-testkind-playbook.md §9).
ARG ROCM_IMAGE=docker.io/rocm/dev-ubuntu-24.04:7.2.3-complete
FROM ${ROCM_IMAGE} AS build

# The offload targets this image carries device code for. HIP has no JIT
# fallback, so a part absent from this list is refused before any launch
# (gfx_offload.h). Discrete parts only: an APU (gfx1151) has no device memory
# of its own and the runner declares a skip on one before asking.
#
#   gfx942   Instinct MI300X/MI325X
#   gfx950   Instinct MI350X/MI355X
#   gfx90a   Instinct MI210/MI250X
#   gfx1100  RDNA3 dGPU (7900 class)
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

COPY vram_pattern_rocm.cc vram_pattern.h vram_budget.h device_fold.h gfx_offload.h /src/
RUN mkdir -p /out && cd /src && /opt/rocm/bin/hipcc \
      -std=c++17 -O3 \
      $(for t in ${GPU_TARGETS}; do printf -- '--offload-arch=%s ' "$t"; done) \
      -DBURNIN_BUILT_TARGETS="\"${GPU_TARGETS}\"" \
      -o /out/vram-pattern-rocm vram_pattern_rocm.cc

RUN ldd /out/vram-pattern-rocm | tee /out/ldd.txt \
    && grep -q libamdhip64 /out/ldd.txt \
    && ! grep -q 'not found' /out/ldd.txt

# ── final: the binary plus the MIT HIP runtime, nothing else ─────────────────
FROM docker.io/library/ubuntu:24.04

ARG ROCM_VERSION=7.2.3
RUN apt-get update && apt-get install -y --no-install-recommends \
      ca-certificates wget gnupg \
  && wget -qO- https://repo.radeon.com/rocm/rocm.gpg.key \
      | gpg --dearmor > /usr/share/keyrings/rocm.gpg \
  && echo "deb [arch=amd64 signed-by=/usr/share/keyrings/rocm.gpg] https://repo.radeon.com/rocm/apt/${ROCM_VERSION} noble main" \
      > /etc/apt/sources.list.d/rocm.list \
  # The origin pin, as in memory-bw-rocm: the runtime must be the one the
  # binary was compiled against, not Ubuntu's build of the same name.
  && printf 'Package: *\nPin: origin repo.radeon.com\nPin-Priority: 1000\n' \
      > /etc/apt/preferences.d/rocm \
  && apt-get update && apt-get install -y --no-install-recommends \
      rocm-hip-runtime \
  && apt-get purge -y wget gnupg && apt-get autoremove -y \
  && rm -rf /var/lib/apt/lists/*

ENV LD_LIBRARY_PATH=/opt/rocm/lib

COPY --from=build /out/vram-pattern-rocm /usr/local/bin/vram-pattern-rocm

RUN if ldd /usr/local/bin/vram-pattern-rocm | grep -q 'not found'; then \
      echo "ERROR: unresolved libraries in the runtime stage:" >&2; \
      ldd /usr/local/bin/vram-pattern-rocm >&2; \
      exit 1; \
    fi

USER 65532:65532
ENTRYPOINT ["/usr/local/bin/vram-pattern-rocm"]

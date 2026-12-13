# Runner image for the "clockprobe" TestKind on AMD accelerators — selected per
# node via spec.runner.imagesByVendor ({vendor: amd}), never as a kind of its
# own.  It holds a known, steady, clock-bound load and asserts the accelerator
# actually SUSTAINS the top of its own DPM ladder; the fault it exists to catch
# is the amdgpu idle-clock lock (ROCm issue #5750), where a part reports busy
# and healthy while pinned at the bottom of the ladder.
#
# PLATFORM: linux/amd64 ONLY, deliberately.  AMD publishes the ROCm toolchain
# and its container images for amd64 alone — and every AMD accelerator host
# this image could measure (Strix Halo APUs, Instinct) is amd64, so an arm64
# leg would build an image for a machine that does not exist.  ci.yml excludes
# the arm64 matrix leg for this runner; publish-runner.yml's two-platform
# assertion must grow the same awareness before this runner is ever published.
#
# Licensing note — unlike the NVIDIA runners, the final image SHIPS its
# accelerator runtime: the ROCm/HIP userspace is MIT-licensed, so carrying
# libamdhip64 and its dependencies is compatible with this repository's
# permissive-only rule.  What the image does NOT carry is the kernel driver;
# /dev/kfd and /dev/dri arrive from the host via the device plugin.
#   - our source        Apache-2.0   (clockprobe_rocm.cc, sysfs_clocks.h)
#   - shipped runtime   MIT          (ROCm HIP runtime and its ROCm deps)
#   - third-party       none linked beyond the HIP runtime

# AMD's own devel image, matching how every NVIDIA runner here builds against
# nvcr.io/nvidia/cuda:*-devel rather than assembling a toolchain from apt.  The
# first two builds of this image did assemble it, and both failed in ways that
# are entirely about package archaeology rather than about this runner: Ubuntu
# noble/universe shadowed AMD's hipcc with its own 5.7.1 build, and once that
# was pinned away the hand-picked package set still lacked what amdgcn-link
# needs to link device code.  A vendor devel image is the shape of dependency
# this project already trusts, and it is one pinned artifact instead of a
# resolution that can drift under us.
#
# 7.2.3, not 6.4.4 (#531). This pinned 6.4.4 "until the hardware pass can
# measure both", and the pass settled it: on a Strix Halo running kernel
# 6.18.44 with host ROCm 7.14, every image built on 6.4.4 found the device and
# selected its gfx1151 code object, then failed to finalise it
# (HSA_STATUS_ERROR_OUT_OF_RESOURCES). 7.2.x is the userland other workloads
# already run on that host. The five apt-installed -rocm runners share this
# pin; nccl-rocm needs 7.12+ for RCCL and copies its runtime instead.
ARG ROCM_IMAGE=docker.io/rocm/dev-ubuntu-24.04:7.14.0-full@sha256:439edaa8f0c4be4a3728e528f87b8a2ea1f051f34cf10b27caa4bd94f562eda7
FROM ${ROCM_IMAGE} AS build

# The offload targets this image carries device code for.  HIP has no PTX-style
# JIT fallback: a part whose gfx target is not in this list gets NO code from
# this image and HIP reports it unusable, which the runner reports as an Error
# (hardware unjudged) — never a Skip and never a Fail.
#
#   gfx1151  Strix Halo / Ryzen AI Max (the hardware this variant exists for)
#   gfx1100  RDNA3 dGPUs (7900 class), the nearest common desktop part
#   gfx90a   Instinct MI210/MI250X
#   gfx942   Instinct MI300X/MI325X
#   gfx950   Instinct MI350X/MI355X
#
# Trim or extend for your fleet; a single --offload-arch=gfx1151 also works.
ARG GPU_TARGETS=""

# Assert the compiler is the ROCm one BEFORE compiling with it, so a relocated
# or substituted toolchain fails here — naming what it found — instead of at
# the compile step with a bare "not found", or worse, succeeding against a
# distro HIP whose runtime does not match the one the final stage ships.
RUN set -eu; \
    hipcc=/opt/rocm/bin/hipcc; \
    if [ ! -x "$hipcc" ]; then \
      echo "ERROR: $hipcc is missing. \`command -v hipcc\` resolves to: $(command -v hipcc || echo none)." >&2; \
      echo "A hipcc outside /opt/rocm means this base image is not the ROCm devel image it claims to be." >&2; \
      exit 1; \
    fi; \
    "$hipcc" --version; \
    "$hipcc" --version | grep -qi 'rocm\|AMD clang' || { \
      echo "ERROR: $hipcc does not identify as a ROCm/AMD compiler; refusing to build device code with it." >&2; \
      exit 1; \
    }

COPY clockprobe_rocm.cc sysfs_clocks.h /src/
COPY --from=common rocm_targets check_offload.sh /src/
COPY --from=common device_fold.h gfx_offload.h spec_check.h hwcatalog_gen.h hwmon_temp.h amd_health.h amd_ras.h /src/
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
      -o /out/clockprobe-rocm clockprobe_rocm.cc; \
    sh check_offload.sh /out/clockprobe-rocm ${targets}

# Record what the shipped binary actually links, and assert the one dependency
# that decides whether the final stage is complete: libamdhip64.  The runtime
# stage installs rocm-hip-runtime for exactly this, and an image that reached a
# node without it would fail at exec — read as an infrastructure fault on the
# hardware rather than as the packaging mistake it is.
RUN LD_LIBRARY_PATH=/opt/rocm/lib ldd /out/clockprobe-rocm | tee /out/ldd.txt \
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
    LD_LIBRARY_PATH=/opt/rocm/lib ldd /out/clockprobe-rocm | awk '{print $3}' | \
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
# NOT the devel image: it carries the whole toolchain and the math libraries,
# none of which a probe needs on a node.
FROM docker.io/library/ubuntu:24.04@sha256:168a88cc61bdd95c8f871e3903d4e0a525e340c2b28a70dadd6d1503ecc7c391

# libnuma is a HIP dependency that comes from the DISTRO rather than from ROCm.
# No ROCm apt repository is configured: see the collection step above.
RUN apt-get update && apt-get install -y --no-install-recommends \
      libnuma1 ca-certificates \
  && rm -rf /var/lib/apt/lists/*

COPY --from=build /rocm-runtime/ /opt/rocm/lib/
ENV LD_LIBRARY_PATH=/opt/rocm/lib

COPY --from=build /out/clockprobe-rocm /usr/local/bin/clockprobe-rocm

# The runtime stage is assembled separately from the build stage, so assert the
# binary it will actually execute resolves every library HERE.  Without this a
# packaging gap surfaces on a node as an exec failure, which the operator
# records as an infrastructure Error against hardware that was never measured.
#
# Written as `if grep; then fail; fi` rather than `grep && { …; exit 1; } || true`
# on purpose: in the latter, the `|| true` catches the failure of the `&&`
# branch — including the `exit 1` — and the step passes with the fault intact.
# That masked-status shape is a recurring bug class in this project.
RUN if ldd /usr/local/bin/clockprobe-rocm | grep -q 'not found'; then \
      echo "ERROR: unresolved libraries in the runtime stage:" >&2; \
      ldd /usr/local/bin/clockprobe-rocm >&2; \
      exit 1; \
    fi

USER 65532:65532
ENTRYPOINT ["/usr/local/bin/clockprobe-rocm"]

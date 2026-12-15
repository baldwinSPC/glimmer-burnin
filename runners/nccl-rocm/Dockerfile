# Runner image for the "nccl" TestKind on AMD accelerators — selected per node
# via spec.runner.imagesByVendor ({vendor: amd}), never as a kind of its own.
# It runs an N-rank RCCL collective across the fabric and reports bus bandwidth,
# the same measurand the NVIDIA image reports under the same metric name.
#
# ── ONE ROCm LINE FOR EVERY -rocm IMAGE ──────────────────────────────────────
#
# All six -rocm runners build on the same release (7.14.0), because RCCL did not
# support gfx1151 until rocm-systems PR #3415 (merged 2026-02-26), first shipped
# in ROCm 7.12, and the rocm-7.2.x line is a MAINTENANCE BRANCH that never
# received the fix: "ROCm 7.x" is not a sufficient floor and 7.2.4 would build an
# image whose RCCL has no kernels for the target.  The other five used to pin
# 7.2.3 and install their runtime from apt, which tops out at 7.2.4; they now
# collect it from the devel image the way this one does.  7.14 also supports
# every Instinct target in rocm_targets (gfx90a, gfx942, gfx950).
#
# What was missing before that PR, and why an unpatched build cannot simply be
# coaxed into working: gfx1151 absent from RCCL's DEFAULT_GPUS, missing
# __gfx1151__ guards, no tuning-table entry, a link failure on ncclSymkMask,
# and — the one worth naming — a segfault in the very code path meant to REJECT
# an unsupported architecture.
#
# The build asserts the property below rather than trusting this comment to stay
# true through a bump, and runners/rocm_targets_test.go holds the six on one tag.
ARG ROCM_IMAGE=docker.io/rocm/dev-ubuntu-24.04:7.14.0-full@sha256:439edaa8f0c4be4a3728e528f87b8a2ea1f051f34cf10b27caa4bd94f562eda7
FROM ${ROCM_IMAGE} AS build

#   gfx1151  Strix Halo / Ryzen AI Max (the hardware this exists for)
#   gfx1100  RDNA3 dGPU (7900 class)
#   gfx90a   Instinct MI210/MI250X
#   gfx942   Instinct MI300X/MI325X
#   gfx950   Instinct MI350X/MI355X
#
# Empty means the shared list in rocm_targets (one copy, in runners/common,
# taken by every -rocm runner with COPY --from=common).
ARG GPU_TARGETS=""

COPY --from=common rocm_targets /src/

# Assert the toolchain, and then assert THE PROPERTY THIS RUNNER DEPENDS ON:
# that the RCCL in this image actually carries device code for every target we
# are about to compile for.
#
# The first version of this check read /opt/rocm/.info/version and compared it
# against a 7.12 floor. It failed closed on the 7.14 image — that file does not
# exist there — which was the right behaviour for an unreadable version but the
# wrong question to be asking. A version number is a PROXY for gfx1151 support;
# the bundled code objects ARE gfx1151 support. Asserting the proxy would also
# have gone silently wrong the other way, since AMD backports across lines that
# do not sort the way a floor comparison assumes (the rocm-7.2.x line is newer
# than 7.0 and still lacks the fix entirely).
#
# So: grep the library for each target's own name. The code objects RCCL bundles
# carry their arch strings, so a target with no kernels leaves no mark. This is
# the same discipline the rest of this repository applies to shell — assert the
# effect, not the invocation.
RUN set -eu; \
    hipcc=/opt/rocm/bin/hipcc; \
    [ -x "$hipcc" ] || { echo "ERROR: $hipcc missing; not a ROCm devel image." >&2; exit 1; }; \
    "$hipcc" --version | grep -qi 'rocm\|AMD clang' || { \
      echo "ERROR: $hipcc does not identify as a ROCm/AMD compiler." >&2; exit 1; }; \
    [ -f /opt/rocm/include/rccl/rccl.h ] || [ -f /opt/rocm/include/rccl.h ] || { \
      echo "ERROR: RCCL headers are absent from this base image; install rccl-dev." >&2; exit 1; }; \
    rccl=""; \
    for cand in /opt/rocm/lib/librccl.so /opt/rocm/lib/librccl.so.1 /opt/rocm/lib/librccl.so.*; do \
      if [ -f "$cand" ]; then rccl="$cand"; break; fi; \
    done; \
    [ -n "$rccl" ] || { echo "ERROR: no librccl.so found under /opt/rocm/lib." >&2; exit 1; }; \
    echo "RCCL library: $rccl"; \
    "$hipcc" --version | head -2; \
    targets="${GPU_TARGETS:-$(grep -v '^[[:space:]]*#' /src/rocm_targets | xargs)}"; \
    [ -n "$targets" ] || { echo "ERROR: no offload targets selected." >&2; exit 1; }; \
    for t in ${targets}; do \
      if grep -aq "$t" "$rccl"; then \
        echo "  RCCL carries code for $t: OK"; \
      else \
        echo "ERROR: $rccl carries no device code for $t." >&2; \
        echo "RCCL gained gfx1151 in rocm-systems PR #3415, first shipped in ROCm 7.12." >&2; \
        echo "NOTE: the rocm-7.2.x line never received it, and AMD's apt repository" >&2; \
        echo "tops out at 7.2.4 — only a 7.12+ CONTAINER IMAGE carries this." >&2; \
        exit 1; \
      fi; \
    done

COPY rccl_pair.cc collective_bw.h rccl_transport.h fabric_counters.h /src/
COPY --from=common device_fold.h gfx_offload.h amd_health.h amd_ras.h /src/
COPY --from=common collective/collective.h /src/collective/
# rccl_pair is host code: it launches no kernel of its own, so there is no
# offload list to compile or check here (no --offload-arch, no check_offload.sh).
# The device code that matters is RCCL's, asserted per target above;
# BURNIN_BUILT_TARGETS stays the RCCL-checked list for the arch refusal.
RUN set -eu; \
    mkdir -p /out; cd /src; \
    targets="${GPU_TARGETS:-$(grep -v '^[[:space:]]*#' rocm_targets | xargs)}"; \
    /opt/rocm/bin/hipcc \
      -std=c++17 -O3 \
      -DBURNIN_BUILT_TARGETS="\"${targets}\"" \
      -o /out/rccl_pair rccl_pair.cc -lrccl

# LD_LIBRARY_PATH is REQUIRED here, not decoration. The devel image does not
# put /opt/rocm/lib on the default search path, so a bare `ldd` reports
# librccl and libamdhip64 as "not found" on a binary that linked against them
# perfectly well — and the collection step below, which reads field 3 of this
# same output, would then read the word "found" and quietly collect NOTHING.
# The runtime image would ship with no ROCm libraries at all.
RUN LD_LIBRARY_PATH=/opt/rocm/lib ldd /out/rccl_pair | tee /out/ldd.txt \
    && grep -q librccl /out/ldd.txt \
    && grep -q libamdhip64 /out/ldd.txt \
    && ! grep -q 'not found' /out/ldd.txt

# ── collect the ROCm runtime, because APT CANNOT SUPPLY IT ───────────────────
#
# Every other -rocm runner installs its runtime from repo.radeon.com.  This one
# cannot, and the reason is the whole point of this runner: AMD's APT REPOSITORY
# TOPS OUT AT 7.2.4 — there is no 7.12, 7.13 or 7.14 published there at all, and
# `apt/latest` IS 7.2.4.  Since 7.2.x is precisely the maintenance line that
# never received the gfx1151 RCCL fix, apt can only ever supply an RCCL with no
# kernels for this hardware.  The container images are a dozen minor versions
# ahead of the package repository.
#
# So the libraries come from the devel image that compiled the binary, which
# also guarantees the runtime is the exact build the link was resolved against.
# The NVIDIA runner reaches the same destination by a different road: it builds
# NCCL from source and links it statically, leaving no vendor .so in its image.
# HIP has no comparable static path, so the closure is copied instead.
#
# `ldd` gives the full TRANSITIVE closure of linked libraries.  What it cannot
# show is anything dlopen'd at runtime, so the known HIP companions are copied
# explicitly when present — and the runtime stage still asserts that nothing is
# unresolved.  A dlopen that fails despite this would surface as a clear ROCm
# error rather than a silent wrong answer; the hardware pass (issue #320) is
# where that gets confirmed.
RUN set -eu; \
    mkdir -p /rocm-runtime; \
    LD_LIBRARY_PATH=/opt/rocm/lib ldd /out/rccl_pair | awk '{print $3}' | \
      grep -E '^/opt/rocm' | while read -r lib; do \
      cp -L "$lib" /rocm-runtime/; \
    done; \
    for extra in libhsakmt.so.1 libamd_comgr.so.3 librocprofiler-register.so.0 \
                 libhsa-runtime64.so.1 librccl.so.1; do \
      if [ -f "/opt/rocm/lib/$extra" ]; then cp -L "/opt/rocm/lib/$extra" /rocm-runtime/; fi; \
    done; \
    ls -la /rocm-runtime; \
    n=$(find /rocm-runtime -name '*.so*' | wc -l); \
    echo "collected $n ROCm libraries"; \
    if [ "$n" -lt 2 ]; then \
      echo "ERROR: collected $n ROCm libraries, which cannot be right." >&2; \
      echo "The ldd above resolved nothing under /opt/rocm — check LD_LIBRARY_PATH." >&2; \
      exit 1; \
    fi

# RCCL is BSD-3-Clause (NVIDIA 2015-2020, AMD modifications 2019-2026), and the
# final image ships librccl, so its licence text ships with it (BSD-3 clause 2:
# binary redistributions reproduce the notice), as the NVIDIA nccl image ships
# NCCL's. This used to print a warning and carry on, and it grepped for the
# word "BSD", which the three-clause text does not contain. It now fails the
# build unless a licence file carrying the BSD-3 clauses is found, the same
# test hpl-mxp-rocm applies to its BSD sources.
RUN set -eu; mkdir -p /out/licenses; found=""; \
    for f in $(find /opt/rocm/ /opt/rocm*/share /usr/share/doc -ipath '*rccl*' -iname 'LICENSE*' -type f 2>/dev/null | sort -u); do \
      if grep -q "Redistribution and use in source and binary forms" "$f" \
         && grep -q "Neither the name of" "$f"; then found="$f"; break; fi; \
    done; \
    if [ -z "$found" ]; then \
      echo "ERROR: no RCCL licence file with the BSD-3 clauses under /opt/rocm or /usr/share/doc." >&2; \
      find / -xdev -ipath '*rccl*' -iname 'LICENSE*' 2>/dev/null >&2 || true; \
      exit 1; \
    fi; \
    echo "RCCL licence at $found carries the BSD-3 clauses: OK"; \
    cp "$found" /out/licenses/rccl-LICENSE.txt

# ── final: the binary plus exactly the ROCm libraries it resolves ────────────
FROM ubuntu:24.04@sha256:168a88cc61bdd95c8f871e3903d4e0a525e340c2b28a70dadd6d1503ecc7c391

# libnuma is a HIP dependency that comes from the DISTRO rather than from ROCm.
# No ROCm apt repository is configured at all — see the collection step above
# for why there would be no point.
#
# rdma-core (libibverbs1, librdmacm1, ibverbs-providers) is dual GPL-2.0 OR
# BSD, consumed under the BSD option, as in the NVIDIA nccl image. RCCL
# dlopen()s libibverbs for its IB/RoCE transport (BURNIN_NCCL_TRANSPORT=rdma);
# without the providers the HCAs are invisible to it. It is not linked, so ldd
# below never sees it — the runner's own pre-flight dlopens it and refuses rdma
# with exit 3 if it does not load. The socket transport never touches it.
RUN apt-get update && apt-get install -y --no-install-recommends \
      libnuma1 ca-certificates libibverbs1 librdmacm1 ibverbs-providers \
  && rm -rf /var/lib/apt/lists/*

COPY --from=build /rocm-runtime/ /opt/rocm/lib/
ENV LD_LIBRARY_PATH=/opt/rocm/lib

COPY --from=build /out/rccl_pair /usr/local/bin/rccl_pair
COPY --from=build /out/licenses/ /licenses/

# Written as `if grep; then fail; fi` rather than `grep && { ...; exit 1; } || true`,
# where the `|| true` would catch the exit and pass the step with the fault intact.
RUN if ldd /usr/local/bin/rccl_pair | grep -q 'not found'; then \
      echo "ERROR: unresolved libraries in the runtime stage:" >&2; \
      ldd /usr/local/bin/rccl_pair >&2; \
      exit 1; \
    fi

USER 65532:65532
ENTRYPOINT ["/usr/local/bin/rccl_pair"]

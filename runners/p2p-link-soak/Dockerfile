# Runner image for the "p2p-link-soak" TestKind on NVIDIA: sustain GPU-to-GPU
# traffic over every peer link of the node (NVLink, or P2P over a PCIe switch)
# for the whole duration budget, verify every word that crosses, and judge each
# directed link.  See README.md for what a pass claims.
#
# The engine (p2p_soak.h) is shared with runners/p2p-link-soak-rocm, and
# device_fold.h, nvml_dynamic.h and kmsg/ with the soak family: one copy each, in
# runners/common, taken with COPY --from=common (#693). nvlink_health.h, the
# per-link NVLink reader, lives there too so any NVIDIA runner can take it.
#
# Licensing summary for this image:
#   - our source        Apache-2.0   (p2p_link_soak.cu and every header here)
#   - third-party       none.  The copies are cudaMemcpyPeerAsync on the copy
#                       engines and the verify is our own kernel: no cuBLAS,
#                       no NCCL, no NVIDIA redistributable of any kind.
#
# NVML (for the NVLink state, speed and error counters) is resolved at RUNTIME with dlopen, never
# linked; see nvml_dynamic.h for why.

ARG CUDA_IMAGE=nvcr.io/nvidia/cuda:13.0.1-devel-ubuntu24.04@sha256:7d2f6a8c2071d911524f95061a0db363e24d27aa51ec831fcccf9e76eb72bc92
FROM ${CUDA_IMAGE} AS build

# Arch policy: the soak family's list, for the soak family's reason.  The claim
# here is about the LINK, not about which instructions ran — the device code
# is a pattern fill and a compare — so real cubins for the datacentre parts
# plus PTX for anything newer.  sm_100 is the one that matters most here: it is
# B200/B300/GB200/GB300, the NVLink parts this kind exists for, and
# compute_121 PTX cannot JIT down onto CC 10.x.
#
#   sm_80   CC 8.0 – 8.9   A100 (NVLink 3), A10/A40, L4/L40S
#   sm_90   CC 9.0         H100, H200, GH200 (NVLink 4)
#   sm_100  CC 10.0 – 10.x B200, B300, GB200, GB300 (NVLink 5)
#   sm_120  CC 12.0        RTX PRO 6000 Blackwell (P2P over PCIe)
#   sm_121  CC 12.1        GB10
#   PTX     CC >= 12.1     JIT fallback for anything newer
ARG CUDA_ARCH_FLAGS="-gencode arch=compute_80,code=sm_80 \
-gencode arch=compute_90,code=sm_90 \
-gencode arch=compute_100,code=sm_100 \
-gencode arch=compute_120,code=sm_120 \
-gencode arch=compute_121,code=sm_121 \
-gencode arch=compute_121,code=compute_121"

COPY p2p_link_soak.cu /src/
COPY --from=common p2p_soak.h nvml_dynamic.h nvlink_health.h device_fold.h /src/
COPY --from=common kmsg/kmsg_watch.h kmsg/kernsig_table.h /src/kmsg/

# -cudart static is nvcc's default on Linux but stated explicitly so the intent
# survives a toolchain change.  -static-libstdc++/-static-libgcc go through
# -Xcompiler; passed bare, nvcc fails outright.  No -ldl: dlopen is in glibc.
RUN mkdir -p /out && /usr/local/cuda/bin/nvcc \
      -std=c++17 -O3 ${CUDA_ARCH_FLAGS} \
      -cudart static -Xcompiler -static-libstdc++ -Xcompiler -static-libgcc \
      -I /src \
      -o /out/p2p_link_soak /src/p2p_link_soak.cu

# The image must carry device code for every part in the catalog; which sm_*
# targets a build really has is otherwise checked by nobody.  The target list
# lives in assert-cuda-arch.sh, shared byte for byte by every CUDA runner.
COPY --from=common assert-cuda-arch.sh /assert-cuda-arch.sh
RUN sh /assert-cuda-arch.sh /out/p2p_link_soak

# Fail the build rather than ship an image that silently drags in an NVIDIA .so.
# libcublas and libnccl are in the pattern on purpose: they are what a future
# edit of a GPU-to-GPU runner is most likely to reach for.
RUN ldd /out/p2p_link_soak | tee /out/ldd.txt \
    && ! grep -qiE 'libcud(art|a)|libcublas|libnccl|libnv' /out/ldd.txt

# ── final: no NVIDIA layers ───────────────────────────────────────────────────
# cc-debian13 carries a glibc at least as new as the ubuntu24.04 build stage.
FROM gcr.io/distroless/cc-debian13@sha256:d3060f1f46d2e4b2e11b5dfc1244df4402ec9f3e3cc2ecca5eae6bd1ee76890a

# "compute" mounts libcuda.so.1 so the binary can see the GPUs at all;
# "utility" mounts libnvidia-ml.so.1, without which the NVLink figures are
# omitted (and a gate on them fails closed).
ENV NVIDIA_VISIBLE_DEVICES=all \
    NVIDIA_DRIVER_CAPABILITIES=compute,utility

COPY --from=build /out/p2p_link_soak /usr/local/bin/p2p_link_soak
USER 65532:65532
ENTRYPOINT ["/usr/local/bin/p2p_link_soak"]

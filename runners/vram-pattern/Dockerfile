# Runner image for the "vram-pattern" TestKind: write walking-ones,
# walking-zeros, checkerboard, address-in-address, seeded random and a
# retention pattern over (nearly) all of each accelerator's free memory, and
# read every word back on the device (#649).
#
# Licensing summary for this image:
#   - our source        Apache-2.0   (vram_pattern.cu, vram_pattern.h,
#                                     vram_budget.h, device_fold.h)
#   - third-party       none.  No NVIDIA redistributable of any kind; the
#                       CUDA runtime is linked statically and libcuda.so.1 is
#                       injected from the host driver at run time.
#
# UNVERIFIED: this Dockerfile and its kernel have not yet been built or run on
# real hardware. Do not publish a tag before both have happened — see
# docs/dev/new-testkind-playbook.md §9.

ARG CUDA_IMAGE=nvcr.io/nvidia/cuda:13.0.1-devel-ubuntu24.04
FROM ${CUDA_IMAGE} AS build

# Arch policy: gpu-burn's, for gpu-burn's reason. A memory pattern test claims
# nothing about an instruction path — PTX JIT compiles these loads and stores
# one-to-one — and a memory fault is a fleet-wide concern, so the image carries
# real cubins for the common datacentre parts plus a PTX fallback for anything
# newer. Override CUDA_ARCH_FLAGS to trim it for your fleet.
#
#   sm_80   CC 8.0 – 8.9   A100, A10/A40, L4/L40S, RTX 6000 Ada
#   sm_90   CC 9.0         H100, H200, GH200
#   sm_100  CC 10.0 – 10.x B200, B300, GB200, GB300
#   sm_120  CC 12.0        RTX PRO 6000 Blackwell
#   sm_121  CC 12.1        GB10 (integrated: the runner declares a skip there)
#   PTX     CC >= 12.1     JIT fallback for anything newer
ARG CUDA_ARCH_FLAGS="-gencode arch=compute_80,code=sm_80 \
-gencode arch=compute_90,code=sm_90 \
-gencode arch=compute_100,code=sm_100 \
-gencode arch=compute_120,code=sm_120 \
-gencode arch=compute_121,code=sm_121 \
-gencode arch=compute_121,code=compute_121"

COPY vram_pattern.cu /src/
COPY --from=common vram_pattern.h vram_budget.h device_fold.h mem_health.h ecc_gate.h nvml_dynamic.h /src/
COPY --from=common kmsg/kmsg_watch.h kmsg/kernsig_table.h /src/kmsg/

# The same static-link posture as gpu-burn: -cudart static, and libstdc++ and
# libgcc linked in through -Xcompiler so only glibc is left. std::thread needs
# nothing extra: libpthread is part of libc on glibc >= 2.34.
RUN mkdir -p /out && /usr/local/cuda/bin/nvcc \
      -std=c++17 -O3 ${CUDA_ARCH_FLAGS} \
      -cudart static -Xcompiler -static-libstdc++ -Xcompiler -static-libgcc \
      -I /src \
      -o /out/vram_pattern /src/vram_pattern.cu

# The image must carry device code for every part in the catalog; which sm_*
# targets a build really has is otherwise checked by nobody.  The target list
# lives in assert-cuda-arch.sh, shared byte for byte by every CUDA runner.
COPY --from=common assert-cuda-arch.sh /assert-cuda-arch.sh
RUN sh /assert-cuda-arch.sh /out/vram_pattern

# Fail the build rather than ship an image that drags in an NVIDIA .so.
RUN ldd /out/vram_pattern | tee /out/ldd.txt \
    && ! grep -qiE 'libcud(art|a)|libcublas|libnv' /out/ldd.txt

# ── final: no NVIDIA layers ───────────────────────────────────────────────────
FROM gcr.io/distroless/cc-debian13

# "compute" mounts libcuda.so.1; "utility" mounts libnvidia-ml.so.1, which
# mem_health.h dlopens for the ECC, row-remap and PCIe link reads (#952).
ENV NVIDIA_VISIBLE_DEVICES=all \
    NVIDIA_DRIVER_CAPABILITIES=compute,utility

COPY --from=build /out/vram_pattern /usr/local/bin/vram_pattern
USER 65532:65532
ENTRYPOINT ["/usr/local/bin/vram_pattern"]

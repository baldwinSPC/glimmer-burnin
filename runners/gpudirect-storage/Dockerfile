# Runner image for the "gpudirect-storage" TestKind: sustain writes and reads
# between NVMe (local or NVMe-oF) and GPU memory through GPUDirect Storage,
# verify every byte end to end, and report the per-device minimum bandwidth,
# latency and errors (#944).
#
# Licensing summary for this image:
#   - our source        Apache-2.0   (gpudirect_storage.cu, gds_plan.h,
#                                     device_fold.h)
#   - third-party       none.  No NVIDIA redistributable of any kind. The CUDA
#                       runtime is linked statically and libcuda.so.1 is
#                       injected from the host driver at run time, as in every
#                       CUDA runner here.
#
# cuFile (libcufile.so) is an NVIDIA redistributable under the CUDA Toolkit
# EULA (Attachment A), so it is NOT in this image. The binary is compiled
# against cufile.h at build time only and dlopen()s the HOST's libcufile from
# the path the BurnInTest mounts read-only (README.md). The ldd guard below
# refuses a build whose binary would load libcufile from anywhere else.
#
# UNVERIFIED: this Dockerfile and its kernels have not yet been built or run on
# real hardware. Do not publish a tag before both have happened — see
# docs/dev/new-testkind-playbook.md §9.

ARG CUDA_IMAGE=nvcr.io/nvidia/cuda:13.0.1-devel-ubuntu24.04
FROM ${CUDA_IMAGE} AS build

# Arch policy: vram-pattern's. The kernels are a fill and a compare, which PTX
# JIT compiles one-to-one, and GPUDirect Storage is a datacentre feature, so
# the image carries cubins for the common datacentre parts plus a PTX fallback.
#
#   sm_80   CC 8.0 – 8.9   A100, A10/A40, L4/L40S
#   sm_90   CC 9.0         H100, H200, GH200
#   sm_100  CC 10.0 – 10.x B200, B300, GB200, GB300
#   sm_120  CC 12.0        RTX PRO 6000 Blackwell
#   PTX     CC >= 12.0     JIT fallback for anything newer
ARG CUDA_ARCH_FLAGS="-gencode arch=compute_80,code=sm_80 \
-gencode arch=compute_90,code=sm_90 \
-gencode arch=compute_100,code=sm_100 \
-gencode arch=compute_120,code=sm_120 \
-gencode arch=compute_120,code=compute_120"

COPY gpudirect_storage.cu gds_plan.h /src/
COPY --from=common device_fold.h /src/

# The header only: a build-time input, like cuda_runtime.h. Fail clearly if
# the devel image stops carrying it rather than at an include error.
RUN test -f /usr/local/cuda/include/cufile.h \
    || { echo "cufile.h is not in ${CUDA_IMAGE}; install the matching libcufile-dev for the HEADER only" >&2; exit 1; }

# The same static-link posture as vram-pattern: -cudart static, libstdc++ and
# libgcc linked in, so only glibc is left. NO -lcufile: the host's library is
# dlopen()ed at run time (libdl is part of libc on glibc >= 2.34).
RUN mkdir -p /out && /usr/local/cuda/bin/nvcc \
      -std=c++17 -O3 ${CUDA_ARCH_FLAGS} \
      -cudart static -Xcompiler -static-libstdc++ -Xcompiler -static-libgcc \
      -I /src \
      -o /out/gpudirect_storage /src/gpudirect_storage.cu -ldl

# The image must carry device code for every part in the catalog; which sm_*
# targets a build really has is otherwise checked by nobody.  The target list
# lives in assert-cuda-arch.sh, shared byte for byte by every CUDA runner.
COPY --from=common assert-cuda-arch.sh /assert-cuda-arch.sh
RUN sh /assert-cuda-arch.sh /out/gpudirect_storage

# Fail the build rather than ship an image that drags in an NVIDIA .so —
# libcufile included, which is the one this runner is most tempted by.
RUN ldd /out/gpudirect_storage | tee /out/ldd.txt \
    && ! grep -qiE 'libcud(art|a)|libcublas|libnv|libcufile' /out/ldd.txt

# ── final: no NVIDIA layers ───────────────────────────────────────────────────
FROM gcr.io/distroless/cc-debian13

# "compute" mounts libcuda.so.1, which the host's libcufile also needs.
# NVIDIA_GDS=enabled asks the NVIDIA Container Toolkit to inject the
# /dev/nvidia-fs* devices where the host uses the nvidia-fs module; a host on
# PCI P2PDMA needs none. libcufile itself is NOT injected by the toolkit and
# arrives through spec.runner.hostPaths.
ENV NVIDIA_VISIBLE_DEVICES=all \
    NVIDIA_DRIVER_CAPABILITIES=compute \
    NVIDIA_GDS=enabled

COPY --from=build /out/gpudirect_storage /usr/local/bin/gpudirect_storage
USER 65532:65532
ENTRYPOINT ["/usr/local/bin/gpudirect_storage"]

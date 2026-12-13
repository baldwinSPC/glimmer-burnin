# Runner image for the "pcie-link-soak" TestKind: sustain host-to-device and
# device-to-host copies on every allocated accelerator for the window, while
# reading each device's PCIe link speed and width and the AER counters at both
# ends of its link from sysfs, and watching the kernel log (#942).
#
# Licensing summary for this image:
#   - our source        Apache-2.0   (pcie_link_soak.cu, pcie_link.h,
#                                     device_fold.h, kmsg/kmsg_watch.h,
#                                     kmsg/kernsig_table.h)
#   - third-party       none.  No NVIDIA redistributable of any kind; the
#                       CUDA runtime is linked statically and libcuda.so.1 is
#                       injected from the host driver at run time.
#
# UNVERIFIED: this Dockerfile has not yet been built or run on real hardware.
# Do not publish a tag before both have happened — see
# docs/dev/new-testkind-playbook.md §9.

ARG CUDA_IMAGE=nvcr.io/nvidia/cuda:13.0.1-devel-ubuntu24.04
FROM ${CUDA_IMAGE} AS build

# No gencode list, and no device compiler: the runner has no device code.
# Every byte it moves is a cudaMemcpyAsync, which the driver's copy engines
# execute on any part, so there is no arch to get wrong, nothing to JIT, and
# nothing for assert-cuda-arch.sh to inspect (it would find no cubin and refuse
# the build). The source is therefore built as plain C++ by the host compiler
# against the CUDA runtime headers, which also keeps the CUDA-arch guard in
# runners/cudaarch_test.go honest: it applies to every nvcc build, and this is
# not one.
COPY pcie_link_soak.cu /src/
COPY --from=common pcie_link.h device_fold.h /src/
COPY --from=common kmsg/kmsg_watch.h kmsg/kernsig_table.h /src/kmsg/

# The same static-link posture as gpu-burn: the CUDA runtime linked statically
# (libcudart_static, which needs librt and libdl, both part of libc on glibc >=
# 2.34), and libstdc++ and libgcc linked in so only glibc is left. std::thread
# needs nothing extra for the same reason.
RUN mkdir -p /out && g++ -x c++ \
      -std=c++17 -O2 -static-libstdc++ -static-libgcc \
      -I /src -I /usr/local/cuda/include \
      -o /out/pcie_link_soak /src/pcie_link_soak.cu \
      -L /usr/local/cuda/lib64 -lcudart_static -ldl -lrt -lpthread

# Fail the build rather than ship an image that drags in an NVIDIA .so.
RUN ldd /out/pcie_link_soak | tee /out/ldd.txt \
    && ! grep -qiE 'libcud(art|a)|libcublas|libnv' /out/ldd.txt

# ── final: no NVIDIA layers ───────────────────────────────────────────────────
FROM gcr.io/distroless/cc-debian13

# "compute" mounts libcuda.so.1. No NVML is used, so "utility" is not needed.
ENV NVIDIA_VISIBLE_DEVICES=all \
    NVIDIA_DRIVER_CAPABILITIES=compute

COPY --from=build /out/pcie_link_soak /usr/local/bin/pcie_link_soak
USER 65532:65532
ENTRYPOINT ["/usr/local/bin/pcie_link_soak"]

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

# No gencode list: the runner has no device code. Every byte it moves is a
# cudaMemcpyAsync, which the driver's copy engines execute on any part, so
# there is no arch to get wrong and nothing to JIT.
COPY pcie_link_soak.cu pcie_link.h device_fold.h /src/
COPY kmsg/kmsg_watch.h kmsg/kernsig_table.h /src/kmsg/

# The same static-link posture as gpu-burn: -cudart static, and libstdc++ and
# libgcc linked in through -Xcompiler so only glibc is left. std::thread needs
# nothing extra: libpthread is part of libc on glibc >= 2.34.
RUN mkdir -p /out && /usr/local/cuda/bin/nvcc \
      -std=c++17 -O2 \
      -cudart static -Xcompiler -static-libstdc++ -Xcompiler -static-libgcc \
      -I /src \
      -o /out/pcie_link_soak /src/pcie_link_soak.cu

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

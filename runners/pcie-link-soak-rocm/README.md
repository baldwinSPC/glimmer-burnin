# `pcie-link-soak-rocm` runner

The [`pcie-link-soak`](../pcie-link-soak/README.md) TestKind on AMD accelerators
(#942), selected per node with `spec.runner.imagesByVendor` (`vendor: amd`).
The same test: `pcie_link.h` is byte-identical to the NVIDIA runner's copy
(`runners/sharedsource_test.go`), so the sysfs reading, the downgrade rule, the
AER deltas, the verdict and the series are one implementation, and the
fake-sysfs tests beside the NVIDIA runner cover both. See that README for what
a pass claims, the metrics and the environment.

**UNVERIFIED.** Not yet built with hipcc or run on AMD hardware. No tag may be
published before both (`docs/dev/new-testkind-playbook.md` §9).

AMD notes:

- An APU (gfx1151 and kin) reports `integrated` and is a declared
  `PCIE_LINK_SOAK_SKIP`: its memory is host RAM, with no PCIe link between.
- The kernel log is classified with the amdgpu rows of the signature table
  (`Tally::ObserveAmdgpu`), so `xid_count` counts fatal lines only, as it does
  for the ROCm soak family.
- There is no device code of its own, so there is no `gfx_offload.h`
  refusal: `hipMemcpyAsync` launches nothing from the image. It is still
  compiled as HIP for the shared `rocm_targets` list, on the shared ROCm devel
  image, and `check_offload.sh` checks the result at build time, exactly as
  every other `-rocm` image; the runtime is collected from the devel image,
  never from AMD's apt repository.
- `gfx_target` replaces `compute_cap` in the identity lines.
- `linux/amd64` only, like every `-rocm` runner.

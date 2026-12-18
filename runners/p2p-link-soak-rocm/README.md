# p2p-link-soak-rocm (AMD)

The AMD image for the `p2p-link-soak` TestKind (#941), selected per node with
`spec.runner.imagesByVendor` (`vendor: amd`). It sustains GPU-to-GPU traffic
over every XGMI/Infinity Fabric (or PCIe) peer link of the node for the whole
duration budget, verifies every word on the receiver, and judges every
directed link.

The engine, metrics, verdicts and configuration are `p2p_soak.h`, byte-identical
with the NVIDIA image — read [its README](../p2p-link-soak/README.md). What
differs here:

- **Copies** are `hipMemcpyPeerAsync` (the SDMA engines); peer access is
  `hipDeviceCanAccessPeer` / `hipDeviceEnablePeerAccess`. No RCCL.
- **Link counters** come from the amdgpu RAS sysfs,
  `/sys/class/drm/cardN/device/ras/xgmi_wafl_err_count` (`xgmi_ras.h`, parsed
  with `amd_health.h`): `p2p_link_errors` is ue + de + ce and
  `p2p_link_uncorrected_errors` is ue + de, each the delta over the soak. A
  device with RAS and no XGMI block, or no RAS at all, reports n/a; an
  unreadable or unrecognised file omits the key. Gate
  `p2pLinkUncorrectedErrors` at 0.
- **Fatal kernel events** are the amdgpu rows of the shared kernel-signature
  table (ring timeout, GPU reset, RAS poison, uncorrectable error, …).
  The shared watch also prints `sxid_fatal_count` (`sxidFatalEvents`, the
  NVIDIA NVSwitch count the generic profile gates `Equal 0`); an AMD node has
  no NVSwitch, so it is 0 on a cleanly watched window.
- **Offload targets** are the shared `rocm_targets` list every `-rocm` image
  carries (checked at build time by `check_offload.sh`); a part outside the
  list is refused before any launch (`gfx_offload.h`), an Error.
- **linux/amd64 only**, like every ROCm runner.

The pod needs the GPUs (`amd.com/gpu: <all of them>`), `/sys` readable (the
default in a container) for the RAS counters, and `/dev/kmsg` through
`spec.runner.hostPaths` for the kernel-log watch.

**Status: in tree, not hardware-verified** (MI300X/MI325X/MI355X, Helios). No
published tag. Unit tests (no GPU): `go test ./runners/ -run Cxx` runs
`xgmi_ras_test.cc` against a fixture sysfs tree and the engine's
simulated-device tests beside the NVIDIA image.

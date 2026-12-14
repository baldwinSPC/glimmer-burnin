// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"os"
	"path/filepath"
	"strings"
)

// Host software versions (#955): the kernel a node booted, and on an AMD node
// the amdgpu kernel driver and the ROCm userspace installed on the host. Like
// the rest of the firmware inventory these are LABELS: this file holds no
// expected version, and a manifest component (kernelRelease, rocmVersion,
// amdgpuDriverVersion) is what gates them.
//
// Sources:
//
//   - kernelRelease: /proc/sys/kernel/osrelease, the same string uname -r
//     prints (the kernel's sysctl documentation, "osrelease, ostype &
//     version": https://docs.kernel.org/admin-guide/sysctl/kernel.html). The
//     kernel is the host's, so the container's own /proc reads it.
//   - amdgpuDriverVersion: /sys/module/amdgpu/version, the file AMD's own
//     tools read: amd-smi's driver version
//     (https://github.com/ROCm/rocm-systems/blob/62ffdc51edb0fc0e857b18c5dd8354ea21bbc1ce/projects/amdsmi/src/amd_smi/amd_smi_utils.cc#L660)
//     and rocminfo's "ROCk module version"
//     (https://github.com/ROCm/rocm-systems/blob/62ffdc51edb0fc0e857b18c5dd8354ea21bbc1ce/projects/rocminfo/rocminfo.cc#L1259).
//     The out-of-tree (DKMS) driver AMD ships for Instinct sets it
//     (https://instinct.docs.amd.com/projects/amdgpu-docs/en/latest/install/detailed-install/post-install.html
//     shows its version through `dkms status`); the in-tree driver has no
//     such file, for which amd-smi prints N/A, and so does this: n/a. Omitted
//     when the amdgpu module is not loaded at all.
//   - rocmVersion: <ROCm root>/.info/version, which the rocm-core package
//     installs (https://github.com/ROCm/rocm-systems/blob/62ffdc51edb0fc0e857b18c5dd8354ea21bbc1ce/projects/rocm-core/README.md)
//     and AMD's system acceptance guide reads to confirm the ROCm version
//     (https://instinct.docs.amd.com/projects/system-acceptance/en/latest/common/system-setup.html).
//     /opt/rocm is a HOST directory the probe's image does not have, so it is
//     read only from a mount the profile names in FINGERPRINT_PROBE_ROCM_ROOT
//     (host /opt/rocm mounted read-only). Unset or unreadable is n/a; reading
//     the container's own /opt/rocm would report the image, not the node.
//     Emitted only on a node with an AMD accelerator or the amdgpu module.
//
// NVSwitch firmware is not here. NVIDIA documents it only out of band, as
// HGX_FW_NVSwitch_<n> in the baseboard's Redfish firmware inventory
// (https://docs.nvidia.com/dgx/dgxh100-fw-update-guide/view-fw-components-packages.html);
// no in-band source is published, so redfish-oob reports it.

// rocmRootEnv names the mount of the host's ROCm installation.
const rocmRootEnv = "FINGERPRINT_PROBE_ROCM_ROOT"

func softwareVersions(sysfs, procfs, rocmRoot string, devices []device) []kv {
	var out []kv
	put := func(k, v string) {
		v = cleanVersion(v)
		if unknownValue(v) {
			v = notAvailable
		}
		out = append(out, kv{k, v})
	}
	put("kernelRelease", readTrim(filepath.Join(procfs, "sys", "kernel", "osrelease")))

	amdgpuLoaded := false
	if st, err := os.Stat(filepath.Join(sysfs, "module", "amdgpu")); err == nil && st.IsDir() {
		amdgpuLoaded = true
		v := readTrim(filepath.Join(sysfs, "module", "amdgpu", "version"))
		if v == "" {
			logf("fingerprint-probe: amdgpu is loaded with no module version (the in-tree driver has none); amdgpuDriverVersion is n/a")
		}
		put("amdgpuDriverVersion", v)
	}
	amd := amdgpuLoaded
	for _, d := range devices {
		if strings.EqualFold(d.VendorID, "0x1002") {
			amd = true
		}
	}
	if amd {
		v := ""
		if rocmRoot = strings.TrimSpace(rocmRoot); rocmRoot == "" {
			logf("fingerprint-probe: %s is unset, so the host's ROCm version cannot be read; rocmVersion is n/a", rocmRootEnv)
		} else if v = readTrim(filepath.Join(rocmRoot, ".info", "version")); v == "" {
			logf("fingerprint-probe: no ROCm version at %s/.info/version; rocmVersion is n/a", rocmRoot)
		}
		put("rocmVersion", v)
	}
	return out
}

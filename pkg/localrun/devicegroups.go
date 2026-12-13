//go:build unix

package localrun

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
)

// Host locations the AMD recipe reads. Variables so a test can point them at
// fixture trees; production never changes them.
var (
	devRoot     = "/dev"
	sysDRMRoot  = "/sys/class/drm"
	etcGroup    = "/etc/group"
	amdPCIVenID = "0x1002"
)

// amdRenderNodes are the DRM render nodes that belong to AMD GPUs on THIS
// host. Passing /dev/dri whole would also hand the container an iGPU or an
// NVIDIA card's node, which is not the accelerator the runner measures. A node
// whose vendor sysfs cannot read is kept: refusing to pass a real GPU is worse
// than passing a spare node.
func amdRenderNodes() []string {
	nodes, _ := filepath.Glob(filepath.Join(devRoot, "dri", "renderD*"))
	var out []string
	for _, n := range nodes {
		raw, err := os.ReadFile(filepath.Join(sysDRMRoot, filepath.Base(n), "device", "vendor"))
		if err == nil && strings.TrimSpace(string(raw)) != amdPCIVenID {
			continue
		}
		out = append(out, n)
	}
	// Render minors are 128-255, always three digits, so this is also the
	// numeric order: renderD128 is the first GPU.
	sort.Strings(out)
	return out
}

// amdDeviceNodes are the nodes GPUAMD hands a container: /dev/kfd, the compute
// interface shared by every GPU, plus each AMD render node. This is AMD's
// documented per-GPU form of `--device /dev/kfd --device /dev/dri`
// (https://rocm.docs.amd.com/projects/install-on-linux/en/latest/how-to/docker.html).
// Because only the chosen nodes are visible, the ROCm runtime enumerates just
// those GPUs, so no HSA_/ROCR_VISIBLE_DEVICES is set: an index list computed
// here could only disagree with the runtime's own ordering.
var amdDeviceNodes = func() []string {
	return append([]string{filepath.Join(devRoot, "kfd")}, amdRenderNodes()...)
}

// amdGroupIDs are the host's numeric gids the container needs to open those
// nodes: the owning group of every node (the render group on current
// distributions) plus the host's `video` and `render` groups from /etc/group
// when they exist, which AMD's container guidance adds. Numeric, because a
// name is resolved against the IMAGE's /etc/group, where the number differs.
func amdGroupIDs(nodes []string) []int64 {
	seen := map[int64]bool{}
	for _, n := range nodes {
		if fi, err := os.Stat(n); err == nil {
			if st, ok := fi.Sys().(*syscall.Stat_t); ok && st.Gid != 0 {
				seen[int64(st.Gid)] = true
			}
		}
	}
	if raw, err := os.ReadFile(etcGroup); err == nil {
		for _, line := range strings.Split(string(raw), "\n") {
			f := strings.Split(line, ":")
			if len(f) >= 3 && (f[0] == "video" || f[0] == "render") {
				if gid, err := strconv.ParseInt(f[2], 10, 64); err == nil && gid != 0 {
					seen[gid] = true
				}
			}
		}
	}
	out := make([]int64, 0, len(seen))
	for g := range seen {
		out = append(out, g)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// amdAccess is the device and group flags for an AMD container handed count
// GPUs (RunSpec.GPUCount; zero is the board): /dev/kfd plus the first count
// AMD render nodes. That is what the AMD device plugin mounts for a pod
// limited to count, and the form of #1108's NVIDIA isolation: the ROCm runtime
// enumerates only the render nodes it can see, so the runner sees count
// devices, which BURNIN_RESOURCE_LIMITS then confirms. /dev/kfd is shared by
// every GPU and is always passed. A count at or above what the host shows is
// the board.
func amdAccess(count int) (devices []string, groups []int64) {
	devices = amdDeviceNodes()
	if count > 0 && count+1 < len(devices) {
		devices = devices[:count+1]
	}
	return devices, amdGroupIDs(devices)
}

// AMDPreflight refuses a run that needs AMD access on a host that has none,
// instead of starting a runner that fails inside the image.
func AMDPreflight() error {
	if _, err := os.Stat(filepath.Join(devRoot, "kfd")); err != nil {
		return fmt.Errorf("a test requests amd.com/gpu but %s/kfd is not present: this host has no AMD compute driver", devRoot)
	}
	if len(amdRenderNodes()) == 0 {
		return fmt.Errorf("a test requests amd.com/gpu but no AMD render node exists under %s/dri", devRoot)
	}
	return nil
}

// DeviceGroupGaps names the device nodes a container will be handed and will
// not be able to open, because the node grants read-write to a GROUP the
// container's process is not in.
//
// This is the bare-metal half of #535. /dev/kfd on a Strix Halo is 0660 root:render
// with `other::---`, and every runner image runs as a non-root uid with no
// supplemental groups: the device is passed, visible, and unopenable, and an
// AMD runner then reports — honestly — that no accelerator is visible and
// SKIPS. Five runners reading "not applicable" on hardware nobody measured
// is the outcome, so the gap is named before the run, with the gid to add.
//
// For the AMD nodes this host hands over, the container is now given their
// groups automatically (amdAccess), so a gap is reported only for nodes it does
// not cover: those in spec.Devices. The in-cluster fix remains
// spec.runner.supplementalGroups, which the operator cannot infer.
//
// It cannot see an image that runs as root, or an ACL that grants the image's
// uid directly, so it says "unless".
func DeviceGroupGaps(spec RunSpec) []string {
	paths := append([]string(nil), spec.Devices...)
	if spec.GPUAccess == GPUAMD {
		paths = append(paths, amdDeviceNodes()...)
	}
	added := make(map[uint32]bool, len(spec.GroupAdd))
	for _, g := range spec.GroupAdd {
		added[uint32(g)] = true
	}
	if spec.GPUAccess == GPUAMD {
		// The runtime adds the AMD nodes' own groups itself (amdAccess).
		for _, g := range amdGroupIDs(amdDeviceNodes()) {
			added[uint32(g)] = true
		}
	}

	byGID := map[uint32][]string{}
	for _, p := range paths {
		fi, err := os.Stat(p)
		if err != nil {
			continue // a missing path is PreflightMounts' business
		}
		st, ok := fi.Sys().(*syscall.Stat_t)
		if !ok {
			continue
		}
		perm := fi.Mode().Perm()
		if perm&0o006 == 0o006 || perm&0o060 != 0o060 || added[st.Gid] {
			continue
		}
		byGID[st.Gid] = append(byGID[st.Gid], p)
	}

	gids := make([]uint32, 0, len(byGID))
	for g := range byGID {
		gids = append(gids, g)
	}
	sort.Slice(gids, func(i, j int) bool { return gids[i] < gids[j] })
	out := make([]string, 0, len(gids))
	for _, g := range gids {
		out = append(out, fmt.Sprintf(
			"%s can be opened only by group %d, which this test does not add: unless the image runs as "+
				"root, the runner will see the device and fail to open it (an AMD runner reports no "+
				"accelerator visible and skips) — add `supplementalGroups: [%d]` to spec.runner",
			strings.Join(byGID[g], ", "), g, g))
	}
	return out
}

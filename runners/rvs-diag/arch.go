package main

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// memOffloadArchs are the GPU architectures the bundled RVS's own HIP kernels
// are compiled for: upstream's HCC_CXX_FLAGS in CMakeLists.txt at the pinned
// commit (rocm-7.2.4), plus the architectures the Dockerfile appends to it
// (RVS_EXTRA_OFFLOAD_ARCHS). The Dockerfile asserts this list equals the
// patched line and the code objects in the built libmem.so
// (--print-offload-archs). It matters for mem, whose test kernels are RVS's
// own: on an architecture missing here HIP finds "no compatible code objects"
// and rvs segfaults before writing a record (measured on gfx1151 with
// upstream's list). gfx1151 (an RDNA3.5 APU) is appended in the image and mem
// has been run on it (README, "Measured on gfx1151"). gst, iet and tst compute
// through rocBLAS/hipBLASLt, whose own target lists are wider, and pebb only
// copies, so they are not gated.
var memOffloadArchs = []string{
	"gfx1030", "gfx1100", "gfx1101", "gfx1151", "gfx1200", "gfx1201",
	"gfx803", "gfx900", "gfx906", "gfx908", "gfx90a", "gfx942", "gfx950",
}

// archName turns KFD's gfx_target_version (major*10000 + minor*100 + stepping,
// e.g. 110501, 90010) into the gfx name the compiler uses (gfx1151, gfx90a).
func archName(v int64) string {
	return fmt.Sprintf("gfx%d%x%x", v/10000, (v/100)%100, v%100)
}

// gpuArchs reads the architecture of every GPU node in the KFD topology
// (<dir>/<n>/properties, the same files rvs gpup reads). CPU nodes report
// gfx_target_version 0 and are skipped. An unreadable topology returns an
// error; the caller then does not gate, and RVS's own result decides.
func gpuArchs(dir string) ([]string, error) {
	nodes, err := filepath.Glob(filepath.Join(dir, "*", "properties"))
	if err != nil {
		return nil, err
	}
	if len(nodes) == 0 {
		return nil, fmt.Errorf("no KFD topology nodes under %s", dir)
	}
	seen := map[string]bool{}
	var out []string
	for _, n := range nodes {
		b, err := os.ReadFile(n)
		if err != nil {
			return nil, err
		}
		for _, line := range strings.Split(string(b), "\n") {
			f := strings.Fields(line)
			if len(f) != 2 || f[0] != "gfx_target_version" {
				continue
			}
			v, err := strconv.ParseInt(f[1], 10, 64)
			if err != nil || v <= 0 {
				continue
			}
			if a := archName(v); !seen[a] {
				seen[a] = true
				out = append(out, a)
			}
		}
	}
	sort.Strings(out)
	return out, nil
}

// archGate refuses a plan that includes mem on a GPU whose architecture the
// bundled RVS's kernels were not built for. Without it the run still ends in
// an Error (rvs segfaults and leaves a truncated document), but the reason
// would be a segfault, not the fact that explains it.
func archGate(p plan, archs []string) error {
	if !p.has(modMem) {
		return nil
	}
	built := map[string]bool{}
	for _, a := range memOffloadArchs {
		built[a] = true
	}
	var missing []string
	for _, a := range archs {
		if !built[a] {
			missing = append(missing, a)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	return fmt.Errorf("mem cannot run on %s: the bundled RVS (rocm-7.2.4) builds its own kernels only for %s, "+
		"so HIP finds no code object for this GPU and rvs crashes. Run gpup, peqt, pebb or gst on this part, "+
		"or supply an RVS built for it (BURNIN_RVS_BIN)",
		strings.Join(missing, ", "), strings.Join(memOffloadArchs, " "))
}

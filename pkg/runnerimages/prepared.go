package runnerimages

import (
	"path"
	"strings"

	api "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
)

// preparedTool is where a kind's runner image looks for a tool it does not
// ship, and the library directories a copy of a whole /usr has below that.
type preparedTool struct {
	mountPath   string
	libraryDirs []string
}

// preparedTools has a row for each kind whose tool finds its own libraries
// through the dynamic loader's default directories in the image it comes from.
// Copied elsewhere, it no longer does.
//
// DCGM's nvvs and its plugins need libdcgm.so.4, and their RPATHs do not lead to
// it from /usr/libexec/datacenter-gpu-manager-4 (#1263). The runner image's own
// LD_LIBRARY_PATH is /usr/local/dcgm/lib; Debian and Ubuntu keep libraries one
// level below that, and Red Hat in lib64.
var preparedTools = map[contract.TestKind]preparedTool{
	contract.KindDCGMDiag: {
		mountPath:   "/usr/local/dcgm",
		libraryDirs: []string{"lib", "lib/x86_64-linux-gnu", "lib/aarch64-linux-gnu", "lib64"},
	},
}

// PreparedLibraryPath is the LD_LIBRARY_PATH the kind's runner needs once steps
// have put its tool in place, or "" when it needs none.
func PreparedLibraryPath(kind contract.TestKind, steps []api.PrepareStep) string {
	tool, ok := preparedTools[kind]
	if !ok {
		return ""
	}
	for _, s := range steps {
		if s.MountPath != tool.mountPath {
			continue
		}
		var dirs []string
		for _, d := range tool.libraryDirs {
			dirs = append(dirs, path.Join(tool.mountPath, d))
		}
		return strings.Join(dirs, ":")
	}
	return ""
}

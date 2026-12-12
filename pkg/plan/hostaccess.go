package plan

import (
	"fmt"
	"strings"

	api "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

// Host access a BurnInTest may never ask for, whatever else it says.
//
// HostPaths and Prepare are the two fields through which a test reaches past
// its own container, and both were shaped only by `^/`: a test could mount the
// node's / or /etc, the kubelet's pod directory (every other pod's secrets),
// or the container runtime's socket (every other container on the node), and
// a Prepare step could lay an emptyDir over the runner's own /usr/lib. None of
// that is anything a burn-in runner has ever needed, and every one of them is
// a node-level compromise waiting for one malicious or mistaken profile.
//
// The SAME lists are enforced twice, at two moments, on purpose:
//
//   - at ADMISSION, by CEL rules on HostPathMount and PrepareStep, so a
//     BurnInTest or profile carrying one is never stored;
//   - at PLAN time, by RefuseUnsafeHostAccess, for the inputs that never pass
//     an apiserver: `burnin run` reads YAML from disk, and an object stored
//     before the rule existed is still read by the operator.
//
// hostaccess_test.go checks every entry below appears in the generated CRD's
// rule text, and test/envtest feeds each one to a real apiserver, so the two
// copies cannot drift apart silently.

// DeniedHostPaths are host paths a hostPaths entry may not be, or be under.
//
// "/" is matched exactly (every path is under it). /sys is not here: runners
// legitimately read sysfs (fabric-soak's port counters, fingerprint-probe's
// PCI inventory), so it is admitted READ-ONLY — see ReadOnlyOnlyHostPaths.
var DeniedHostPaths = []string{
	"/etc",
	"/proc",
	"/root",
	"/boot",
	"/var/lib/kubelet",
	"/var/lib/docker",
	"/var/lib/containerd",
	"/var/lib/containers",
	"/run/containerd",
	"/var/run/containerd",
	"/run/crio",
	"/var/run/crio",
	"/run/docker.sock",
	"/var/run/docker.sock",
	"/run/podman",
	"/var/run/podman",
}

// ReadOnlyOnlyHostPaths may be mounted, but never with readOnly: false. The
// existing readOnly field is the explicit allowance: it defaults to true, so
// only an author who wrote `readOnly: false` is refused.
var ReadOnlyOnlyHostPaths = []string{"/sys"}

// DeniedPrepareMountPaths are container paths a Prepare step may not mount
// over, or under. A copied vendor tree laid over the runner's own libraries or
// configuration replaces the runner, not augments it; /usr/local, /usr/libexec
// and /opt stay open, which is where every vendor tool this field exists for
// lives (dcgm-diag's sample mounts /usr/local/dcgm).
var DeniedPrepareMountPaths = []string{
	"/bin",
	"/sbin",
	"/lib",
	"/lib32",
	"/lib64",
	"/libx32",
	"/etc",
	"/proc",
	"/sys",
	"/dev",
	"/boot",
	"/usr/bin",
	"/usr/sbin",
	"/usr/lib",
	"/usr/lib32",
	"/usr/lib64",
	"/var/run/secrets",
	"/run/secrets",
}

// DeniedPrepareMountPathsExact may not be a Prepare mount point themselves,
// though a path under them may.
var DeniedPrepareMountPathsExact = []string{"/", "/usr", "/var", "/run"}

// under reports whether p is base or a path below it.
func under(p, base string) bool { return p == base || strings.HasPrefix(p, base+"/") }

// normalised reports whether a path has one spelling. Every prefix rule above
// is only as good as this: "/etc/../etc", "//etc" and "/etc/." name /etc and
// match none of the prefixes.
func normalised(p string) bool {
	return !strings.Contains(p, "//") && !strings.Contains(p, "/./") && !strings.Contains(p, "/../") &&
		!strings.HasSuffix(p, "/.") && !strings.HasSuffix(p, "/..") && (p == "/" || !strings.HasSuffix(p, "/"))
}

// HostPathProblem is why a host mount is refused, or "" if it is admitted.
func HostPathProblem(m api.HostPathMount) string {
	if !normalised(m.Path) {
		return fmt.Sprintf("host path %q is not in normal form (no //, . or .. segments, no trailing /)", m.Path)
	}
	if m.Path == "/" {
		return "host path \"/\" hands the runner the whole node"
	}
	for _, d := range DeniedHostPaths {
		if under(m.Path, d) {
			return fmt.Sprintf("host path %q is under %s, which no burn-in runner may reach", m.Path, d)
		}
	}
	for _, d := range ReadOnlyOnlyHostPaths {
		if under(m.Path, d) && m.ReadOnly != nil && !*m.ReadOnly {
			return fmt.Sprintf("host path %q is under %s, which may only be mounted readOnly", m.Path, d)
		}
	}
	return ""
}

// PrepareMountProblem is why a Prepare mount point is refused, or "".
func PrepareMountProblem(s api.PrepareStep) string {
	if !normalised(s.MountPath) {
		return fmt.Sprintf("prepare mountPath %q is not in normal form (no //, . or .. segments, no trailing /)", s.MountPath)
	}
	for _, d := range DeniedPrepareMountPathsExact {
		if s.MountPath == d {
			return fmt.Sprintf("prepare mountPath %q would replace a system directory of the runner", s.MountPath)
		}
	}
	for _, d := range DeniedPrepareMountPaths {
		if under(s.MountPath, d) {
			return fmt.Sprintf("prepare mountPath %q is under %s, a system directory of the runner", s.MountPath, d)
		}
	}
	return ""
}

// RefuseUnsafeHostAccess rejects a profile any of whose tests asks for host
// access on the deny-lists above. Shared by both dispatchers.
func RefuseUnsafeHostAccess(tests []Test) error {
	var bad []string
	for _, t := range tests {
		if t.Spec.Runner == nil {
			continue
		}
		for _, m := range t.Spec.Runner.HostPaths {
			if p := HostPathProblem(m); p != "" {
				bad = append(bad, fmt.Sprintf("test %q: %s", t.Name, p))
			}
		}
		for _, s := range t.Spec.Runner.Prepare {
			if p := PrepareMountProblem(s); p != "" {
				bad = append(bad, fmt.Sprintf("test %q: %s", t.Name, p))
			}
		}
	}
	if len(bad) == 0 {
		return nil
	}
	return fmt.Errorf("the run is refused before any node is touched: %s", strings.Join(bad, "; "))
}

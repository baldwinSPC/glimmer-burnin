package plan

import api "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"

// HostPathCase is one input both refusals must agree about.
type HostPathCase struct {
	Mount   api.HostPathMount
	Refused bool
}

// PrepareCase is one Prepare input both refusals must agree about.
type PrepareCase struct {
	Step    api.PrepareStep
	Refused bool
}

// HostPathCases are every deny-list entry, a path under it, and the nearest
// admitted neighbours — including every host path the shipped samples mount.
// Exported so test/envtest can run the same table against the CEL rules.
func HostPathCases() []HostPathCase {
	f := false
	var out []HostPathCase
	for _, d := range DeniedHostPaths {
		out = append(out,
			HostPathCase{api.HostPathMount{Path: d, MountPath: "/x"}, true},
			HostPathCase{api.HostPathMount{Path: d + "/sub", MountPath: "/x"}, true},
			HostPathCase{api.HostPathMount{Path: d + "-neighbour", MountPath: "/x"}, false})
	}
	return append(out,
		HostPathCase{api.HostPathMount{Path: "/", MountPath: "/x"}, true},
		HostPathCase{api.HostPathMount{Path: "/dev/../etc", MountPath: "/x"}, true},
		HostPathCase{api.HostPathMount{Path: "//etc", MountPath: "/x"}, true},
		HostPathCase{api.HostPathMount{Path: "/etc/.", MountPath: "/x"}, true},
		HostPathCase{api.HostPathMount{Path: "/dev/kmsg/", MountPath: "/x"}, true},
		HostPathCase{api.HostPathMount{Path: "/sys", MountPath: "/x", ReadOnly: &f}, true},
		HostPathCase{api.HostPathMount{Path: "/sys/class/infiniband", MountPath: "/x", ReadOnly: &f}, true},
		// What runners actually mount.
		HostPathCase{api.HostPathMount{Path: "/sys", MountPath: "/sys"}, false},
		HostPathCase{api.HostPathMount{Path: "/dev/kmsg", MountPath: "/dev/kmsg"}, false},
		HostPathCase{api.HostPathMount{Path: "/dev/infiniband", MountPath: "/dev/infiniband", ReadOnly: &f}, false},
		HostPathCase{api.HostPathMount{Path: "/var/log/burnin/kern.log", MountPath: "/var/log/burnin/kern.log"}, false},
		HostPathCase{api.HostPathMount{Path: "/opt/dcgm-runtime", MountPath: "/opt/dcgm"}, false},
		HostPathCase{api.HostPathMount{Path: "/mnt/scratch", MountPath: "/mnt/scratch", ReadOnly: &f}, false},
	)
}

// PrepareCases are the Prepare equivalent of HostPathCases.
func PrepareCases() []PrepareCase {
	step := func(mp string) api.PrepareStep { return api.PrepareStep{Image: "x:1", CopyFrom: "/usr", MountPath: mp} }
	var out []PrepareCase
	for _, d := range DeniedPrepareMountPaths {
		out = append(out, PrepareCase{step(d), true}, PrepareCase{step(d + "/sub"), true})
	}
	for _, d := range DeniedPrepareMountPathsExact {
		out = append(out, PrepareCase{step(d), true})
	}
	return append(out,
		PrepareCase{step("/usr/lib/../local"), true},
		PrepareCase{step("/usr/local/dcgm/"), true},
		// Where vendor tools live.
		PrepareCase{step("/usr/local/dcgm"), false},
		PrepareCase{step("/usr/libexec/datacenter-gpu-manager-4"), false},
		PrepareCase{step("/opt/rvs"), false},
		PrepareCase{step("/libexec"), false},
		PrepareCase{step("/usr/library"), false},
	)
}

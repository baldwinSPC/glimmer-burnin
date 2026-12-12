package nodeagent

import (
	"github.com/baldwinSPC/glimmer-burnin/pkg/hostinfo"
)

type hostinfoAccel struct{ addr, vendor string }

func toHost(in []hostinfoAccel) []hostinfo.Accelerator {
	out := make([]hostinfo.Accelerator, len(in))
	for i, a := range in {
		out[i] = hostinfo.Accelerator{PCIAddress: a.addr, Vendor: a.vendor}
	}
	return out
}

func hostOpts(sys, proc string) hostinfo.Options {
	return hostinfo.Options{SysfsRoot: sys, ProcRoot: proc, EtcRoot: sys}
}

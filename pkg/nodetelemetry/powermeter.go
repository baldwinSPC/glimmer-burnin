// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package nodetelemetry

import (
	"context"
	"os"
	"path/filepath"
	"strings"
)

// The ACPI power meters of an NVIDIA Grace node (#951). Grace has no RAPL;
// its firmware publishes acpi_power_meter devices whose power1_oem_info names
// the rail: "Module Power Socket N", "Grace Power Socket N", "CPU Power Socket
// N", "SysIO Power Socket N". The Grace rail (the chip, including its LPDDR)
// is the one comparable to a CPU package. Matched exactly, so another
// platform's meters read as absent rather than as a wrong rail. NOT YET
// VERIFIED against a captured Grace sysfs tree.
//
// The reading is power1_average, in microwatts: the attribute the kernel's
// acpi_power_meter driver exposes (https://docs.kernel.org/hwmon/acpi_power_meter.html,
// which has no power1_input) and the one NVIDIA's Grace tuning guide reads
// (https://docs.nvidia.com/grace-perf-tuning-guide/power-thermals.html: an
// average over 50 ms by default). power1_input is read only when
// power1_average does not exist.
func init() {
	RegisterField(Field{Name: "powermeter.gracePowerW", Source: "powermeter", Instance: "package", Kind: Gauge,
		Fold: FoldMax, Metric: "nodeGracePowerW",
		Help: "ACPI power meter labelled \"Grace Power Socket N\" (power1_average, microwatts), per socket"})
	RegisterCollector(powerMeterCollector{})
}

type powerMeterCollector struct{}

func (powerMeterCollector) Name() string { return "powermeter" }

func (powerMeterCollector) Collect(_ context.Context, env Env, s *Sample) {
	found := false
	for _, h := range hwmons(env.Sysfs()) {
		// The attributes live on the ACPI device; read hwmonN/ itself too.
		for _, base := range []string{filepath.Join(h.dir, "device"), h.dir} {
			id, ok := strings.CutPrefix(readString(filepath.Join(base, "power1_oem_info")), "Grace Power Socket ")
			if !ok {
				continue
			}
			found = true
			p := filepath.Join(base, "power1_average")
			if _, err := os.Stat(p); err != nil {
				p = filepath.Join(base, "power1_input")
			}
			if uw, err := readInt(p); err == nil {
				s.Set("powermeter.gracePowerW", id, float64(uw)/1e6)
			} else {
				s.Unread("powermeter.gracePowerW", id, why(p, err))
			}
			break
		}
	}
	if !found {
		s.Absent("powermeter.gracePowerW", "", "no ACPI power meter labelled \"Grace Power Socket\" (not a Grace node)")
	}
}

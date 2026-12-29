package main

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// targets are the figures the stress modules need and nothing upstream can
// supply for a given part. RVS ships per-platform configs with target GFLOPS,
// watts and temperatures for the Instinct and discrete Radeon parts it knows;
// it ships none for an RDNA3.5 APU. Inventing a number here would be this
// project asserting what a healthy part of that SKU does, which is what the
// profile's author is for.
type targets struct {
	gstGflops    float64 // gst target_stress
	ietPowerW    float64 // iet target_power
	tstTargetC   float64 // tst target_temp
	tstThrottleC float64 // tst throttle_temp
	stress       time.Duration
}

// requireTargets refuses a plan that names a stress module without its target,
// before any device is touched.
func requireTargets(p plan, t targets) error {
	var missing []string
	if p.has(modGST) && t.gstGflops <= 0 {
		missing = append(missing, "BURNIN_RVS_GST_TARGET_GFLOPS (gst)")
	}
	if p.has(modIET) && t.ietPowerW <= 0 {
		missing = append(missing, "BURNIN_RVS_IET_TARGET_POWER_W (iet)")
	}
	if p.has(modTST) && (t.tstTargetC <= 0 || t.tstThrottleC <= 0) {
		missing = append(missing, "BURNIN_RVS_TST_TARGET_TEMP_C and BURNIN_RVS_TST_THROTTLE_TEMP_C (tst)")
	}
	if len(missing) > 0 {
		return fmt.Errorf("the plan names a stress module with no target: set %s. "+
			"RVS ships no target figures for most parts and this runner will not invent one; "+
			"or supply a whole config with BURNIN_RVS_CONFIG", strings.Join(missing, ", "))
	}
	return nil
}

func ms(d time.Duration) string { return strconv.FormatInt(d.Milliseconds(), 10) }

func num(v float64) string { return strconv.FormatFloat(v, 'f', -1, 64) }

// generateConfig writes the RVS configuration for a plan. One action per
// module; the action name does not matter to the reader, which keys results by
// module.
//
// The parameter blocks are the ones RVS ships as its own examples
// (rvs/conf/{mem,pebb_single,pbqt_single,peqt_single,gpup_single,
// tst_single}.conf and the GST/IET examples in docs/ug1main.md), trimmed to
// the keys that matter, not tuned: where this runner has no measurement of its
// own, upstream's example is the only defensible default.
func generateConfig(p plan, t targets) string {
	var b strings.Builder
	b.WriteString("actions:\n")
	for _, m := range p.modules {
		fmt.Fprintf(&b, "- name: rvs_%s\n  module: %s\n  device: all\n", m, m)
		switch m {
		case modGPUP:
			b.WriteString("  properties:\n    all:\n  io_links-properties:\n    all:\n")
		case modPEQT:
			// Asserts the amdgpu kernel driver is bound — true of every AMD
			// part RVS can drive, and the one capability check that needs no
			// per-SKU figure. Link speed and width are left to a site config:
			// the right values are a property of the platform, not the GPU.
			b.WriteString("  capability:\n    kernel_driver: '^amdgpu$'\n")
		case modMem:
			b.WriteString("  parallel: true\n  count: 1\n  wait: 100\n  mapped_memory: false\n" +
				"  mem_blocks: 128\n  num_passes: 500\n  thrds_per_blk: 64\n  stress: true\n" +
				"  num_iter: 50000\n  exclude: 9 10\n")
		case modPEBB:
			b.WriteString("  log_interval: 800\n  duration: 5000\n  device_to_host: true\n" +
				"  host_to_device: true\n  parallel: true\n  block_size: 51200000\n  link_type: 2\n")
		case modPBQT:
			b.WriteString("  log_interval: 800\n  duration: 5000\n  peers: all\n  test_bandwidth: true\n" +
				"  bidirectional: true\n  parallel: true\n  device_id: all\n")
		case modGST:
			fmt.Fprintf(&b, "  target_stress: %s\n  duration: %s\n", num(t.gstGflops), ms(t.stress))
		case modIET:
			fmt.Fprintf(&b, "  parallel: false\n  count: 1\n  wait: 100\n  duration: %s\n"+
				"  ramp_interval: 5000\n  sample_interval: 500\n  log_interval: 500\n"+
				"  max_violations: 1\n  target_power: %s\n  tolerance: 0.1\n  matrix_size: 5760\n",
				ms(t.stress), num(t.ietPowerW))
		case modTST:
			fmt.Fprintf(&b, "  device_index: all\n  parallel: false\n  count: 1\n  wait: 100\n"+
				"  duration: %s\n  ramp_interval: 10000\n  sample_interval: 2000\n  log_interval: 2000\n"+
				"  max_violations: 1\n  throttle_temp: %s\n  target_temp: %s\n  tolerance: 0.06\n"+
				"  matrix_size: 8640\n  ops_type: dgemm\n",
				ms(t.stress), num(t.tstThrottleC), num(t.tstTargetC))
		}
	}
	return b.String()
}

// actionModules maps each action name in an RVS config to its module, so the
// result reader can attribute records RVS files under the wrong module key
// (see parseDocActions). It reads the flat `- name: X` / `module: Y` lines
// every RVS config uses, the generated one included; it is not a YAML parser,
// and an action it cannot map is read under the key RVS wrote it to, which
// ends in an Error rather than a pass if that key is wrong.
func actionModules(conf string) map[string]string {
	m := map[string]string{}
	name := ""
	for _, line := range strings.Split(conf, "\n") {
		l := strings.TrimSpace(line)
		l = strings.TrimSpace(strings.TrimPrefix(l, "- "))
		k, v, ok := strings.Cut(l, ":")
		if !ok {
			continue
		}
		v = strings.Trim(strings.TrimSpace(v), `'"`)
		switch strings.TrimSpace(k) {
		case "name":
			name = v
		case "module":
			if name != "" && v != "" {
				m[name] = strings.ToLower(v)
			}
		}
	}
	return m
}

// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"bytes"
	"strings"
	"testing"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
)

// Fixture lines. Each amdgpu line is the upstream format string from the Linux
// kernel tree (drivers/gpu/drm/amd/...) with the dev_err prefix the kernel adds
// ("amdgpu <pci>: amdgpu: "), arguments filled with plausible values. They are
// NOT captures from hardware. Xid lines follow the "NVRM: Xid (PCI:...): code,"
// shape the existing fixtures use; codes and classes are from the vendor's Xid
// catalog (docs.nvidia.com/deploy/xid-errors/analyzing-xid-catalog.html).
const (
	// amdgpu_job.c: "ring %s timeout, signaled seq=%u, emitted seq=%u\n"
	fxRingTimeout = "amdgpu 0000:03:00.0: amdgpu: ring comp_1.0.0 timeout, signaled seq=100, emitted seq=102"
	// amdgpu_job.c: "ring %s timeout, but soft recovered\n"
	fxRingSoft = "amdgpu 0000:03:00.0: amdgpu: ring gfx_0.0.0 timeout, but soft recovered"
	// amdgpu_device.c: "GPU %s begin!. Source:  %d\n"
	fxGPUReset = "amdgpu 0000:43:00.0: amdgpu: GPU reset begin!. Source:  1"
	// amdgpu_device.c: "GPU reset(%d) failed with error %d\n"
	fxResetFailed = "amdgpu 0000:43:00.0: amdgpu: GPU reset(5) failed with error -22"
	// amdgpu_device.c: "GPU reset(%d) succeeded!\n" (recovery worked: not fatal)
	fxResetOK = "amdgpu 0000:43:00.0: amdgpu: GPU reset(5) succeeded!"
	// amdgpu_ras.c: "GPU reset for %s RAS poison consumption is issued!\n"
	fxPoison = "amdgpu 0000:03:00.0: amdgpu: GPU reset for umc RAS poison consumption is issued!"
	// amdgpu_ras.c: "%lld new uncorrectable hardware errors detected in %s block\n"
	fxUncorrectable = "amdgpu 0000:03:00.0: amdgpu: 1 new uncorrectable hardware errors detected in umc block"
	// amdgpu_ras_eeprom.c: "RAS records:%d exceed threshold:%d"
	fxBadPages = "amdgpu 0000:03:00.0: amdgpu: RAS records:129 exceed threshold:128"
	// amdgpu_ras_eeprom.c: "RAS records:%u exceeds 90%% of threshold:%d"
	fxBadPagesNear = "amdgpu 0000:03:00.0: amdgpu: RAS records:116 exceeds 90% of threshold:128"
	// pm/swsmu/smu_cmn.c: "SMU: No response"
	fxSMU = "amdgpu 0000:03:00.0: amdgpu: SMU: No response msg_reg: 12 resp_reg: 0"
	// amdgpu_ras.c amdgpu_ras_interrupt_poison_creation_handler(): RAS_EVENT_LOG "Poison is created\n"
	fxPoisonCreated = "amdgpu 0000:03:00.0: amdgpu: {1}[Hardware Error]: Poison is created"
	// pm/swsmu/amdgpu_smu.c smu_swctf_delayed_work_handler(): dev_emerg
	fxSWCTF = "amdgpu 0000:03:00.0: amdgpu: ERROR: GPU over temperature range(SW CTF) detected!"
	// pm/swsmu/smu13/smu_v13_0.c smu_v13_0_irq_process(): dev_emerg
	fxHWCTF = "amdgpu 0000:03:00.0: amdgpu: ERROR: GPU HW Critical Temperature Fault(aka CTF) detected!"
	// amdkfd/kfd_process.c kfd_process_evict_queues(): dev_err
	fxKFDEvict = "amdgpu 0000:03:00.0: amdgpu: Failed to evict process queues"
	// amdkfd/kfd_process.c evict_process_worker(): pr_err (no device prefix)
	fxKFDEvictPid = "kfd: Failed to evict queues of process pid 4242"
	// gmc_v9_0.c: "[%s] %s page fault (src_id:%u ring:%u vmid:%u pasid:%u)\n"
	fxPageFault = "amdgpu 0000:03:00.0: amdgpu: [gfxhub] page fault (src_id:0 ring:153 vmid:8 pasid:32770)"
)

func classifyAll(lines ...string) *kmwTally {
	var c messageCounter
	for _, l := range lines {
		c.visit(l)
	}
	return &c.t
}

func TestAMDGPUSignatureTable(t *testing.T) {
	cases := []struct {
		name, line, class string
		fatal             bool
		device            string
	}{
		{"ring timeout", fxRingTimeout, "ring_timeout", true, "0000:03:00.0"},
		{"ring soft recovered is not fatal", fxRingSoft, "ring_timeout_recovered", false, ""},
		{"gpu reset", fxGPUReset, "gpu_reset", true, "0000:43:00.0"},
		{"gpu reset failed", fxResetFailed, "gpu_reset_failed", true, "0000:43:00.0"},
		{"poison consumption", fxPoison, "ras_poison_consumption", true, "0000:03:00.0"},
		{"uncorrectable", fxUncorrectable, "ras_uncorrectable", true, "0000:03:00.0"},
		{"bad page threshold", fxBadPages, "bad_page_threshold_exceeded", true, "0000:03:00.0"},
		{"bad page threshold near", fxBadPagesNear, "bad_page_threshold_near", false, ""},
		{"poison creation", fxPoisonCreated, "ras_poison_creation", true, "0000:03:00.0"},
		{"sw thermal critical", fxSWCTF, "thermal_critical", true, "0000:03:00.0"},
		{"hw thermal critical", fxHWCTF, "thermal_critical", true, "0000:03:00.0"},
		{"kfd evict failed", fxKFDEvict, "kfd_eviction_failed", true, "0000:03:00.0"},
		{"kfd evict failed without device prefix", fxKFDEvictPid, "kfd_eviction_failed", true, kmwNoDevice},
		{"smu", fxSMU, "smu_failure", true, "0000:03:00.0"},
		{"page fault is an application class", fxPageFault, "gpu_page_fault", false, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := classifyAll(tc.line)
			if s.AMDClasses[tc.class] != 1 {
				t.Fatalf("class %q not recorded: %v", tc.class, s.AMDClasses)
			}
			if tc.fatal {
				if s.AMDFatal != 1 || s.FatalDevice[tc.device][tc.class] != 1 {
					t.Errorf("fatal=%d devices=%v, want 1 on %s", s.AMDFatal, s.FatalDevice, tc.device)
				}
			} else if s.AMDFatal != 0 || len(s.FatalDevice) != 0 {
				t.Errorf("non-fatal class counted fatal: %d %v", s.AMDFatal, s.FatalDevice)
			}
		})
	}
}

func TestAMDGPUUnrelatedLinesAreNotClassified(t *testing.T) {
	s := classifyAll(
		"amdgpu 0000:03:00.0: amdgpu: RAS: ras features enabled",
		fxResetOK,
		"amdgpu 0000:03:00.0: amdgpu: SMU is initialized successfully!",
		"some other driver: ring buffer timeout on eth0",
	)
	if s.AMDFatal != 0 || len(s.AMDClasses) != 0 {
		t.Errorf("informational lines classified: %v fatal=%d", s.AMDClasses, s.AMDFatal)
	}
}

func TestXidClassesAndAttribution(t *testing.T) {
	s := classifyAll(
		"NVRM: Xid (PCI:0000:01:00): 13, pid=1234, Graphics SM Warp Exception",
		"NVRM: Xid (PCI:0000:01:00): 48, pid=0, DBE (double bit error) ECC Error",
		"NVRM: Xid (PCI:0000:02:00): 79, GPU has fallen off the bus.",
		"NVRM: Xid (PCI:0000:02:00): 79, GPU has fallen off the bus.",
		"NVRM: Xid (PCI:0000:02:00): 63, Row remapping event",
		"NVRM: Xid (PCI:0000:02:00): 64, Row remapping failure",
		"NVRM: Xid: 119, GSP RPC timeout",
		"NVRM: Xid (PCI:0000:03:00): 9999, unknown code",
	)
	if s.XidFatal != 5 { // 48, 79, 79, 64, 119
		t.Errorf("xidFatal = %d, want 5", s.XidFatal)
	}
	if got, want := s.XidCodesLabel(), "13x1,48x1,63x1,64x1,79x2,119x1,9999x1"; got != want {
		t.Errorf("codes = %q, want %q", got, want)
	}
	if s.FatalDevice["0000:01:00.0"]["xid48:ecc_double_bit"] != 1 {
		t.Errorf("48 not attributed to GPU 1: %v", s.FatalDevice)
	}
	if s.FatalDevice["0000:02:00.0"]["xid79:fell_off_bus"] != 2 || s.FatalDevice["0000:02:00.0"]["xid64:row_remap_failed"] != 1 {
		t.Errorf("79/64 not attributed to GPU 2: %v", s.FatalDevice)
	}
	if s.FatalDevice[kmwNoDevice]["xid119:gsp_rpc_timeout"] != 1 {
		t.Errorf("a PCI-less Xid must land in %q: %v", kmwNoDevice, s.FatalDevice)
	}
	if _, bad := s.FatalDevice["0000:03:00.0"]; bad {
		t.Error("an unclassified code must not be fatal")
	}
}

func TestXidTableEverySourceCited(t *testing.T) {
	for code, row := range kmwXidTable {
		if row.class == "" || row.source == "" {
			t.Errorf("xid %d row lacks class or source", code)
		}
	}
	for _, s := range kmwAMDGPUSigs {
		if s.class == "" || s.source == "" {
			t.Errorf("amdgpu row %q lacks class or source", s.class)
		}
	}
}

// End to end: a fatal event on one device of two is a runner-level Fail, names
// the device, and the evidence reaches stdout.
func TestRunFatalAMDGPUEventFailsAndNamesDevice(t *testing.T) {
	f := newE2EFixture(t, healthyGPU(), "0")
	f.logDuringWindow(t, "3,9,9,-;"+fxRingTimeout+"\n3,10,9,-;"+fxRingTimeout+"\n")
	var buf bytes.Buffer
	code := run(f.cfg, &buf)
	out := buf.String()
	if code != exitFail {
		t.Fatalf("exit = %d, want Fail:\n%s", code, out)
	}
	for _, want := range []string{
		"amdgpu_fatal_count=2\n",
		"amdgpu_signatures=ring_timeoutx2\n",
		"kernel_fatal_devices=0000:03:00.0=ring_timeoutx2\n",
		"xid_fatal_count=0\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
	if !strings.Contains(out, "HOST_HEALTH_FAULT: ") || !strings.Contains(out, "amdgpu_fatal_count=2") {
		t.Errorf("verdict must name amdgpu_fatal_count:\n%s", out)
	}
}

func TestRunNonFatalSignaturesDoNotFail(t *testing.T) {
	f := newE2EFixture(t, healthyGPU(), "0")
	f.logDuringWindow(t, "3,9,9,-;"+fxRingSoft+"\n3,10,9,-;"+fxPageFault+"\n")
	var buf bytes.Buffer
	if code := run(f.cfg, &buf); code != exitPass {
		t.Fatalf("exit = %d, want Pass:\n%s", code, buf.String())
	}
	if !strings.Contains(buf.String(), "amdgpu_fatal_count=0\n") {
		t.Errorf("zero must still print:\n%s", buf.String())
	}
}

func TestRunFatalXidIsCountedAndAttributed(t *testing.T) {
	f := newE2EFixture(t, healthyGPU(), "0")
	f.logDuringWindow(t, "3,9,9,-;NVRM: Xid (PCI:0000:01:00): 48, DBE\n")
	var buf bytes.Buffer
	code := run(f.cfg, &buf)
	out := buf.String()
	if code != exitFail {
		t.Fatalf("exit = %d, want Fail:\n%s", code, out)
	}
	for _, want := range []string{"xid_fatal_count=1\n", "xid_codes=48x1\n", "kernel_fatal_devices=0000:01:00.0=xid48:ecc_double_bitx1\n"} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
}

// The new keys must reach the operator under their registered names.
func TestSignatureKeysReachRegisteredNames(t *testing.T) {
	f := newE2EFixture(t, healthyGPU(), "0")
	f.logDuringWindow(t, "3,9,9,-;"+fxRingTimeout+"\n3,10,9,-;NVRM: Xid (PCI:0000:01:00): 79, off bus\n")
	var buf bytes.Buffer
	code := run(f.cfg, &buf)
	res := runner.Parse("host-health", buf.String(), code)
	for name, want := range map[string]string{"amdgpuFatalEvents": "1", "xidFatalEvents": "1", "xidCodes": "79x1"} {
		if res.Metrics[name] != want {
			t.Errorf("%s = %q, want %q", name, res.Metrics[name], want)
		}
		if _, ok := contract.Lookup(name); !ok {
			t.Errorf("%s is not registered", name)
		}
	}
	for _, name := range []string{"amdgpuSignatures", "kernelFatalDevices"} {
		if _, ok := res.Metrics[name]; !ok {
			t.Errorf("%s missing", name)
		}
		if _, ok := contract.Lookup(name); !ok {
			t.Errorf("%s is not registered", name)
		}
	}
}

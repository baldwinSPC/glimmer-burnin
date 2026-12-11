// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// Kernel-log signature table: what a kernel-log line MEANS, how bad it is, and
// which PCI device it is about.
//
// Before this table the probe knew one thing about an Xid ("it is one") and one
// thing about amdgpu ("it says reset or RAS"). A node-wide count cannot tell an
// application's out-of-bounds access (Xid 13) from a double-bit ECC error
// (Xid 48), and cannot say WHICH GPU of eight is dying. Here every recognised
// line gets a class, a severity and, when the line names one, a PCI address.
//
// Severity is deliberately coarse:
//
//	sevInfo   recorded and counted as a class, never gates (an application fault,
//	          a recovery that succeeded)
//	sevWarn   hardware-adjacent and worth a human's eyes, never gates on its own
//	sevFatal  the hardware or its firmware reported damage or an unrecovered
//	          failure; counted in xidFatalEvents / amdgpuFatalEvents
//
// The table is DATA. A new signature is a new row plus a fixture line in
// kernsig_test.go quoting the upstream source it was written from; nothing else
// changes. A line that matches no row is not an error: it falls through to the
// older heuristics in kernlog.go, so the table can only add precision.
//
// Sources are cited per row. The amdgpu strings are the format strings in the
// upstream Linux kernel tree under drivers/gpu/drm/amd/ (amdgpu_job.c,
// amdgpu_device.c, amdgpu_ras.c, amdgpu_ras_eeprom.c, gmc_v9_0.c,
// pm/swsmu/smu_cmn.c), read from the master branch. The Xid classes follow the
// vendor's published Xid catalog (docs.nvidia.com/deploy/xid-errors, "Analyzing
// Xid Errors with the Xid Catalog"), using its Tenant In-Operation Action as the
// severity input: RESET_GPU / CONTACT_SUPPORT is fatal, RESTART_APP / IGNORE is
// not.
//
// NOT VERIFIED AGAINST CAPTURED INSTINCT LOGS. The row strings are upstream
// source, not a capture; a driver release can reword one, and a row that stops
// matching reads as a clean node. Capture-backed fixtures are the follow-up.

type sigSeverity int

const (
	sevInfo sigSeverity = iota
	sevWarn
	sevFatal
)

// xidClass is one row of the Xid table, keyed by code.
type xidClass struct {
	class    string
	severity sigSeverity
	source   string
}

const xidCatalog = "NVIDIA Xid Catalog (docs.nvidia.com/deploy/xid-errors/analyzing-xid-catalog.html)"

// xidTable maps an Xid code to its class. A code absent from the table is
// "unclassified" and non-fatal: guessing a severity for a code nobody reviewed
// would condemn nodes (or clear them) on nothing.
//
// Xid 63 and 64 are split by STATE, as the catalog does: 63 is a row remap that
// was recorded (the repair mechanism working; the remap counters gate the
// actionable states), 64 is a remap that FAILED.
var xidTable = map[int]xidClass{
	13:  {"graphics_exception", sevInfo, xidCatalog + ": 13, RESTART_APP"},
	31:  {"gpu_page_fault", sevInfo, xidCatalog + ": 31, RESTART_APP"},
	43:  {"app_software_fault", sevInfo, xidCatalog + ": 43, IGNORE"},
	45:  {"app_teardown", sevInfo, xidCatalog + ": 45, RESTART_APP"},
	48:  {"ecc_double_bit", sevFatal, xidCatalog + ": 48, double bit ECC error"},
	63:  {"row_remap_recorded", sevWarn, xidCatalog + ": 63, RESET_GPU_DEFERRED"},
	64:  {"row_remap_failed", sevFatal, xidCatalog + ": 64, RESET_GPU"},
	74:  {"nvlink_error", sevFatal, xidCatalog + ": 74, WORKFLOW_NVLINK_ERR"},
	79:  {"fell_off_bus", sevFatal, xidCatalog + ": 79, CONTACT_SUPPORT"},
	92:  {"ecc_single_bit_rate", sevWarn, xidCatalog + ": 92, high single-bit ECC rate"},
	94:  {"ecc_contained", sevFatal, xidCatalog + ": 94, contained memory error"},
	95:  {"ecc_uncontained", sevFatal, xidCatalog + ": 95, RESET_GPU"},
	119: {"gsp_rpc_timeout", sevFatal, xidCatalog + ": 119, RESET_GPU"},
	120: {"gsp_error", sevFatal, xidCatalog + ": 120, RESET_GPU"},
	140: {"ecc_unrecovered", sevFatal, xidCatalog + ": 140, RESET_GPU"},
}

// xidLine pulls the PCI address and code out of an Xid line:
//
//	NVRM: Xid (PCI:0000:01:00): 13, pid=1234, Graphics SM Warp Exception
//
// The PCI clause is optional (older drivers print "NVRM: Xid: 79"); without it
// the event is still classified and counted, attributed to no device.
var xidLine = regexp.MustCompile(`(?i)NVRM:\s*Xid\s*(?:\(PCI:([0-9a-f]{4}:[0-9a-f]{2}:[0-9a-f]{2}(?:\.[0-7])?)\))?\s*:\s*(\d+)`)

// amdgpuSig is one row of the amdgpu table.
type amdgpuSig struct {
	class    string
	severity sigSeverity
	re       *regexp.Regexp
	source   string
}

// amdgpuSigs is ordered: the FIRST matching row wins, so a narrower row
// ("soft recovered") must precede the wider one it is a case of.
var amdgpuSigs = []amdgpuSig{
	{"ring_timeout_recovered", sevWarn, regexp.MustCompile(`ring \S+ timeout, but soft recovered`),
		`amdgpu_job.c: "ring %s timeout, but soft recovered\n"`},
	{"ring_timeout", sevFatal, regexp.MustCompile(`ring \S+ timeout\b`),
		`amdgpu_job.c: "ring %s timeout, signaled seq=%u, emitted seq=%u\n"`},
	{"gpu_reset_failed", sevFatal, regexp.MustCompile(`GPU reset\(\d+\) failed|GPU Recovery Failed|Ring \S+ reset failed`),
		`amdgpu_device.c: "GPU reset(%d) failed with error %d\n"; amdgpu_job.c: "GPU Recovery Failed: %d\n", "Ring %s reset failed\n"`},
	{"gpu_reset", sevFatal, regexp.MustCompile(`GPU reset\S* begin`),
		`amdgpu_device.c amdgpu_device_gpu_recover(): "GPU %s begin!. Source:  %d\n"`},
	{"ras_poison_consumption", sevFatal, regexp.MustCompile(`RAS poison consumption`),
		`amdgpu_ras.c: "GPU reset for %s RAS poison consumption is issued!\n"`},
	{"ras_uncorrectable", sevFatal, regexp.MustCompile(`\d+ (?:new )?uncorrectable hardware errors detected`),
		`amdgpu_ras.c: "%lld new uncorrectable hardware errors detected in %s block\n"`},
	{"bad_page_threshold_exceeded", sevFatal, regexp.MustCompile(`RAS records:\d+ exceed threshold|Saved bad pages \d+ reaches threshold`),
		`amdgpu_ras_eeprom.c: "RAS records:%d exceed threshold:%d", "Saved bad pages %d reaches threshold value %d\n"`},
	{"bad_page_threshold_near", sevWarn, regexp.MustCompile(`RAS records:\d+ exceeds 90% of threshold`),
		`amdgpu_ras_eeprom.c: "RAS records:%u exceeds 90%% of threshold:%d"`},
	{"smu_failure", sevFatal, regexp.MustCompile(`SMU: No response|SMU is in hanged state|SMU: bus error`),
		`pm/swsmu/smu_cmn.c: "SMU: No response", "SMU is in hanged state, failed to send smu message!", "SMU: bus error for message: ..."`},
	{"smu_busy", sevWarn, regexp.MustCompile(`SMU: I'm very busy`),
		`pm/swsmu/smu_cmn.c: "SMU: I'm very busy"`},
	{"gpu_page_fault", sevInfo, regexp.MustCompile(`page fault \(src_id:\d+ ring:\d+ vmid:\d+ pasid:\d+\)`),
		`gmc_v9_0.c: "[%s] %s page fault (src_id:%u ring:%u vmid:%u pasid:%u)\n"`},
}

// amdgpuDevice names the device in a kernel dev_err prefix:
//
//	amdgpu 0000:03:00.0: amdgpu: ring gfx_0.0.0 timeout, ...
var amdgpuDevice = regexp.MustCompile(`amdgpu\s+([0-9a-f]{4}:[0-9a-f]{2}:[0-9a-f]{2}\.[0-7]):`)

// noDevice is the attribution of a line that names no PCI address. It is kept
// as its own bucket rather than dropped: an unattributed fatal event still
// fails the node.
const noDevice = "unattributed"

// normalizePCI gives a PCI address one spelling: lower case, with a function
// number. The Xid line prints domain:bus:device and sysfs prints
// domain:bus:device.function; a missing function means function 0.
func normalizePCI(addr string) string {
	addr = strings.ToLower(addr)
	if !strings.Contains(addr, ".") {
		addr += ".0"
	}
	return addr
}

// sigTally accumulates classified events over one scan.
type sigTally struct {
	xidFatal    int64
	amdFatal    int64
	xidCodes    map[int]int64               // every Xid code seen, fatal or not
	amdClasses  map[string]int64            // every amdgpu class seen
	fatalDevice map[string]map[string]int64 // PCI address -> class -> fatal count
}

func (t *sigTally) bump(device, class string) {
	if t.fatalDevice == nil {
		t.fatalDevice = map[string]map[string]int64{}
	}
	if t.fatalDevice[device] == nil {
		t.fatalDevice[device] = map[string]int64{}
	}
	t.fatalDevice[device][class]++
}

// classify folds one kernel message into the tally.
func (t *sigTally) classify(m string) {
	if sm := xidLine.FindStringSubmatch(m); sm != nil {
		code, err := strconv.Atoi(sm[2])
		if err != nil {
			return
		}
		if t.xidCodes == nil {
			t.xidCodes = map[int]int64{}
		}
		t.xidCodes[code]++
		if row, ok := xidTable[code]; ok && row.severity == sevFatal {
			t.xidFatal++
			dev := noDevice
			if sm[1] != "" {
				dev = normalizePCI(sm[1])
			}
			t.bump(dev, "xid"+sm[2]+":"+row.class)
		}
		return
	}
	if !strings.Contains(m, "amdgpu") && !strings.Contains(m, "SMU") && !strings.Contains(m, "RAS") {
		return
	}
	for _, s := range amdgpuSigs {
		if !s.re.MatchString(m) {
			continue
		}
		if t.amdClasses == nil {
			t.amdClasses = map[string]int64{}
		}
		t.amdClasses[s.class]++
		if s.severity == sevFatal {
			t.amdFatal++
			dev := noDevice
			if dm := amdgpuDevice.FindStringSubmatch(m); dm != nil {
				dev = normalizePCI(dm[1])
			}
			t.bump(dev, s.class)
		}
		return
	}
}

// xidCodesLabel renders "48x2,79x1", codes ascending. Empty when none.
func (t sigTally) xidCodesLabel() string {
	codes := make([]int, 0, len(t.xidCodes))
	for c := range t.xidCodes {
		codes = append(codes, c)
	}
	sort.Ints(codes)
	parts := make([]string, 0, len(codes))
	for _, c := range codes {
		parts = append(parts, strconv.Itoa(c)+"x"+strconv.FormatInt(t.xidCodes[c], 10))
	}
	return strings.Join(parts, ",")
}

// amdClassesLabel renders "ring_timeoutx2,gpu_resetx1", sorted by class.
func (t sigTally) amdClassesLabel() string {
	return joinCounts(t.amdClasses)
}

// fatalDevicesLabel renders the per-device attribution of fatal events:
// "0000:01:00.0=xid48:ecc_double_bitx1;0000:03:00.0=ring_timeoutx2". Sorted, so
// two runs on one node diff cleanly.
func (t sigTally) fatalDevicesLabel() string {
	devs := make([]string, 0, len(t.fatalDevice))
	for d := range t.fatalDevice {
		devs = append(devs, d)
	}
	sort.Strings(devs)
	parts := make([]string, 0, len(devs))
	for _, d := range devs {
		parts = append(parts, d+"="+joinCounts(t.fatalDevice[d]))
	}
	return strings.Join(parts, ";")
}

func joinCounts(m map[string]int64) string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, k+"x"+strconv.FormatInt(m[k], 10))
	}
	return strings.Join(parts, ",")
}

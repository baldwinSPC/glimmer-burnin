// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

// Package kernsig is the single table of kernel-log signatures: what a line in
// the kernel log means, how bad it is, and which PCI device it is about.
//
// It is the source of truth for consumers that cannot import it at run time:
// the Go runners that watch the kernel log (host-health and the load runners
// listed in internal/kernsigstamp.GoTargets, through zz_kernsig.go), the soak
// family's kmsg/kmsg_watch.h (C++, through kernsig_table.h) and cpu-bench's host
// machine-check count (kmsg/machine_check_table.h). The Go copy also carries
// MachineChecks and MemoryLocations, which memory-stress and memory-retention
// use to corroborate a SIGBUS with a machine check and name the DIMM or
// channel. Every copy is written by
// `go run ./hack/kernsigstamp` and held byte-identical to it by a test in
// internal/kernsigstamp. Edit the table here, regenerate, commit the output.
// There is no other signature table in the repository.
//
// Patterns are written in the subset RE2 (Go) and ECMAScript (C++ std::regex)
// both accept: no inline flags, no lookaround, only (?:...) groups, \d \S \b.
// A test enforces the subset. Matching is case-sensitive, except XidLine,
// XidAny and the Hosts rows marked Fold.
//
// ONE CLASS PER LINE. A line is classified once, by the first family that
// claims it, in this order: an Xid (XidLine, else XidAny), then the AMDGPUs
// rows, then the Hosts rows, each table first-match-wins. Every counter a
// consumer emits is derived from that one classification, and
// testdata/kmsg/classes.tsv pins it for a corpus both languages run.
//
// Sources are cited per row. The amdgpu strings are format strings in the
// upstream Linux kernel tree, read from the master branch; the Xid classes
// follow the vendor's published Xid catalog, using its "Tenant In-Operation
// Action" as the severity input (RESET_GPU or CONTACT_SUPPORT is fatal,
// RESTART_APP or IGNORE is not).
//
// NOT VERIFIED AGAINST CAPTURED HARDWARE LOGS. A driver release can reword a
// message, and a row that stops matching reads as a clean node.
package kernsig

// Severity is deliberately coarse.
type Severity int

const (
	// Info is recorded as a class and never gates: an application fault, or a
	// recovery that succeeded.
	Info Severity = iota
	// Warn is worth a human's eyes and never gates on its own.
	Warn
	// Fatal means the hardware or its firmware reported damage or an
	// unrecovered failure.
	Fatal
)

// NoDevice is the attribution of a line that names no PCI address. It is its
// own bucket, never dropped: an unattributed fatal event still fails a node.
const NoDevice = "unattributed"

// XidLine pulls the PCI address (optional) and code out of an Xid line, matched
// case-insensitively:
//
//	NVRM: Xid (PCI:0000:01:00): 13, pid=1234, Graphics SM Warp Exception
//
// Older drivers print "NVRM: Xid: 79" with no PCI clause.
const XidLine = `NVRM:\s*Xid\s*(?:\(PCI:([0-9a-f]{4}:[0-9a-f]{2}:[0-9a-f]{2}(?:\.[0-7])?)\))?\s*:\s*(\d+)`

// SXidLine pulls the NVSwitch's PCI address, the SXid code, its severity word
// and the switch port (when printed) out of an NVSwitch error line, matched
// case-insensitively. The format is the one the Fabric Manager user guide
// documents ("Runtime NVSwitch and GPU Errors", NVSwitch SXid Errors:
// https://docs.nvidia.com/datacenter/tesla/fabric-manager-user-guide/index.html):
//
//	nvidia-nvswitchX: SXid (PCI:<switch_pci_bdf>): <SXid_Value>, <Fatal or Non-Fatal>, <Link No> <Error Description>
//	nvidia-nvswitch3: SXid (PCI:0000:c1:00.0): 28006, Non-fatal, Link 46 MC TS crumbstore MCTO (First)
//
// The guide's follow-on lines for one event ("28006, Severity 0 Engine
// instance 46 ...", "28006, Data {...}") carry no severity word and do not
// match, so one event counts once here. CLASSIFICATION stays with the Hosts
// rows (sxid_fatal, sxid); this only names the code, switch and link for the
// evidence. The guide: a non-fatal SXid is "for informational purposes only";
// a fatal one on an access link is "propagated to the GPU" (which "might
// report Xid 74 and Xid 45"), and on a trunk link aborts every CUDA job. It
// also says SXids are "no longer applicable to DGX B200/B300 and NVIDIA HGX
// B200/B300 systems", where switch errors come through NVSDM instead, so on
// those this matches nothing by design.
const SXidLine = `\bSXid\s*\(PCI:([0-9a-f]{4}:[0-9a-f]{2}:[0-9a-f]{2}(?:\.[0-7])?)\)\s*:\s*(\d+),\s*(fatal|non-fatal)\b(?:,\s*Link\s+(\d+))?`

// XidAny is the loose Xid test, matched case-insensitively: a line that says
// "NVRM: Xid" but whose shape defeats XidLine (a driver generation that moved
// the code) is still an Xid. It is classed XidUnparsed, never dropped: a scan
// that silently stops counting Xids after a driver upgrade is worse than one
// that cannot name the code.
const XidAny = `NVRM:\s*Xid`

// XidUnparsed is the class of a line XidAny matches and XidLine does not;
// XidUnclassified the class of a parsed code with no row in Xids. Both are
// Info.
const (
	XidUnparsed     = "unparsed"
	XidUnclassified = "unclassified"
)

// PCIAddress finds the first PCI address in a line, for the evidence record of
// a Hosts-table event. It is NOT attribution: only the Xid and amdgpu families
// attribute a fatal line to a device, through XidLine and AMDGPUDevice.
const PCIAddress = `\b[0-9a-fA-F]{4}:[0-9a-fA-F]{2}:[0-9a-fA-F]{2}(?:\.[0-7])?\b`

// AMDGPUDevice names the device in a kernel dev_err prefix:
//
//	amdgpu 0000:03:00.0: amdgpu: ring comp_1.0.0 timeout, ...
const AMDGPUDevice = `amdgpu\s+([0-9a-f]{4}:[0-9a-f]{2}:[0-9a-f]{2}\.[0-7]):`

// Xid is one row of the Xid table.
type Xid struct {
	Code     int
	Class    string
	Severity Severity
	Source   string
}

const xidCatalog = "NVIDIA Xid Catalog (docs.nvidia.com/deploy/xid-errors/analyzing-xid-catalog.html)"

// Xids maps an Xid code to its class. A code absent here is unclassified and
// non-fatal: guessing a severity for a code nobody reviewed would condemn nodes
// (or clear them) on nothing. 63 and 64 are split by STATE, as the catalog
// does: 63 is a row remap that was recorded (the repair mechanism working; the
// remap counters gate the actionable states), 64 is a remap that FAILED.
var Xids = []Xid{
	{13, "graphics_exception", Info, xidCatalog + ": 13, RESTART_APP"},
	{31, "gpu_page_fault", Info, xidCatalog + ": 31, RESTART_APP"},
	{43, "app_software_fault", Info, xidCatalog + ": 43, IGNORE"},
	{45, "app_teardown", Info, xidCatalog + ": 45, RESTART_APP"},
	{48, "ecc_double_bit", Fatal, xidCatalog + ": 48, double bit ECC error"},
	{63, "row_remap_recorded", Warn, xidCatalog + ": 63, RESET_GPU_DEFERRED"},
	{64, "row_remap_failed", Fatal, xidCatalog + ": 64, RESET_GPU"},
	{74, "nvlink_error", Fatal, xidCatalog + ": 74, WORKFLOW_NVLINK_ERR"},
	{79, "fell_off_bus", Fatal, xidCatalog + ": 79, CONTACT_SUPPORT"},
	{92, "ecc_single_bit_rate", Warn, xidCatalog + ": 92, high single-bit ECC rate"},
	{94, "ecc_contained", Fatal, xidCatalog + ": 94, contained memory error"},
	{95, "ecc_uncontained", Fatal, xidCatalog + ": 95, RESET_GPU"},
	{119, "gsp_rpc_timeout", Fatal, xidCatalog + ": 119, RESET_GPU"},
	{120, "gsp_error", Fatal, xidCatalog + ": 120, RESET_GPU"},
	{140, "ecc_unrecovered", Fatal, xidCatalog + ": 140, RESET_GPU"},
}

// AMDGPU is one row of the amdgpu table.
type AMDGPU struct {
	Class    string
	Severity Severity
	Pattern  string
	// Requires, when non-empty, is a substring the line must contain before the
	// pattern is tried: a cheap guard against a generic pattern matching another
	// driver's line, and against running every regex on every kernel message.
	Requires string
	Source   string
}

// AMDGPUs is ORDERED: the FIRST matching row wins, so a narrower row ("soft
// recovered") must precede the wider one it is a case of.
var AMDGPUs = []AMDGPU{
	{"ring_timeout_recovered", Warn, `ring \S+ timeout, but soft recovered`, "amdgpu",
		`amdgpu_job.c amdgpu_job_timedout(): "ring %s timeout, but soft recovered\n"`},
	{"ring_timeout", Fatal, `ring \S+ timeout\b`, "amdgpu",
		`amdgpu_job.c amdgpu_job_timedout(): "ring %s timeout, signaled seq=%u, emitted seq=%u\n"`},
	{"gpu_reset_failed", Fatal, `GPU reset\(\d+\) failed|GPU Recovery Failed|Ring \S+ reset failed`, "amdgpu",
		`amdgpu_device.c amdgpu_device_sched_resume(): "GPU reset(%d) failed with error %d\n"; amdgpu_job.c: "GPU Recovery Failed: %d\n", "Ring %s reset failed\n"`},
	{"gpu_reset", Fatal, `GPU reset\S* begin`, "amdgpu",
		`amdgpu_device.c amdgpu_device_gpu_recover(): "GPU %s begin!. Source:  %d\n"`},
	{"ras_poison_creation", Fatal, `Poison is created`, "",
		`amdgpu_ras.c amdgpu_ras_interrupt_poison_creation_handler(): RAS_EVENT_LOG "Poison is created\n"`},
	{"ras_poison_consumption", Fatal, `RAS poison consumption`, "amdgpu",
		`amdgpu_ras.c amdgpu_ras_interrupt_poison_consumption_handler(): "GPU reset for %s RAS poison consumption is issued!\n"`},
	{"ras_uncorrectable", Fatal, `\d+ (?:new )?uncorrectable hardware errors detected`, "amdgpu",
		`amdgpu_ras.c: "%lld new uncorrectable hardware errors detected in %s block\n"`},
	{"bad_page_threshold_exceeded", Fatal, `RAS records:\d+ exceed threshold|Saved bad pages \d+ reaches threshold`, "amdgpu",
		`amdgpu_ras_eeprom.c amdgpu_ras_eeprom_check_err_threshold(), amdgpu_ras_eeprom_update_header(): "RAS records:%d exceed threshold:%d", "Saved bad pages %d reaches threshold value %d\n"`},
	{"bad_page_threshold_near", Warn, `RAS records:\d+ exceeds 90% of threshold`, "amdgpu",
		`amdgpu_ras_eeprom.c amdgpu_ras_eeprom_check(): "RAS records:%u exceeds 90%% of threshold:%d"`},
	{"smu_failure", Fatal, `SMU: No response|SMU is in hanged state|SMU: bus error`, "SMU",
		`pm/swsmu/smu_cmn.c: "SMU: No response", "SMU is in hanged state, failed to send smu message!", "SMU: bus error for message: ..."`},
	{"smu_busy", Warn, `SMU: I'm very busy`, "SMU",
		`pm/swsmu/smu_cmn.c: "SMU: I'm very busy"`},
	{"thermal_critical", Fatal, `GPU over temperature range\(SW CTF\) detected|GPU HW Critical Temperature Fault|System is going to shutdown due to GPU (?:SW|HW) CTF`, "GPU",
		`pm/swsmu/amdgpu_smu.c smu_swctf_delayed_work_handler(): "ERROR: GPU over temperature range(SW CTF) detected!\n", "ERROR: System is going to shutdown due to GPU SW CTF!\n"; pm/swsmu/smu13/smu_v13_0.c smu_v13_0_irq_process(): "ERROR: GPU HW Critical Temperature Fault(aka CTF) detected!\n", "ERROR: System is going to shutdown due to GPU HW CTF!\n"`},
	{"kfd_eviction_failed", Fatal, `Failed to (?:evict|restore)(?: process)? queues|Restore process pid \d+ failed during resume`, "",
		`amdkfd/kfd_process.c kfd_process_evict_queues(), kfd_process_restore_queues(), evict_process_worker(), restore_process_helper(), kfd_resume_all_processes(): "Failed to evict process queues\n", "Failed to restore process queues\n", "Failed to evict queues of process pid %d\n", "Failed to restore queues of process pid %d\n", "Restore process pid %d failed during resume\n"`},
	{"gpu_page_fault", Info, `page fault \(src_id:\d+ ring:\d+ vmid:\d+ pasid:\d+\)`, "amdgpu",
		`gmc_v9_0.c: "[%s] %s page fault (src_id:%u ring:%u vmid:%u pasid:%u)\n"`},
}

// Host is one row of the host table: everything in the kernel log that is not
// an Xid or an amdgpu driver message. NVSwitch, PCIe AER, machine checks,
// EDAC, firmware-first (GHES) records, NIC firmware health, NVMe, and the
// kernel's own distress (lockups, stalls, OOM kills, panics).
type Host struct {
	Class    string
	Severity Severity
	// Counter is the per-class counter a consumer emits as kmsg_<Counter>_events.
	// Several rows can share one (the fatal and non-fatal SXid rows both count
	// as sxid). Empty: the row feeds only the aggregates below.
	Counter string
	// HW marks a hardware-reported event, counted in kernel_hw_errors (an
	// evidence-only aggregate). The kernel's own distress is not hardware.
	HW bool
	// Fold matches case-insensitively.
	Fold     bool
	Pattern  string
	Requires string // as AMDGPU.Requires; case-sensitive
	Source   string
}

const (
	srcGlimmerHost = "carried over from host-health's kernel-log heuristics (GHES behaviour measured on a DGX Spark boot log)"
	srcAER         = "drivers/pci/pcie/aer.c: \"%s%s error message received from %04x:%02x:%02x.%d\", \"PCIe Bus Error: severity=%s, type=%s, (%s)\""
	srcMCE         = "arch/x86/kernel/cpu/mce/core.c: \"Machine check events logged\", \"Machine Check Exception: ...\", mce_panic(\"Fatal machine check\")"
	srcEDAC        = "drivers/edac/edac_mc.c edac_mc_handle_error(): \"%d CE ...\" / \"%d UE ...\""
	srcSXid        = "NVSwitch driver: \"SXid (PCI:%s): %d, Fatal|Non-fatal, ...\"; format per the Fabric Manager user guide, NVSwitch SXid Errors (https://docs.nvidia.com/datacenter/tesla/fabric-manager-user-guide/index.html)"
)

// Hosts is ORDERED, first match wins: a narrower or more severe row precedes
// the wider one it is a case of (an AER Uncorrected (Fatal) report before the
// catch-all AER error row, an uncorrected machine check before the plain one,
// the GHES severity field before the bare "[Hardware Error]" prefix).
var Hosts = []Host{
	// NVSwitch. ", Non-fatal," must not read as fatal: the comma-space-fatal anchor excludes it.
	{"sxid_fatal", Fatal, "sxid", true, true, `\bSXid\b[^,]*:\s*\d+,\s*fatal\b`, "", srcSXid},
	{"sxid", Warn, "sxid", true, true, `\bSXid\b`, "", srcSXid},
	// An Xid escalated as critical by a line XidAny does not claim.
	{"xid_critical", Fatal, "", false, true, `\bXid\b.*\bcritical\b`, "", srcGlimmerHost},
	// PCIe AER. The catch-all keys on an ERROR report, never the "AER: enabled
	// with IRQ" boot line every root port prints.
	{"aer_uncorrected_fatal", Fatal, "aer_uncorrected", true, true,
		`\bAER:\s*(?:multiple\s+)?uncorrected\s*\(fatal\)|PCIe Bus Error:.*severity=uncorrected\s*\(fatal\)`, "", srcAER},
	{"aer_uncorrected", Warn, "aer_uncorrected", true, true,
		`\bAER:\s*(?:multiple\s+)?uncorrected\s*\((?:non-)?fatal\)|PCIe Bus Error:.*severity=uncorrected`, "", srcAER},
	{"aer_corrected", Info, "aer_corrected", true, true,
		`\bAER:\s*(?:multiple\s+)?corrected\s+error|PCIe Bus Error:.*severity=corrected`, "", srcAER},
	{"aer_error", Info, "", true, true, `pcieport.*\bAER:.*\berror\b`, "", srcAER},
	// Firmware-first (GHES) records state their own severity. "recoverable" is
	// uncorrected-but-handled: the data was lost, the kernel survived.
	{"ghes_uncorrected", Fatal, "", true, true, `event severity:\s*(?:fatal|recoverable)`, "", srcGlimmerHost},
	// Machine checks.
	{"mce_uncorrected", Fatal, "mce_uncorrected", true, true,
		`\bmachine check exception\b|\bfatal machine check\b|\b(?:mce|hardware error\]):.*\buncorrected\b|\bMCE:.*hardware event\b`, "", srcMCE},
	{"mce", Warn, "mce", true, true, `\bmce:|machine check`, "", srcMCE},
	// EDAC. Case-sensitive: "UE"/"CE" are the driver's own tokens.
	{"edac_ue", Warn, "edac_ue", true, false, `\bEDAC\b.*\bUE\b`, "EDAC", srcEDAC},
	{"edac_ce", Info, "edac_ce", true, false, `\bEDAC\b.*\bCE\b`, "EDAC", srcEDAC},
	{"uncorrected_error", Fatal, "", true, true, `\buncorrected error\b`, "", srcGlimmerHost},
	{"uncorrectable_error", Warn, "", true, true, `uncorrectable error`, "", srcGlimmerHost},
	// An amdgpu reset or RAS line no AMDGPUs row names (a success message,
	// a reworded one): evidence that the driver was in recovery.
	{"amdgpu_unclassified", Info, "", true, true, `amdgpu.*(?:gpu reset|ras)`, "", srcGlimmerHost},
	{"hardware_error", Info, "", true, true, `\[hardware error\]`, "", srcGlimmerHost},
	// NIC firmware health and storage.
	{"mlx5_health", Warn, "mlx5_health", true, true,
		`\bmlx5_core\b.*(?:health compromised|fatal error|assert_var|firmware internal error|health poll failed|fw_fatal)`, "", "drivers/net/ethernet/mellanox/mlx5/core/health.c"},
	{"nvme_timeout", Warn, "nvme_timeout", true, true,
		`\bnvme\d*\b.*(?:\btimeout\b|controller is down|resetting controller)`, "", "drivers/nvme/host/core.c, pci.c: \"I/O %d QID %d timeout\", \"controller is down; will reset\""},
	// The kernel's own distress: as likely a symptom of the load as of a part.
	{"kernel_panic", Fatal, "", false, true, `\bkernel panic\b`, "", srcGlimmerHost},
	{"thermal_trip", Warn, "thermal_trip", false, true, `\bcritical temperature reached\b|\btemperature above threshold\b`, "", "drivers/thermal/thermal_core.c"},
	{"soft_lockup", Warn, "soft_lockup", false, true, `\bBUG: soft lockup\b`, "", "kernel/watchdog.c: \"BUG: soft lockup - CPU#%d stuck for %us!\""},
	{"hung_task", Warn, "hung_task", false, true, `\bINFO: task .* blocked for more than \d+ seconds`, "", "kernel/hung_task.c"},
	{"rcu_stall", Warn, "rcu_stall", false, true, `\brcu\b.*\b(?:self-detected stall|detected stalls)\b`, "", "kernel/rcu/tree_stall.h"},
	{"oom_kill", Info, "oom_kill", false, true, `\bout of memory: kill(?:ed)? process\b|\boom-kill:`, "", "mm/oom_kill.c"},
}

// HostCounters lists every Counter the Hosts rows produce, in the order a
// consumer emits them as kmsg_<name>_events.
func HostCounters() []string {
	var out []string
	seen := map[string]bool{}
	for _, h := range Hosts {
		if h.Counter != "" && !seen[h.Counter] {
			seen[h.Counter] = true
			out = append(out, h.Counter)
		}
	}
	return out
}

// MachineCheck is one row of the host machine-check table: a line saying the
// CPU, its caches or its memory controller reported a hardware error. Warn is
// a CORRECTED error (the hardware fixed it and said so); Fatal is an
// UNCORRECTED one. Info is not used here: every row is an error the hardware
// itself reported.
type MachineCheck struct {
	Class    string
	Severity Severity
	Pattern  string
	// Requires is a substring the line must contain before the pattern is
	// tried, as AMDGPU.Requires.
	Requires string
	Source   string
}

// MachineCheckCPU pulls the logical CPU out of an x86 bank record (the
// mce_exception, mce_uncorrected and mce_corrected rows), for attributing it to
// a socket through that CPU's topology/physical_package_id:
//
//	mce: [Hardware Error]: CPU 3: Machine Check: 0 Bank 5: 9c00000000800400
//
// Source: arch/x86/kernel/cpu/mce/core.c __print_mce(), HW_ERR "CPU %d: Machine
// Check%s: ...", where %d is m->extcpu, the kernel's own CPU number and so the
// one sysfs names. The other rows (events logged, GHES, EDAC, memory_failure)
// name no CPU, or name a socket or controller in a driver-specific form that is
// not reliably physical_package_id; they are counted, unattributed.
const MachineCheckCPU = `CPU (\d+): Machine Check`

// MachineChecks is ORDERED, first match wins, like AMDGPUs: the uncorrected
// rows precede the wider corrected row for the same line shape.
//
// The x86 bank record carries MCi_STATUS as sixteen lower-case hex digits. Bit
// 61 is UC (uncorrected), so the FIRST digit holds bits 63..60 (VAL, OVER, UC,
// EN) and UC is set exactly when that digit is one of 2 3 6 7 a b e f. A record
// with " Exception" was raised as #MC (MCG_STATUS.MCIP), which is uncorrected
// whatever its status says.
//
// These count LINES, not events: one corrected x86 event can print a bank
// record and an "events logged" line, and a firmware-first platform can report
// the same memory error through GHES and through EDAC. That inflates a
// corrected count; it never hides one.
var MachineChecks = []MachineCheck{
	{"mce_exception", Fatal, `Machine Check Exception: [0-9a-f]+ Bank \d+: [0-9a-f]{16}`, "Hardware Error",
		`arch/x86/kernel/cpu/mce/core.c __print_mce(): HW_ERR "CPU %d: Machine Check%s: %Lx Bank %d: %016Lx\n", "%s" is " Exception" when MCG_STATUS.MCIP is set`},
	{"mce_uncorrected", Fatal, `Machine Check: [0-9a-f]+ Bank \d+: [2367abef][0-9a-f]{15}`, "Hardware Error",
		`arch/x86/kernel/cpu/mce/core.c __print_mce(): as mce_exception, MCi_STATUS bit 61 (UC) set`},
	{"mce_corrected", Warn, `Machine Check: [0-9a-f]+ Bank \d+: [0-9a-f]{16}`, "Hardware Error",
		`arch/x86/kernel/cpu/mce/core.c __print_mce(): as mce_exception, UC clear`},
	{"mce_events_logged", Warn, `Machine check events logged`, "Hardware Error",
		`arch/x86/kernel/cpu/mce/core.c mce_notify_irq(): HW_ERR "Machine check events logged\n"`},
	{"ghes_uncorrected", Fatal, `\[Hardware Error\]: event severity: (?:recoverable|fatal)\b`, "event severity",
		`drivers/firmware/efi/cper.c cper_estatus_print(): "%s""event severity: %s\n", cper_severity_str(): "recoverable", "fatal"`},
	{"ghes_corrected", Warn, `\[Hardware Error\]: event severity: corrected\b`, "event severity",
		`drivers/firmware/efi/cper.c cper_estatus_print(): as ghes_uncorrected, "corrected"`},
	{"edac_uncorrected", Fatal, `EDAC MC\d+: \d+ UE `, "EDAC",
		`drivers/edac/edac_mc.c edac_ue_error(): edac_mc_printk(mci, KERN_EMERG, "%d UE %s%son %s (...)\n"), prefix "EDAC MC%d: "`},
	{"edac_corrected", Warn, `EDAC MC\d+: \d+ CE `, "EDAC",
		`drivers/edac/edac_mc.c edac_ce_error(): edac_mc_printk(mci, KERN_WARNING, "%d CE %s%son %s (...)\n"), prefix "EDAC MC%d: "`},
	{"memory_failure", Fatal, `Memory failure: 0x[0-9a-f]+: `, "Memory failure",
		`mm/memory-failure.c action_result(): pr_err("%#lx: recovery action for %s: %s\n"), pr_fmt "Memory failure: "`},
}

// MemoryLocation is one row of the memory-location table: a kernel-log line
// that says WHERE a memory error was (the controller and DIMM or channel, or
// the physical page), so a memory runner that corroborates a SIGBUS with a
// machine check can name the part as well.
//
// A location is only as good as the machine-check line it belongs to. A
// consumer keeps one only when its own line, or the latest MachineChecks line
// before it, is UNCORRECTED (Fatal): the GHES and x86 detail lines follow
// their record's header, and a corrected error on another DIMM in the same
// window must not be blamed for the one that killed a process.
type MemoryLocation struct {
	Class string
	// Pattern's capture groups, trimmed and joined with single spaces (empty
	// groups dropped), are the location as printed.
	Pattern  string
	Requires string
	Source   string
}

// MemoryLocations is ORDERED, first match wins.
var MemoryLocations = []MemoryLocation{
	{"edac_dimm", `EDAC (MC\d+): \d+ UE (?:.*? )?on (.+?) \(((?:[a-z]+:-?\d+ )*)`, "EDAC",
		`drivers/edac/edac_mc.c edac_ue_error(): "%d UE %s%son %s (%s page:0x%lx ...)", the DIMM label then the "%s:%d " layer location (branch, channel, slot, csrow), prefix "EDAC MC%d: "`},
	{"ghes_dimm", `\[Hardware Error\]:\s+DIMM location: (\S.*)`, "DIMM location",
		`drivers/firmware/efi/cper.c cper_dimm_err_location(): "DIMM location: %s %s " (SMBIOS bank and device locator), or "not present. DMI handle: 0x%.4x "`},
	{"ghes_node", `\[Hardware Error\]:\s+(node:\s*\d+ .*)`, "Hardware Error",
		`drivers/firmware/efi/cper.c cper_mem_err_location(): "node:%d card:%d module:%d rank:%d bank:%d ..."`},
	{"memory_failure_pfn", `Memory failure: (0x[0-9a-f]+): `, "Memory failure",
		`mm/memory-failure.c action_result(), kill_proc(): pr_fmt "Memory failure: " then "%#lx: " (the page frame number)`},
	{"mce_addr", `\[Hardware Error\]: TSC [0-9a-f]+ ADDR ([0-9a-f]+)`, "Hardware Error",
		`arch/x86/kernel/cpu/mce/core.c __print_mce(): HW_ERR "TSC %llx " then pr_cont("ADDR %llx ") (the physical address)`},
}

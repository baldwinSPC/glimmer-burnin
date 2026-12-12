// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

// Package kernsig is the single table of kernel-log signatures: what a line in
// the kernel log means, how bad it is, and which PCI device it is about.
//
// It is the source of truth for consumers that cannot import it at run time.
// runners/host-health (Go), the soak family's kmsg/kmsg_watch.h (C++) and
// cpu-bench's host machine-check count (kmsg/machine_check_table.h) are built
// from copies of this table written by `go run ./hack/kernsigstamp` and held
// byte-identical to it by a test in internal/kernsigstamp. Edit the table here,
// regenerate, commit the output.
//
// Patterns are written in the subset RE2 (Go) and ECMAScript (C++ std::regex)
// both accept: no inline flags, no lookaround, only (?:...) groups, \d \S \b.
// A test enforces the subset. Matching is case-sensitive, except XidLine.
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

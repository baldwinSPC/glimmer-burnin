// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// NVMe health: the SMART / Health Information log, the firmware revision and
// the temperature, read for every NVMe controller the node exposes.
//
// A drive reporting a critical warning, or accumulating media errors, passes a
// throughput test untroubled, so the throughput runner also asks the drive how
// it is. The reads are the standard library only — the tools that do this
// (nvme-cli, smartmontools) are GPL — and are of two kinds:
//
//   - sysfs and hwmon: model, firmware_rev and the composite temperature. No
//     privilege is needed, so these are available wherever /sys is visible.
//   - the SMART log page, an NVMe ADMIN command issued with an ioctl on the
//     controller's character device (/dev/nvmeN). That needs CAP_SYS_ADMIN and
//     the device node in the container; where either is missing the log is not
//     read and its fields are not reported.
//
// UNREADABLE IS n/a, NEVER ZERO. A field that could not be read is absent from
// the output, and so is an aggregate over drives when ANY drive's value is
// missing: a node with two drives, one unreadable, must not report the other
// one's clean counters as the node's. A gate on an absent metric fails closed.
//
// Nothing privileged is attempted on a node with no NVMe controllers.

const (
	nvmeSysRoot = "/sys/class/nvme"
	nvmeDevRoot = "/dev"

	smartLogLen = 512
)

var controllerName = regexp.MustCompile(`^nvme([0-9]+)$`)

// opt is a value that may not have been read.
type opt[T any] struct {
	v  T
	ok bool
}

func some[T any](v T) opt[T] { return opt[T]{v: v, ok: true} }

// smartLog is the decoded SMART / Health Information log page (log identifier
// 02h). Field offsets are those of the NVMe base specification.
type smartLog struct {
	criticalWarning uint8
	tempC           opt[int] // composite temperature; the log carries Kelvin
	availableSpare  uint8    // percent
	percentUsed     uint8    // percent; the spec allows values above 100
	unsafeShutdowns uint64
	mediaErrors     uint64
	errorLogEntries uint64
}

// parseSmartLog decodes the 512-byte log page.
func parseSmartLog(b []byte) (smartLog, error) {
	if len(b) < smartLogLen {
		return smartLog{}, fmt.Errorf("SMART log is %d bytes, want %d", len(b), smartLogLen)
	}
	s := smartLog{
		criticalWarning: b[0],
		availableSpare:  b[3],
		percentUsed:     b[5],
		unsafeShutdowns: le128(b[144:160]),
		mediaErrors:     le128(b[160:176]),
		errorLogEntries: le128(b[176:192]),
	}
	// Bytes 1-2 are the composite temperature in KELVIN: nvme-cli's JSON shows
	// 314 for a drive at about 41 C, and reading it as Celsius reports a drive
	// that would have melted. Zero means the controller does not report one.
	if k := int(b[1]) | int(b[2])<<8; k != 0 {
		s.tempC = some(k - 273)
	}
	return s, nil
}

// le128 reads a 128-bit little-endian counter, saturating at the largest
// uint64: a count that large is a fault however it is rounded, and wrapping
// would turn it into a small clean-looking one.
func le128(b []byte) uint64 {
	for _, hi := range b[8:16] {
		if hi != 0 {
			return math.MaxUint64
		}
	}
	var v uint64
	for i := 7; i >= 0; i-- {
		v = v<<8 | uint64(b[i])
	}
	return v
}

// driveHealth is one controller's reading; every field may be unread.
type driveHealth struct {
	name     string // nvme0
	model    string
	firmware opt[string]
	tempC    opt[int]

	// From the SMART log; all of them are ok, or none are.
	criticalWarning opt[uint8]
	availableSpare  opt[uint8]
	percentUsed     opt[uint8]
	unsafeShutdowns opt[uint64]
	mediaErrors     opt[uint64]
	errorLogEntries opt[uint64]

	smartErr error // why the log was not read, for the operator's log
}

// readNVMeHealth reads every PCIe NVMe controller under sysRoot. read fetches
// the SMART log from a device node. It is called only when there is at least
// one controller, so a node without NVMe makes no privileged call at all.
func readNVMeHealth(sysRoot, devRoot string, read func(devPath string) ([]byte, error)) []driveHealth {
	entries, err := os.ReadDir(sysRoot)
	if err != nil {
		return nil
	}
	var names []string
	for _, e := range entries {
		if controllerName.MatchString(e.Name()) {
			names = append(names, e.Name())
		}
	}
	sort.Slice(names, func(i, j int) bool { return controllerIndex(names[i]) < controllerIndex(names[j]) })

	var out []driveHealth
	for _, name := range names {
		dir := filepath.Join(sysRoot, name)
		// NVMe over fabrics controllers share this directory and are not local
		// drives. A missing transport file is read as PCIe.
		if tr := readTrimmed(filepath.Join(dir, "transport")); tr != "" && tr != "pcie" {
			continue
		}
		d := driveHealth{name: name, model: readTrimmed(filepath.Join(dir, "model"))}
		if fw := readTrimmed(filepath.Join(dir, "firmware_rev")); fw != "" {
			d.firmware = some(fw)
		}
		if t, ok := hwmonTempC(dir); ok {
			d.tempC = some(t)
		}

		raw, err := read(filepath.Join(devRoot, name))
		if err == nil {
			var s smartLog
			if s, err = parseSmartLog(raw); err == nil {
				d.criticalWarning = some(s.criticalWarning)
				d.availableSpare = some(s.availableSpare)
				d.percentUsed = some(s.percentUsed)
				d.unsafeShutdowns = some(s.unsafeShutdowns)
				d.mediaErrors = some(s.mediaErrors)
				d.errorLogEntries = some(s.errorLogEntries)
				if s.tempC.ok {
					d.tempC = s.tempC
				}
			}
		}
		d.smartErr = err
		out = append(out, d)
	}
	return out
}

func controllerIndex(name string) int {
	n, _ := strconv.Atoi(strings.TrimPrefix(name, "nvme"))
	return n
}

func readTrimmed(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// hwmonTempC reads the composite temperature the kernel's nvme driver exposes
// through hwmon, in millidegrees Celsius. Unlike the SMART log it needs no
// privilege.
func hwmonTempC(ctrlDir string) (int, bool) {
	matches, _ := filepath.Glob(filepath.Join(ctrlDir, "hwmon*", "temp1_input"))
	sort.Strings(matches)
	for _, m := range matches {
		milli, err := strconv.Atoi(readTrimmed(m))
		if err != nil {
			continue
		}
		return int(math.Round(float64(milli) / 1000)), true
	}
	return 0, false
}

// foldAll applies pick to a field of every drive, and reports ok only when EVERY
// drive has the field. Anything less would describe the node by the drives that
// happened to answer.
func foldAll[T any](ds []driveHealth, get func(driveHealth) opt[T], fold func(acc, v T) T) (T, bool) {
	var acc T
	if len(ds) == 0 {
		return acc, false
	}
	for i, d := range ds {
		v := get(d)
		if !v.ok {
			return acc, false
		}
		if i == 0 {
			acc = v.v
		} else {
			acc = fold(acc, v.v)
		}
	}
	return acc, true
}

func maxOf[T int | uint8 | uint64](a, b T) T {
	if b > a {
		return b
	}
	return a
}

func minOf[T int | uint8 | uint64](a, b T) T {
	if b < a {
		return b
	}
	return a
}

func sumOf(a, b uint64) uint64 {
	if a > math.MaxUint64-b {
		return math.MaxUint64
	}
	return a + b
}

func orOf(a, b uint8) uint8 { return a | b }

// nvmeMetric is one key=value line.
type nvmeMetric struct{ key, value string }

// nvmeMetrics turns the readings taken before and after the measurement into the
// metrics to emit. before may be empty or partly unread; after is the reading
// that counts for everything that is a state, and the pair is used where a
// change over the run (media errors) or a peak (temperature) is the point.
func nvmeMetrics(before, after []driveHealth) []nvmeMetric {
	if len(after) == 0 {
		return nil
	}
	var out []nvmeMetric
	add := func(key, value string) { out = append(out, nvmeMetric{key, value}) }

	readable := 0
	for _, d := range after {
		if d.criticalWarning.ok {
			readable++
		}
	}
	// Evidence for how much of what follows could be read at all.
	add("nvmeSmartDrives", strconv.Itoa(readable))

	if v, ok := foldAll(after, func(d driveHealth) opt[uint8] { return d.criticalWarning }, orOf); ok {
		// Bits seen before the run count too: a warning that cleared mid-run
		// was still raised.
		for _, d := range before {
			if d.criticalWarning.ok {
				v |= d.criticalWarning.v
			}
		}
		add("nvmeCriticalWarning", strconv.Itoa(int(v)))
	}
	if v, ok := foldAll(after, func(d driveHealth) opt[uint64] { return d.mediaErrors }, sumOf); ok {
		add("nvmeMediaErrors", strconv.FormatUint(v, 10))
	}
	if v, ok := mediaErrorDelta(before, after); ok {
		add("nvmeMediaErrorsDelta", strconv.FormatUint(v, 10))
	}
	if v, ok := peakTemp(before, after); ok {
		add("nvmeTempC", strconv.Itoa(v))
	}
	if v, ok := foldAll(after, func(d driveHealth) opt[uint8] { return d.percentUsed }, maxOf); ok {
		add("nvmeWearPct", strconv.Itoa(int(v)))
	}
	if v, ok := foldAll(after, func(d driveHealth) opt[uint8] { return d.availableSpare }, minOf); ok {
		add("nvmeAvailableSparePct", strconv.Itoa(int(v)))
	}
	if v, ok := foldAll(after, func(d driveHealth) opt[uint64] { return d.unsafeShutdowns }, sumOf); ok {
		add("nvmeUnsafeShutdowns", strconv.FormatUint(v, 10))
	}
	if v, ok := foldAll(after, func(d driveHealth) opt[uint64] { return d.errorLogEntries }, sumOf); ok {
		add("nvmeErrorLogEntries", strconv.FormatUint(v, 10))
	}

	// A label, so it may list what is known: nothing gates on it.
	var fws []string
	for _, d := range after {
		if d.firmware.ok {
			fws = append(fws, d.name+"="+d.firmware.v)
		}
	}
	if len(fws) > 0 {
		add("nvmeFirmwareRevisions", strings.Join(fws, ","))
	}
	return out
}

// mediaErrorDelta is the media errors accumulated DURING the run. The counter
// is a lifetime total, and a drive that has carried three errors for a year is
// not the one failing now; the change is what a gate belongs on. A counter that
// went down was reset, which makes the change unknowable.
func mediaErrorDelta(before, after []driveHealth) (uint64, bool) {
	if len(before) != len(after) || len(after) == 0 {
		return 0, false
	}
	var total uint64
	for i := range after {
		b, a := before[i], after[i]
		if b.name != a.name || !b.mediaErrors.ok || !a.mediaErrors.ok || a.mediaErrors.v < b.mediaErrors.v {
			return 0, false
		}
		total = sumOf(total, a.mediaErrors.v-b.mediaErrors.v)
	}
	return total, true
}

// peakTemp is the hottest composite temperature seen, per drive across the two
// readings, then the hottest drive. Every drive must have been read at least
// once.
func peakTemp(before, after []driveHealth) (int, bool) {
	var peak int
	for i, a := range after {
		t, ok := a.tempC, a.tempC.ok
		if i < len(before) && before[i].name == a.name && before[i].tempC.ok {
			if !ok || before[i].tempC.v > t.v {
				t, ok = before[i].tempC, true
			}
		}
		if !ok {
			return 0, false
		}
		if i == 0 || t.v > peak {
			peak = t.v
		}
	}
	return peak, len(after) > 0
}

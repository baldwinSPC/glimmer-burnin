// Package hwcatalog is one table of what each supported accelerator part is,
// keyed by the PCI vendor and device ID the device itself reports (#766).
//
// Facts about a part — its architecture target, memory, power envelope, host
// link, interconnect and reference platform — used to live in Dockerfile
// comments, samples and docs, and only for parts someone had run. This package
// is the one place they are written down, and every value says where it came
// from: a Fact carries a Provenance (datasheet, derived, measured) and a
// Source. A value nobody could confirm from a primary source is left as the
// zero Fact, whose Provenance is Unknown, rather than filled in from memory.
//
// Two rules follow, and neither may be relaxed:
//
//   - An ID that is not in the table is UNKNOWN. Lookup never falls back to
//     a family, a neighbouring ID or a name match — a guessed part is worse
//     than no part, because everything downstream would trust it.
//   - A datasheet value is not an acceptance threshold. Datasheet numbers are
//     peaks under the vendor's conditions; gating on them fails healthy nodes
//     (see docs/thresholds.md). The catalog describes a part; it judges
//     nothing.
//
// The package has no dependency outside the standard library.
package hwcatalog

import (
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
)

// PCI vendor IDs of the vendors the catalog covers.
const (
	VendorNVIDIA uint16 = 0x10de
	VendorAMD    uint16 = 0x1002
)

// vendorNames are the names pkg/contract.AcceleratorVendors uses for the
// vendors the catalog covers; a test holds the two together.
var vendorNames = map[uint16]string{
	VendorNVIDIA: "nvidia",
	VendorAMD:    "amd",
}

// VendorName returns the accelerator-vendor name (as pkg/contract spells it)
// for a PCI vendor ID the catalog covers, and "" for any other.
func VendorName(vendor uint16) string { return vendorNames[vendor] }

// Provenance says how a value was established.
type Provenance string

const (
	// Unknown is the zero Provenance: nobody confirmed the value from a
	// primary source, so the value is meaningless and is left at zero.
	Unknown Provenance = ""
	// Datasheet values are stated directly by a primary source: a vendor
	// datasheet, product page or technical document, or driver source.
	Datasheet Provenance = "datasheet"
	// Derived values are computed from datasheet values by arithmetic the
	// Source spells out (a rack total divided by its GPU count, for example).
	Derived Provenance = "derived"
	// Measured values were observed on real hardware; the Source says where.
	Measured Provenance = "measured"
)

// Known reports whether p is one of the three provenances that make a value
// usable.
func (p Provenance) Known() bool {
	return p == Datasheet || p == Derived || p == Measured
}

func (p Provenance) String() string {
	if p == Unknown {
		return "unknown"
	}
	return string(p)
}

// Fact is one catalogued value with its provenance and source. The zero Fact
// is unknown.
type Fact[T comparable] struct {
	Value      T
	Provenance Provenance
	// Source is a URL or a document name, plus enough of a note that a reader
	// can find the value in it (and, for a Derived value, the arithmetic).
	Source string
}

// Known reports whether the value was established from a source.
func (f Fact[T]) Known() bool { return f.Provenance.Known() }

// Key identifies a part by the PCI IDs the device reports.
type Key struct {
	Vendor uint16
	Device uint16
}

func (k Key) String() string { return fmt.Sprintf("%04x:%04x", k.Vendor, k.Device) }

// Platform is the reference system a part is normally deployed in.
type Platform struct {
	// Name of the reference system (HGX H100, GB200 NVL72, MI300X Platform).
	Name Fact[string]
	// GPUsPerNode is the GPU count of one node (one OS instance): eight on an
	// HGX or UBB baseboard, four in an NVL72 compute tray.
	GPUsPerNode Fact[int]
	// Topology describes how the node's GPUs reach one another.
	Topology Fact[string]
}

// Entry is everything the catalog says about one PCI device ID.
type Entry struct {
	Key
	// Model is the marketing name, as the IDSources give it.
	Model string
	// IDSources are the primary sources that confirm this vendor:device pair
	// names this Model. Every entry has at least one.
	IDSources []string

	// ArchTarget is the compiler target: sm_* for CUDA, gfx* for ROCm/LLVM.
	ArchTarget Fact[string]
	// MemoryGB is device memory in decimal gigabytes, as vendors state it.
	MemoryGB Fact[int]
	// MemoryType is HBM3, HBM3E, GDDR7, LPDDR5X and so on.
	MemoryType Fact[string]
	// MemoryBandwidthGBps is the peak device-memory bandwidth in GB/s.
	MemoryBandwidthGBps Fact[int]
	// DefaultPowerW is the board power limit as shipped, in watts. Only set
	// where a source states a default; most datasheets give only a maximum.
	DefaultPowerW Fact[int]
	// MaxPowerW is the highest board power (TDP/TGP/TBP) the source allows.
	MaxPowerW Fact[int]
	// MaxSMClockMHz and MaxMemClockMHz are the highest SM and memory clocks
	// the part supports, in the sense of nvmlDeviceGetMaxClockInfo (the value
	// clockprobe reads back as its rated clock). A datasheet boost clock
	// belongs here only where it is the figure the driver reports; where
	// that is unconfirmed the fact stays unknown (#655).
	MaxSMClockMHz  Fact[int]
	MaxMemClockMHz Fact[int]
	// PCIeGen and PCIeWidth describe the host link.
	PCIeGen   Fact[int]
	PCIeWidth Fact[int]
	// Interconnect is the GPU-to-GPU fabric ("NVLink 4", "Infinity Fabric",
	// "none").
	Interconnect Fact[string]
	// LinkCount is the number of GPU-to-GPU links per GPU.
	LinkCount Fact[int]
	// LinkRateGBps is the bidirectional bandwidth of one link, in GB/s.
	LinkRateGBps Fact[int]
	// AggregateLinkGBps is the bidirectional GPU-to-GPU bandwidth of one GPU
	// over all of its links, in GB/s.
	AggregateLinkGBps Fact[int]

	// Peak*Tflops are the DENSE peak throughputs of one GPU, in TFLOPS, by
	// precision. Dense, because a GEMM burn-in multiplies dense matrices: a
	// figure the vendor states "with sparsity" is twice what dense work can
	// reach. Such a figure is halved only where a cited source states the
	// 2:1 relationship, and the halved value is Derived with that citation;
	// otherwise the field stays unknown. A per-GPU figure computed from a
	// system total is Derived with the arithmetic.
	//
	// PeakFP64Tflops is the non-tensor (vector) FP64 rate, which is what a
	// SIMT FP64 GEMM exercises; where the source gives one combined "FP64 /
	// FP64 Tensor Core" figure, that figure. PeakBF16Tflops covers BF16 and
	// FP16, which every source consulted states together.
	PeakFP64Tflops Fact[float64]
	PeakTF32Tflops Fact[float64]
	PeakBF16Tflops Fact[float64]
	PeakFP8Tflops  Fact[float64]
	PeakFP4Tflops  Fact[float64]

	Platform Platform

	// Notes records anything a reader needs to interpret the entry: variants
	// that share the ID, values deliberately left unknown and why.
	Notes string
}

// NamedFact is one field of an Entry, rendered for iteration.
type NamedFact struct {
	Name       string
	Value      string
	Provenance Provenance
	Source     string
	// Zero reports whether Value is the field's zero value.
	Zero bool
}

func named[T comparable](name string, f Fact[T]) NamedFact {
	var zero T
	return NamedFact{
		Name: name, Value: fmt.Sprint(f.Value), Provenance: f.Provenance,
		Source: f.Source, Zero: f.Value == zero,
	}
}

// Facts lists every catalogued field of e, in a fixed order.
func (e Entry) Facts() []NamedFact {
	return []NamedFact{
		named("archTarget", e.ArchTarget),
		named("memoryGB", e.MemoryGB),
		named("memoryType", e.MemoryType),
		named("memoryBandwidthGBps", e.MemoryBandwidthGBps),
		named("defaultPowerW", e.DefaultPowerW),
		named("maxPowerW", e.MaxPowerW),
		named("maxSMClockMHz", e.MaxSMClockMHz),
		named("maxMemClockMHz", e.MaxMemClockMHz),
		named("pcieGen", e.PCIeGen),
		named("pcieWidth", e.PCIeWidth),
		named("interconnect", e.Interconnect),
		named("linkCount", e.LinkCount),
		named("linkRateGBps", e.LinkRateGBps),
		named("aggregateLinkGBps", e.AggregateLinkGBps),
		named("peakFP64Tflops", e.PeakFP64Tflops),
		named("peakTF32Tflops", e.PeakTF32Tflops),
		named("peakBF16Tflops", e.PeakBF16Tflops),
		named("peakFP8Tflops", e.PeakFP8Tflops),
		named("peakFP4Tflops", e.PeakFP4Tflops),
		named("platform.name", e.Platform.Name),
		named("platform.gpusPerNode", e.Platform.GPUsPerNode),
		named("platform.topology", e.Platform.Topology),
	}
}

// ErrUnknownDevice is returned for a vendor:device pair the catalog does not
// contain. It is not an error in the hardware: it means the catalog has
// nothing to say, and the caller must report the part as unknown rather than
// assume anything about it.
var ErrUnknownDevice = errors.New("hwcatalog: unknown PCI device")

var index = func() map[Key]int {
	m := make(map[Key]int, len(entries))
	for i, e := range entries {
		m[e.Key] = i
	}
	return m
}()

// Lookup returns the entry for a vendor:device pair. ok is false for any pair
// not in the catalog; there is no fallback.
func Lookup(vendor, device uint16) (e Entry, ok bool) {
	i, ok := index[Key{vendor, device}]
	if !ok {
		return Entry{}, false
	}
	return clone(entries[i]), true
}

// LookupString is Lookup for IDs as text, in the forms a device reports them
// ("0x10de" from sysfs, "10DE" from a driver table, "10de"). An unparsable ID
// is an error; a parsable one the catalog does not contain wraps
// ErrUnknownDevice.
func LookupString(vendor, device string) (Entry, error) {
	v, err := parseID(vendor)
	if err != nil {
		return Entry{}, fmt.Errorf("hwcatalog: vendor ID: %w", err)
	}
	d, err := parseID(device)
	if err != nil {
		return Entry{}, fmt.Errorf("hwcatalog: device ID: %w", err)
	}
	e, ok := Lookup(v, d)
	if !ok {
		return Entry{}, fmt.Errorf("%w %s", ErrUnknownDevice, Key{v, d})
	}
	return e, nil
}

func parseID(s string) (uint16, error) {
	t := strings.TrimSpace(s)
	t = strings.TrimPrefix(strings.TrimPrefix(t, "0x"), "0X")
	if len(t) == 0 || len(t) > 4 {
		return 0, fmt.Errorf("%q is not a 16-bit hexadecimal PCI ID", s)
	}
	n, err := strconv.ParseUint(t, 16, 16)
	if err != nil {
		return 0, fmt.Errorf("%q is not a 16-bit hexadecimal PCI ID", s)
	}
	return uint16(n), nil
}

// All returns every entry, ordered by vendor then device ID.
func All() []Entry {
	out := make([]Entry, len(entries))
	for i, e := range entries {
		out[i] = clone(e)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Vendor != out[j].Vendor {
			return out[i].Vendor < out[j].Vendor
		}
		return out[i].Device < out[j].Device
	})
	return out
}

func clone(e Entry) Entry {
	e.IDSources = append([]string(nil), e.IDSources...)
	return e
}

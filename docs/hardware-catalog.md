# Hardware catalog

`pkg/hwcatalog` is one table of what each supported accelerator part is, keyed
by the PCI vendor and device ID the device itself reports (`/sys/bus/pci/devices/*/vendor`
and `device`). Before it existed, these facts were spread across Dockerfile
comments, samples and docs, and only for parts someone had run.

These read it:

- **`clockprobe` (CUDA and ROCm)** compares its rated clocks and power limit
  to each part's catalog values through a generated header,
  `runners/common/hwcatalog_gen.h`. Regenerate it with
  `go run ./hack/genclockprobecatalog` after changing the catalog.
- **The `fingerprint-probe` runner** emits `acceleratorModels` and
  `acceleratorArchTargets`, parallel to `pciAddresses`, with `unknown` in the
  position of any ID the catalog does not hold, and logs those IDs. A runner
  image cannot import a repository package, so the runner carries a generated
  projection (model and arch target only) as `zz_hwcatalog.go`. Regenerate it
  with `go run ./hack/hwcatalogstamp` after changing the catalog; a test in the
  runner fails when the copy drifts.
- **The NodeFingerprint controller** takes a GPU's model and arch from the
  catalog when the node publishes its PCI IDs, replacing a label publisher's
  spelling. The IDs come from Node Feature Discovery's PCI labels,
  `feature.node.kubernetes.io/pci-<class>_<vendor>_<device>.present`, which
  need `sources.pci.deviceLabelFields: [class, vendor, device]` (NFD's default,
  class and vendor, names no device). All five fields are accepted too; other
  layouts are ambiguous and ignored. The labels stand when an ID is not in the
  catalog, or when one vendor has two different parts on a node, because then
  which GPU is which cannot be told.
- **The same PCI labels decide each GPU's vendor**, which selects the runner
  image. A GPU group whose label domain names a vendor with no
  accelerator-class device (PCI class 0300, 0302, 0380 or 1200) on the node
  becomes `unknown`. A group with no vendor takes the vendor the PCI IDs name,
  if they name exactly one. Without PCI labels the label-derived vendor stands.

## What an entry holds

| Field | Meaning |
|---|---|
| `Model` | marketing name, as the ID sources give it |
| `IDSources` | the primary sources that confirm the vendor:device pair |
| `ArchTarget` | compiler target: `sm_*` (CUDA) or `gfx*` (ROCm/LLVM) |
| `MemoryGB`, `MemoryType`, `MemoryBandwidthGBps` | device memory, decimal GB and GB/s as vendors state them |
| `DefaultPowerW`, `MaxPowerW` | board power limit as shipped, and the highest the vendor allows |
| `MaxSMClockMHz`, `MaxMemClockMHz` | highest SM and memory clock as `nvmlDeviceGetMaxClockInfo` reports it; clockprobe compares its rated clocks to these (#655) |
| `PCIeGen`, `PCIeWidth` | host link |
| `Interconnect`, `LinkCount`, `LinkRateGBps`, `AggregateLinkGBps` | GPU-to-GPU fabric; rates are bidirectional |
| `PeakFP64Tflops`, `PeakTF32Tflops`, `PeakBF16Tflops`, `PeakFP8Tflops`, `PeakFP4Tflops` | dense peak TFLOPS of one GPU per precision (BF16 covers FP16; FP64 is the vector rate, or the combined FP64/FP64 Tensor Core figure where that is all the source gives). A figure stated "with sparsity" is halved only under a cited 2:1 note (the product page's own, or NVIDIA's structured-sparsity blog) and is then `Derived`; a precision the source does not list is unknown, not zero |
| `Platform` | reference system: name, GPUs per node, topology |
| `Notes` | variants sharing an ID, and why a value is unknown |

Every value is a `Fact`: the value, a **provenance**, and a **source** (a URL
or document name, plus where in it, and for a derived value the arithmetic).

| Provenance | Meaning |
|---|---|
| `datasheet` | stated directly by a primary source: vendor datasheet, product page or technical document, or driver source |
| `derived` | computed from datasheet values, e.g. a rack total divided by its GPU count |
| `measured` | observed on real hardware (e.g. RTX PRO 6000 Server Edition power and GPU count) |
| `unknown` | nobody confirmed it from a primary source; the value is zero and means nothing |

A test holds the table to this: every known value has a source, and every
unknown value is zero with no source, so a guess cannot hide behind an
`unknown` tag.

## Two rules

**An ID that is not in the table is unknown.** `Lookup` returns `ok=false` and
`LookupString` returns an error wrapping `ErrUnknownDevice`. There is no
fallback to a device family, a neighbouring ID or a name match: a guessed part
is worse than no part, because everything downstream would trust it. Report it
as unknown.

**A datasheet value is not an acceptance threshold.** Datasheet numbers are
peaks under the vendor's conditions. Gating on them fails healthy nodes; see
[thresholds](./thresholds.md). The catalog describes a part and judges nothing.

## Using it

```go
e, err := hwcatalog.LookupString("0x10de", "0x2330") // the forms sysfs reports
if errors.Is(err, hwcatalog.ErrUnknownDevice) {
	// report the part as unknown; do not guess
}
if e.MemoryGB.Known() {
	fmt.Println(e.Model, e.MemoryGB.Value, "GB from", e.MemoryGB.Source)
}
```

`All()` returns every entry ordered by vendor and device; `Entry.Facts()` lists
every field with its provenance, for printing or checking.

### Predicted thresholds

`pkg/hwcatalog/predict` and `burnin predict` derive deliberately loose,
`provenance: predicted` floors from these facts for a part nobody has measured
yet. That is not a datasheet value used as a threshold: each floor is at most
half the peak, and a pass against one is reported as provisional. The
gemm-sweep floors use the peak TFLOPS fields and, because that runner's fixed
problem does not scale with peak, also need the measured GB10 reference. See
[thresholds](./thresholds.md#before-anyone-has-measured-predicted-thresholds).

Every RTX PRO 6000 Server Edition figure is left unknown: its page does not
say whether its figures are dense or sparse. (AMD MI325X peak TFLOPS were
unknown until its data sheet was read; it gives the dense figure beside a
separate "with sparsity" column.)

AMD Instinct clocks and the default power limit are left unknown on purpose.
The data sheets give a peak engine clock (MI300X and MI325X 2100 MHz, MI350X
2.2 GHz, MI355X 2.4 GHz) and a maximum TBP, but no published source confirms
that the peak engine clock is the top `pp_dpm_sclk` level the driver reports,
or what `power1_cap_default` is; the first hardware run reads both.

## Coverage

| ID | Part | Arch |
|---|---|---|
| `10de:26b1` | RTX 6000 Ada Generation | `sm_89` |
| `10de:2bb1` | RTX PRO 6000 Blackwell Workstation Edition | `sm_120` |
| `10de:2bb4` | RTX PRO 6000 Blackwell Max-Q Workstation Edition | `sm_120` |
| `10de:2bb5` | RTX PRO 6000 Blackwell Server Edition | `sm_120` |
| `10de:2330` | H100 SXM5 80GB | `sm_90` |
| `10de:2331` | H100 PCIe | `sm_90` |
| `10de:2335` | H200 SXM 141GB | `sm_90` |
| `10de:2901` | B200 | `sm_100` |
| `10de:2909` | B200 (second ID; only the arch is recorded) | `sm_100` |
| `10de:3182` | B300 SXM6 AC | `sm_103` |
| `10de:2941` | GB200 | `sm_100` |
| `10de:31c2` | GB300 | `sm_103` |
| `10de:31c3` | GB300 (second ID; only the arch is recorded) | `sm_103` |
| `10de:2e12` | GB10 (DGX Spark) | `sm_121` |
| `1002:74a1` | Instinct MI300X | `gfx942` |
| `1002:74a5` | Instinct MI325X | `gfx942` |
| `1002:75a0` | Instinct MI350X | `gfx950` |
| `1002:75a3` | Instinct MI355X | `gfx950` |

Every NVIDIA ID is confirmed by both the PCI ID Repository and the NVIDIA Linux
driver's supported-chips list; every AMD ID by both the PCI ID Repository and
libdrm's `amdgpu.ids`. Architecture targets come from NVIDIA's compute
capability list and ROCm's hardware specifications.

B300 and GB300 are compute capability 10.3 (`sm_103`), not 10.0, per NVIDIA's
list; runner Dockerfiles that describe `sm_100` as covering them are describing
compatibility, not their native target.

Known gaps, left unknown on purpose (each entry's `Notes` says why):

- Per-GPU power for B300, GB200 and GB300: the primary sources give only
  system or rack power, or an architecture-wide maximum.
- B200 power: `MaxPowerW` is 1,000 W, the HGX B200 datasheet's "configurable up
  to 1000 W" per GPU, matched by the DGX B200 user guide with five PSUs. The
  guide caps a DGX B200 at 800 W per GPU with three or four PSUs, a system
  policy recorded in `Notes`, not as the part's maximum. The Blackwell Ultra
  blog's "up to 1,200W" for "Blackwell" names no SKU and is not used.
- Host PCIe for B200 and GB200: the sources disagree (the Blackwell architecture
  is Gen 6; the DGX B200 host is Gen5 CPUs and Gen5 switches), so it is read from
  the device. NVLink support for the RTX PRO 6000 Workstation Edition: no
  primary source consulted states it. (The Server Edition's product brief states
  NVLink is not supported.)
- Max SM clock for GB10: the GB10 whitepaper gives a 2.4 GHz GPU boost clock,
  but the driver reports 3003 MHz (`nvidia-smi clocks.max.sm`, measured on two
  DGX Sparks), so the datasheet figure is not the one this field means.
- Link count for H100 PCIe: the product brief gives lanes and total bandwidth,
  not links.
- GB10 memory size: 128 GB and 64 GB configurations share one device ID.
- Default power limits, except H100 PCIe and the RTX PRO 6000 Server Edition:
  datasheets give only the maximum.
- Max SM and memory clocks, for every part except the RTX PRO 6000 Server
  Edition, whose product brief's boost and memory clocks (2430 and 12481 MHz)
  are exactly what the driver reported on four cards. clockprobe reports its
  catalog ratios as `n/a` for a part until one is filled in.

## Adding or changing an entry

Confirm the PCI ID from a primary source (the PCI ID Repository, the vendor's
driver source or ID tables) and every value from a vendor datasheet, product
page or technical document. Record where. If a value cannot be confirmed, leave
it zero; if sources disagree, leave it zero and say so in `Notes`. A value
observed on real hardware is `measured`, with the source naming the run.

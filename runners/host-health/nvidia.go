package main

import (
	"bytes"
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// NVML probe.
//
// The counters read here are the ones NVML persists: aggregate ECC totals,
// retired pages, the row remapper, and the PCIe replay counter. They are read
// through nvidia-smi rather than by linking NVML, for the same reason the
// compute-smoke runner does not ship a CUDA runtime: the image must contain no
// NVIDIA-licensed redistributable library. nvidia-smi and libnvidia-ml are
// injected into the container at runtime from the host driver by the NVIDIA
// Container Toolkit (NVIDIA_DRIVER_CAPABILITIES must include "utility"), so the
// published image stays free of them and the probe still works.
//
// A node with no NVIDIA driver simply reports nvml_status=absent and
// contributes no metrics. That is the vendor-neutral path, not an error: the
// remaining probes (kernel log, PCIe AER, NIC link state) are vendor-agnostic
// and still produce a verdict.

// nvidia-smi --query-gpu field names.
const (
	fIndex  = "index"
	fName   = "name"
	fDriver = "driver_version"
	// fECCMode is the discriminator between the two very different reasons an
	// ECC counter comes back N/A, and nothing else can tell them apart:
	//
	//   - "Enabled"/"Disabled": the part HAS an ECC subsystem. If its counters
	//     are then unreadable, that is our failure to read them (or ECC was
	//     switched off), and the counters must be OMITTED so the gate fails
	//     closed. Turning ECC off must never be a way to pass an ECC gate.
	//   - N/A: the part has NO ECC subsystem at all — GB10's unified LPDDR5X
	//     has on-die ECC that NVML cannot see. Only here may the counters be
	//     declared unmeasurable.
	fECCMode        = "ecc.mode.current"
	fECCUncAgg      = "ecc.errors.uncorrected.aggregate.total"
	fECCCorAgg      = "ecc.errors.corrected.aggregate.total"
	fECCUncVol      = "ecc.errors.uncorrected.volatile.total"
	fRetiredSBE     = "retired_pages.single_bit_ecc.count"
	fRetiredDBE     = "retired_pages.double_bit.count"
	fRetiredPending = "retired_pages.pending"
	fRemapCorr      = "remapped_rows.correctable"
	fRemapUnc       = "remapped_rows.uncorrectable"
	fRemapPending   = "remapped_rows.pending"
	fRemapFailure   = "remapped_rows.failure"
	fPCIeReplay     = "pcie.replay.counter"
	fTemp           = "temperature.gpu"
	fPower          = "power.draw"
	// fTLimit is the degrees BELOW the driver's slowdown threshold, which is
	// NVML_TEMPERATURE_THRESHOLD_SLOWDOWN minus the current temperature. The
	// threshold is the device's own, so no per-SKU figure is needed to read it.
	fTLimit       = "temperature.gpu.tlimit"
	fLinkWidthCur = "pcie.link.width.current"
	fLinkWidthMax = "pcie.link.width.max"
	fLinkGenCur   = "pcie.link.gen.current"
	fLinkGenMax   = "pcie.link.gen.max"
	fPowerLimit   = "power.limit"
	fPowerDefault = "power.default_limit"
	// fC2CMode is whether the GPU is attached to its CPU over NVLink-C2C. It is
	// NOT in gpuFields: a driver that does not know the name rejects the whole
	// query, which would push every probe on such a driver onto the per-field
	// fallback. It is asked for on its own, and only when the answer can change
	// a figure (see c2cLinkUnjudgeable).
	fC2CMode = "c2c.mode"
)

// keyPCIeLinkUnmeasurableReason says why the PCIe link figures were declared
// n/a on an NVIDIA node.
const keyPCIeLinkUnmeasurableReason = "pcie_link_unmeasurable_reason"

// perGPUTimeout is added to a single nvidia-smi call's budget for each NVIDIA
// GPU seen on the PCI bus.
const perGPUTimeout = 500 * time.Millisecond

// gpuFields is queried in one call, then field by field if that call fails.
//
// The fallback is what makes this work across driver generations without a
// version matrix: the row remapper does not exist before Ampere and retired
// pages are gone after it, so on any given part some of these names are simply
// invalid and nvidia-smi rejects the WHOLE query. Retrying per field turns
// "this driver does not know one name" into "we lost one metric" instead of
// "we lost the entire NVML probe".
var gpuFields = []string{
	fIndex, fName, fDriver,
	fECCMode, fECCUncAgg, fECCCorAgg, fECCUncVol,
	fRetiredSBE, fRetiredDBE, fRetiredPending,
	fRemapCorr, fRemapUnc, fRemapPending, fRemapFailure,
	fPCIeReplay, fTemp, fPower,
	fTLimit, fLinkWidthCur, fLinkWidthMax, fLinkGenCur, fLinkGenMax,
	fPowerLimit, fPowerDefault,
}

// errCommandNotFound distinguishes "there is no nvidia-smi on this node" (a
// normal, vendor-neutral outcome) from "nvidia-smi ran and failed" (which is
// worth reporting as a probe error).
var errCommandNotFound = errors.New("command not found")

type gpuSample struct {
	// status is one of: ok, absent, noDevices, timeout, error.
	status string
	tbl    *gpuTable
}

func (s gpuSample) ok() bool { return s.tbl != nil && s.tbl.rows > 0 }

// gpuTable is one nvidia-smi query result: a column per queried field, one row
// per GPU, in index order.
type gpuTable struct {
	rows int
	col  map[string][]string
}

// callTimeout is the budget for ONE nvidia-smi invocation. It grows with the
// number of GPUs on the node (counted from the PCI bus, since NVML is not
// available to ask): nvidia-smi walks every device, so a fixed 8 seconds that is
// ample for one GPU is not for eight (#624). It never exceeds the sample budget.
func callTimeout(cfg config) time.Duration {
	d := cfg.probeTimeout + time.Duration(nvidiaPCIGPUs(cfg.sysfsRoot))*perGPUTimeout
	if b := sampleBudget(cfg); d > b {
		return b
	}
	return d
}

// sampleBudget bounds a whole sample, fallbacks included. It has to leave room
// for the second sample inside the runner's own deadline (closingReserveSeconds
// is held back for exactly that), so it cannot be scaled without limit.
func sampleBudget(cfg config) time.Duration {
	b := closingReserveSeconds*time.Second - time.Second
	if cfg.probeTimeout > b {
		return cfg.probeTimeout
	}
	return b
}

func probeGPU(cfg config) gpuSample {
	if cfg.run == nil {
		return gpuSample{status: "absent"}
	}
	ctx, cancel := context.WithTimeout(context.Background(), sampleBudget(cfg))
	defer cancel()

	tbl, err := queryGPU(ctx, cfg, gpuFields)
	switch {
	case err == nil && tbl.rows == 0:
		return gpuSample{status: "noDevices"}
	case err == nil:
		addC2CMode(ctx, cfg, tbl)
		return gpuSample{status: "ok", tbl: tbl}
	case errors.Is(err, errCommandNotFound):
		return gpuSample{status: "absent"}
	case errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil:
		// An nvidia-smi that never returns is a real symptom (a GPU that has
		// fallen off the bus wedges the driver), but it is not a MEASUREMENT.
		// It is reported as a probe status and leaves the NVML counters
		// omitted, so any threshold on them fails closed.
		return gpuSample{status: "timeout"}
	default:
		return gpuSample{status: "error"}
	}
}

// queryGPU runs the full query and, if the driver rejects a field name, retries
// field by field. Each invocation has its OWN timeout inside the sample budget,
// so one slow field cannot starve the rest and a slow node is not cut off by a
// single deadline shared with sixteen fallbacks.
func queryGPU(ctx context.Context, cfg config, fields []string) (*gpuTable, error) {
	per := callTimeout(cfg)
	tbl, err := runQueryWithin(ctx, per, cfg, fields)
	if err == nil {
		return tbl, nil
	}
	// A timed-out full query is not a driver that dislikes a field name; asking
	// again field by field would only repeat the hang.
	if errors.Is(err, errCommandNotFound) || errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
		return nil, err
	}

	merged := &gpuTable{col: map[string][]string{}}
	firstErr := err
	for _, f := range fields {
		if f == fIndex {
			continue
		}
		one, qerr := runQueryWithin(ctx, per, cfg, []string{fIndex, f})
		if qerr != nil {
			if errors.Is(qerr, errCommandNotFound) || ctx.Err() != nil {
				return nil, qerr
			}
			continue // includes one field timing out: we lose that metric only
		}
		if merged.rows == 0 {
			merged.rows = one.rows
			merged.col[fIndex] = one.col[fIndex]
		}
		if one.rows != merged.rows {
			continue // inconsistent view of the node; drop this field rather than misalign rows
		}
		merged.col[f] = one.col[f]
	}
	if len(merged.col) <= 1 {
		return nil, firstErr
	}
	return merged, nil
}

// addC2CMode reads c2c.mode into tbl, but only on a node whose every GPU reports
// an x1 PCIe link: that is the only reading the answer can change, so no other
// node pays for the extra call. Any failure leaves the column absent, and an
// absent column leaves the link check exactly as it was.
func addC2CMode(ctx context.Context, cfg config, tbl *gpuTable) {
	if !tbl.allLinksX1() {
		return
	}
	one, err := runQueryWithin(ctx, callTimeout(cfg), cfg, []string{fIndex, fC2CMode})
	if err != nil || one.rows != tbl.rows {
		return
	}
	// Rows are matched by index, never by position alone: a column that does
	// not line up with the GPU it describes would excuse the wrong device.
	for i, idx := range one.col[fIndex] {
		if tbl.col[fIndex] == nil || i >= len(tbl.col[fIndex]) || tbl.col[fIndex][i] != idx {
			return
		}
	}
	tbl.col[fC2CMode] = one.col[fC2CMode]
}

// allLinksX1 is whether every GPU on the node read a current PCIe link width of
// exactly 1.
func (t *gpuTable) allLinksX1() bool {
	cur, st := t.perGPU(fLinkWidthCur)
	if st != counterOK || len(cur) == 0 {
		return false
	}
	for _, w := range cur {
		if w != 1 {
			return false
		}
	}
	return true
}

// c2cLinkUnjudgeable is whether the node's PCIe link figures describe no host
// link at all: every GPU reports c2c.mode Enabled AND an x1 link.
//
// That is a DGX Spark (GB10). Its GPU reaches the CPU over NVLink-C2C, not a
// PCIe slot, yet NVML and sysfs still report a nominal link of x1 of x16, gen 1
// of 1, and it stays x1 under load. Judged as PCIe, every healthy Spark has a
// width deficit of 15 and fails this runner's own gate.
//
// The rule is deliberately narrow. c2c.mode is also Enabled on GB200 and GH200,
// and how their NVML reports the link has not been measured, so a C2C part at
// any width other than x1 is still checked; and a part at x1 that does not say
// it is C2C-attached is a genuine x1 PCIe link, which is a deficit. Every GPU
// must match: a node where some GPUs are excused and others are not is judged
// as the PCIe node it partly is.
func (t *gpuTable) c2cLinkUnjudgeable() bool {
	if t == nil || !t.allLinksX1() {
		return false
	}
	modes, ok := t.col[fC2CMode]
	if !ok || len(modes) != t.rows {
		return false
	}
	for _, m := range modes {
		if !strings.EqualFold(strings.TrimSpace(m), "Enabled") {
			return false
		}
	}
	return true
}

func runQueryWithin(ctx context.Context, per time.Duration, cfg config, fields []string) (*gpuTable, error) {
	callCtx, cancel := context.WithTimeout(ctx, per)
	defer cancel()
	tbl, err := runQuery(callCtx, cfg, fields)
	if err != nil && callCtx.Err() != nil && !errors.Is(err, errCommandNotFound) {
		// Say it was a timeout whatever the exec error looked like ("signal:
		// killed"), so the caller can tell a hang from a rejected field.
		return nil, fmt.Errorf("%w: %v", context.DeadlineExceeded, err)
	}
	return tbl, err
}

func runQuery(ctx context.Context, cfg config, fields []string) (*gpuTable, error) {
	args := []string{
		"--query-gpu=" + strings.Join(fields, ","),
		"--format=csv,noheader,nounits",
	}
	stdout, err := cfg.run(ctx, cfg.nvidiaSMI, args)
	if err != nil {
		return nil, err
	}
	return parseSMICSV(stdout, fields)
}

func parseSMICSV(stdout string, fields []string) (*gpuTable, error) {
	r := csv.NewReader(strings.NewReader(strings.TrimSpace(stdout)))
	r.TrimLeadingSpace = true
	r.FieldsPerRecord = -1
	recs, err := r.ReadAll()
	if err != nil {
		return nil, fmt.Errorf("parsing nvidia-smi csv: %w", err)
	}
	tbl := &gpuTable{col: map[string][]string{}}
	for _, rec := range recs {
		if len(rec) != len(fields) {
			return nil, fmt.Errorf("nvidia-smi returned %d values for %d fields", len(rec), len(fields))
		}
		for i, f := range fields {
			tbl.col[f] = append(tbl.col[f], strings.TrimSpace(rec[i]))
		}
		tbl.rows++
	}
	return tbl, nil
}

// counterState is what the driver said about a counter, which is three
// different things and not two.
type counterState int

const (
	// counterUnknown: we could not look. The column was never returned, or only
	// some of the GPUs answered. The counter is OMITTED, so any threshold on it
	// fails closed — that is rule 1 of this package.
	counterUnknown counterState = iota
	// counterOK: every GPU answered with a number.
	counterOK
	// counterUnmeasurable: every GPU answered "N/A". The driver was asked and
	// said this part has no such counter, which is a POSITIVE fact about the
	// hardware rather than a gap in our reading. It is emitted as the "n/a"
	// sentinel so a RequiredIfMeasurable threshold can be reported as not
	// evaluated instead of failing a healthy node.
	//
	// This is GB10's case: its unified LPDDR5X has on-die ECC only, so
	// ecc.errors.* and remapped_rows.* return [N/A] on a perfectly healthy part.
	counterUnmeasurable
)

// counter totals a counter across every GPU on the node and says how well it
// was read.
//
// It reports counterOK only when EVERY GPU produced a usable value. A
// node-level total assembled from a subset of its GPUs is not a smaller
// measurement, it is a wrong one: the GPU that did not answer is exactly the one
// most likely to be broken.
//
// The three-way split is deliberate, and the line between the last two states is
// the whole point. "Every GPU said N/A" is the hardware declaring it has no such
// counter. Anything else — a missing column, an unparseable value, or a MIX of
// numbers and N/A across the node's GPUs — is our failure to read it, and must
// not be dressed up as the hardware's declaration: a node where one GPU reports
// ECC and another does not is not a node without ECC.
func (t *gpuTable) counter(field string) (int64, counterState) {
	if t == nil {
		return 0, counterUnknown
	}
	vals, ok := t.col[field]
	if !ok || t.rows == 0 || len(vals) != t.rows {
		return 0, counterUnknown
	}
	var (
		total   int64
		unavail int
	)
	for _, v := range vals {
		n, ok := parseCount(v)
		if !ok {
			if _, isUnavailable := unavailable(v); !isUnavailable {
				return 0, counterUnknown // garbage: not a reading and not a declaration
			}
			unavail++
			continue
		}
		total += n
	}
	switch {
	case unavail == len(vals):
		return 0, counterUnmeasurable
	case unavail > 0:
		return 0, counterUnknown
	}
	return total, counterOK
}

// sum is counter() for the callers that only care whether a real number came
// back. An unmeasurable counter is not a number, so it reports false here.
func (t *gpuTable) sum(field string) (int64, bool) {
	v, state := t.counter(field)
	return v, state == counterOK
}

// eccSupport is whether the part has an ECC subsystem at all — which is a
// different question from whether ECC is on, and a different question again from
// whether its counters could be read.
type eccSupport int

const (
	// eccSupportUnknown: ecc.mode.current itself could not be read.
	eccSupportUnknown eccSupport = iota
	// eccSupportPresent: at least one GPU reports an ECC mode, so this node has
	// ECC hardware. Any ECC counter that then comes back N/A is a gap in our
	// reading — or ECC deliberately switched off — and is omitted, never
	// declared unmeasurable.
	eccSupportPresent
	// eccSupportAbsent: EVERY GPU reports N/A for the mode itself. There is no
	// ECC subsystem here to have counters, and only in this state may the
	// counters be declared unmeasurable.
	eccSupportAbsent
)

// eccMode reports the node's ECC mode as evidence, and what it implies about
// ECC support. The mode string is "enabled", "disabled", "unsupported", or
// "mixed" where the node's GPUs disagree.
func (t *gpuTable) eccMode() (string, eccSupport) {
	if t == nil {
		return "", eccSupportUnknown
	}
	vals, ok := t.col[fECCMode]
	if !ok || t.rows == 0 || len(vals) != t.rows {
		return "", eccSupportUnknown
	}
	mode := ""
	allAbsent := true
	for i, v := range vals {
		s, isUnavailable := unavailable(v)
		if isUnavailable {
			s = "unsupported"
		} else {
			allAbsent = false
		}
		switch {
		case i == 0:
			mode = s
		case s != mode:
			// One GPU with ECC is enough to make an N/A counter suspicious.
			mode = "mixed"
		}
	}
	if allAbsent {
		return mode, eccSupportAbsent
	}
	return mode, eccSupportPresent
}

// asDeclaration decides whether "every GPU answered N/A" may stand as the
// runner's declaration that this hardware cannot measure the counter.
//
// It may only where the part has said it has no ECC subsystem at all. On a part
// that HAS ECC, an N/A counter means ECC is switched off or the read failed —
// both of which leave the node unproven, so the counter is omitted and the
// threshold fails closed. This is the difference between "a GB10 has no ECC to
// count" and "someone turned ECC off on this H100", and collapsing the two
// would hand every fleet a way to pass an ECC gate by disabling ECC.
func asDeclaration(state counterState, support eccSupport) counterState {
	if state == counterUnmeasurable && support != eccSupportAbsent {
		return counterUnknown
	}
	return state
}

// bothOrNeither folds the two halves of one counter into a single state. The
// halves must agree: a total assembled from one measured and one unmeasurable
// column would understate the damage while looking like a complete answer, and
// claiming a part cannot measure row remapping because one of the two columns
// went missing would relax a gate on no evidence.
func bothOrNeither(a, b counterState) counterState {
	if a == b {
		return a
	}
	return counterUnknown
}

// max reports the largest value across the node's GPUs — the peak, which is
// what gpuTempC and powerDrawW are defined as. Unlike sum, a missing value is
// skipped rather than fatal: these are evidence, and the hottest GPU that DID
// answer is still the best available answer.
func (t *gpuTable) max(field string) (float64, bool) {
	if t == nil {
		return 0, false
	}
	var (
		best  float64
		found bool
	)
	for _, v := range t.col[field] {
		f, ok := parseFloat(v)
		if !ok {
			continue
		}
		if !found || f > best {
			best, found = f, true
		}
	}
	return best, found
}

// first returns GPU 0's value for a field.
func (t *gpuTable) first(field string) (string, bool) {
	if t == nil {
		return "", false
	}
	vals := t.col[field]
	if len(vals) == 0 {
		return "", false
	}
	v := vals[0]
	if _, unusable := unavailable(v); unusable {
		return "", false
	}
	return v, true
}

// unavailable recognises the several ways nvidia-smi says "no value".
//
// "N/A" for an ECC field means ECC is disabled or unsupported on this part —
// and that must NOT become eccErrors=0. A GPU with ECC turned off has not
// proven it is error-free; it has proven nothing, and a burn-in gate on
// eccErrors should fail it rather than wave it through.
func unavailable(v string) (string, bool) {
	s := strings.ToLower(strings.TrimSpace(v))
	s = strings.Trim(s, "[]")
	switch {
	case s == "",
		s == "n/a",
		s == "na",
		strings.Contains(s, "not supported"),
		strings.Contains(s, "insufficient permissions"),
		strings.Contains(s, "unknown error"):
		return s, true
	}
	return s, false
}

// parseCount reads a counter value. Yes/No is accepted because nvidia-smi
// reports the "pending" flags that way, and a flag nothing can threshold on is
// a flag nobody will use.
func parseCount(v string) (int64, bool) {
	s, bad := unavailable(v)
	if bad {
		return 0, false
	}
	switch s {
	case "yes", "true", "enabled":
		return 1, true
	case "no", "false", "disabled":
		return 0, true
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		// Some builds report large counters with thousands separators.
		if f, err2 := strconv.ParseFloat(strings.ReplaceAll(s, ",", ""), 64); err2 == nil {
			return int64(f), true
		}
		return 0, false
	}
	return n, true
}

func parseFloat(v string) (float64, bool) {
	s, bad := unavailable(v)
	if bad {
		return 0, false
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0, false
	}
	return f, true
}

// emitGPU writes the NVML-derived metrics.
//
// Which sample a metric comes from is a deliberate choice per counter:
//
//   - ECC and row-remap totals are DAMAGE. They are cumulative properties of the
//     part, not events in this run's window, so the LIFETIME value is reported
//     and gated. A node that took an uncorrected ECC error last week is not a
//     node that passes acceptance today.
//   - the PCIe replay counter is an EVENT counter, so pcie_replay_count is the
//     window delta and the lifetime figure is kept alongside as evidence.
//   - temperature and power are instantaneous, so the peak across the samples is
//     reported.
func emitGPU(out *emitter, before, after gpuSample) {
	out.set("nvml_status", after.status)
	if !after.ok() {
		if before.ok() {
			// The first sample worked and the second did not. The first is NOT
			// reused as the second: that made every window delta zero by
			// construction and reported pre-window counters as if they were
			// current (#624). The counters are omitted, so any gate on them
			// fails closed, and the node is unjudged rather than clean.
			out.set("nvml_first_status", before.status)
			out.unjudge("the first NVML sample was read but the second failed (" + after.status +
				"), so the observation window has no closing reading")
		}
		return
	}
	t0, t1 := before.tbl, after.tbl

	if name, ok := t1.first(fName); ok {
		out.set("gpu_name", name)
	}
	if drv, ok := t1.first(fDriver); ok {
		out.set("driver_version", drv)
	}
	out.setInt("devices_visible", int64(t1.rows))

	// --- ECC (lifetime; gated) ---------------------------------------------
	// Uncorrected only. Correctable ECC events are expected on healthy HBM and
	// gating on them would fail good parts; they are reported separately so a
	// rising correctable rate is still visible.
	//
	// A part with no ECC subsystem at all (GB10: on-die ECC in the LPDDR5X,
	// invisible to NVML) reports the sentinel rather than a zero it did not
	// measure or a silence nobody can explain. A part that HAS ECC and cannot
	// produce the counter — including one with ECC switched off — still omits
	// it and still fails closed.
	mode, eccHW := t1.eccMode()
	if mode != "" {
		out.set("ecc_mode", mode)
	}
	uncAgg, eccState := t1.counter(fECCUncAgg)
	uncOK := eccState == counterOK
	out.setCounter(keyECCErrors, uncAgg, asDeclaration(eccState, eccHW))
	if v, ok := t1.sum(fECCCorAgg); ok {
		out.setInt("ecc_corrected_aggregate", v)
	}
	if v, ok := t1.sum(fECCUncVol); ok {
		out.setInt("ecc_uncorrected_volatile", v)
	}
	if before0, ok0 := t0.sum(fECCUncAgg); ok0 {
		// An uncorrected ECC error that happened WHILE we watched is a
		// different and worse thing than an old one. Reported separately so
		// the two are never confused.
		if d, ok := delta(before0, uncAgg, ok0, uncOK); ok {
			out.setInt("ecc_uncorrected_window", d)
		}
	}

	// --- row remapper (lifetime; gated) -------------------------------------
	corr, corrState := t1.counter(fRemapCorr)
	unc, uncRowState := t1.counter(fRemapUnc)
	corrOK, uncRowOK := corrState == counterOK, uncRowState == counterOK
	// Both halves or neither: a total assembled from one of the two columns
	// would understate the damage while looking like a complete answer. The row
	// remapper is ECC's repair mechanism, so a part with no ECC subsystem has
	// none to report and says so; anywhere else an unreadable column is omitted.
	out.setCounter(keyRowsRemapped, corr+unc, asDeclaration(bothOrNeither(corrState, uncRowState), eccHW))
	out.setIntIf("remapped_rows_correctable", corr, corrOK)
	out.setIntIf("remapped_rows_uncorrectable", unc, uncRowOK)
	// The two actionable remap states, gated on their own. A failed remap means
	// the part ran out of spare rows; a pending one needs a reset to take
	// effect. Both are declared unmeasurable on the same terms as the total.
	pend, pendState := t1.counter(fRemapPending)
	out.setCounter(keyRowsRemappedPending, pend, asDeclaration(pendState, eccHW))
	fail, failState := t1.counter(fRemapFailure)
	out.setCounter(keyRowsRemappedFailure, fail, asDeclaration(failState, eccHW))

	// --- retired pages (pre-Ampere equivalent of the row remapper) ----------
	sbe, sbeOK := t1.sum(fRetiredSBE)
	dbe, dbeOK := t1.sum(fRetiredDBE)
	out.setIntIf("retired_pages_sbe", sbe, sbeOK)
	out.setIntIf("retired_pages_dbe", dbe, dbeOK)
	out.setIntIf("retired_pages_total", sbe+dbe, sbeOK && dbeOK)
	if v, ok := t1.sum(fRetiredPending); ok {
		out.setInt("retired_pages_pending", v)
	}

	// --- PCIe replay (window; gated by reconcilePCIeReplay) -----------------
	if v, ok := t1.sum(fPCIeReplay); ok {
		out.setInt("pcie_replay_total", v)
	}

	// --- thermal/power evidence ---------------------------------------------
	temp0, ok0 := t0.max(fTemp)
	temp1, ok1 := t1.max(fTemp)
	if peak, ok := peakOf(temp0, ok0, temp1, ok1); ok {
		out.set("gpu_temp_c", strconv.FormatFloat(peak, 'f', -1, 64))
	}
	pwr0, pok0 := t0.max(fPower)
	pwr1, pok1 := t1.max(fPower)
	if peak, ok := peakOf(pwr0, pok0, pwr1, pok1); ok {
		out.set("power_draw_w", strconv.FormatFloat(peak, 'f', -1, 64))
	}

	emitDeviceLimits(out, t0, t1)
}

// perGPU reads one numeric value per GPU. It answers counterOK only when EVERY
// GPU produced a number, counterUnmeasurable only when every GPU said N/A (the
// driver declaring it does not expose the property), and counterUnknown for
// anything else, including a mix: a node-level figure built from a subset of its
// GPUs is a wrong one, because the GPU that did not answer is the likeliest to
// be the broken one.
func (t *gpuTable) perGPU(field string) ([]float64, counterState) {
	if t == nil {
		return nil, counterUnknown
	}
	vals, ok := t.col[field]
	if !ok || t.rows == 0 || len(vals) != t.rows {
		return nil, counterUnknown
	}
	out := make([]float64, 0, len(vals))
	unavail := 0
	for _, v := range vals {
		if f, ok := parseFloat(v); ok {
			out = append(out, f)
			continue
		}
		if _, isUnavailable := unavailable(v); !isUnavailable {
			return nil, counterUnknown
		}
		unavail++
	}
	switch {
	case unavail == len(vals):
		return nil, counterUnmeasurable
	case unavail > 0:
		return nil, counterUnknown
	}
	return out, counterOK
}

// setFloat is setCounter for a continuous figure.
func (e *emitter) setFloat(key string, v float64, state counterState) {
	switch state {
	case counterOK:
		e.set(key, strconv.FormatFloat(v, 'f', -1, 64))
	case counterUnmeasurable:
		e.set(key, unmeasurableValue)
	}
}

func minFloat(v []float64) float64 {
	m := v[0]
	for _, x := range v[1:] {
		if x < m {
			m = x
		}
	}
	return m
}

// linkDeficit is the worst (max - current) across the node's GPUs. Zero means
// every device trained to the maximum its own silicon reports.
func (t *gpuTable) linkDeficit(curField, maxField string) (float64, counterState) {
	cur, cs := t.perGPU(curField)
	mx, ms := t.perGPU(maxField)
	switch {
	case cs == counterOK && ms == counterOK && len(cur) == len(mx):
		worst := 0.0
		for i := range cur {
			if d := mx[i] - cur[i]; d > worst {
				worst = d
			}
		}
		return worst, counterOK
	case cs == counterUnmeasurable && ms == counterUnmeasurable:
		return 0, counterUnmeasurable
	}
	return 0, counterUnknown
}

// emitDeviceLimits writes the three baseline-free figures: the margin to the
// device's own slowdown threshold, the PCIe link deficit against the device's
// own maximum, and the enforced power limit as a percentage of the device's own
// default. None needs a per-SKU number, so a gate on any of them works on a part
// nobody has measured. Each follows the package's three states: a number, the
// n/a sentinel where every GPU said the driver does not expose it, and omission
// where we could not read it.
//
// The link figures are read while the node is idle. Width is stable at idle on
// the parts this has been designed against; speed (generation) is NOT, because
// PCIe power management retrains idle links to a lower generation. Both are
// emitted, and only width is gated by default.
func emitDeviceLimits(out *emitter, t0, t1 *gpuTable) {
	m1, s1 := t1.perGPU(fTLimit)
	if s1 == counterOK {
		margin := minFloat(m1)
		if m0, s0 := t0.perGPU(fTLimit); s0 == counterOK && minFloat(m0) < margin {
			margin = minFloat(m0)
		}
		out.setFloat("thermal_margin_c", margin, counterOK)
	} else {
		out.setFloat("thermal_margin_c", 0, s1)
	}

	if t1.c2cLinkUnjudgeable() {
		out.setFloat(keyPCIeLinkWidthDeficit, 0, counterUnmeasurable)
		out.setFloat(keyPCIeLinkGenDeficit, 0, counterUnmeasurable)
		out.set(keyPCIeLinkUnmeasurableReason,
			"every GPU reports c2c.mode Enabled and an x1 PCIe link: it is attached over NVLink-C2C, "+
				"and the nominal PCIe link NVML reports is not its host link")
	} else {
		w, ws := t1.linkDeficit(fLinkWidthCur, fLinkWidthMax)
		out.setFloat(keyPCIeLinkWidthDeficit, w, ws)
		g, gs := t1.linkDeficit(fLinkGenCur, fLinkGenMax)
		out.setFloat(keyPCIeLinkGenDeficit, g, gs)
	}

	lim, ls := t1.perGPU(fPowerLimit)
	def, ds := t1.perGPU(fPowerDefault)
	switch {
	case ls == counterOK && ds == counterOK && len(lim) == len(def):
		ratio, ok := 0.0, true
		for i := range lim {
			if def[i] <= 0 {
				ok = false
				break
			}
			if r := 100 * lim[i] / def[i]; i == 0 || r < ratio {
				ratio = r
			}
		}
		if ok {
			out.setFloat("power_limit_ratio_pct", float64(int64(ratio*100+0.5))/100, counterOK)
		}
	case ls == counterUnmeasurable || ds == counterUnmeasurable:
		// GB10 answers [N/A] for the power limit: the driver says this part
		// exposes no limit to compare.
		if ls != counterUnknown && ds != counterUnknown {
			out.setFloat("power_limit_ratio_pct", 0, counterUnmeasurable)
		}
	}
}

func peakOf(a float64, aOK bool, b float64, bOK bool) (float64, bool) {
	switch {
	case aOK && bOK:
		if a > b {
			return a, true
		}
		return b, true
	case aOK:
		return a, true
	case bOK:
		return b, true
	}
	return 0, false
}

// execRunner runs an external probe.
func execRunner(ctx context.Context, name string, args []string) (string, error) {
	path, err := exec.LookPath(name)
	if err != nil {
		return "", errCommandNotFound
	}
	cmd := exec.CommandContext(ctx, path, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return stdout.String(), fmt.Errorf("%s: %w: %s", name, err, strings.TrimSpace(stderr.String()))
	}
	return stdout.String(), nil
}

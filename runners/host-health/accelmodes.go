// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// The vocabulary and policy semantics below are a COPY of pkg/contract's
// (acceleratormodes.go): this image is standard-library-only and cannot import
// it. accelmodes_test.go holds the two to each other.
//
// Accelerator modes: MIG, confidential computing, virtualisation, and AMD's
// compute and memory partitions.
//
// Each of these changes WHAT a burn-in measures without changing the hardware.
// Under MIG a runner sees instances, not parts, and every whole-device property
// (clock, temperature, power) is shared across them. Under a vGPU a guest holds
// a time slice or a fraction of a card. Under confidential computing every
// host-device transfer is bounced through encrypted buffers. Under CPX one AMD
// part enumerates as several devices behind one PCI address, and under NPS4 its
// memory is split into four NUMA domains. A verdict recorded in any of those
// modes is a statement about the mode, not about the part.
//
// So this runner RECORDS the mode, and REFUSES to judge a node in a mode the
// profile did not declare. The default declaration is the whole-device mode:
// MIG disabled, CC off, no virtualisation or full PCI pass-through, SPX, NPS1.
// A profile written for a partitioned fleet says so in spec.acceleratorModes,
// which the operator renders into BURNIN_ACCELERATOR_MODES, for example
//
//	BURNIN_ACCELERATOR_MODES=mig=enabled,computePartition=cpx|spx
//
// Each listed dimension REPLACES its default with the listed values; an
// unlisted dimension keeps its default. `any` accepts every value.
//
// A refusal is exit 3 (Error), never exit 1. An undeclared mode is not a fault
// in the part, and Fail is the one verdict the operator never retries and that
// permanently indicts a node. It is never Skip either: this runner does not
// skip, and a Skip does not stop a run from passing, which is exactly the
// silent certification this exists to prevent.
//
// A mode the runner could NOT read is omitted and refuses nothing. Absence is
// not a declaration in either direction: an older driver that has no
// conf-compute subcommand has said nothing about CC, and inventing "off" for
// it would be a fabricated measurement, while refusing every node on such a
// driver would refuse whole fleets over a missing feature. Only a mode the
// hardware positively reported can be refused.

// envAcceleratorModes is how a profile declares the modes it accepts.
const envAcceleratorModes = "BURNIN_ACCELERATOR_MODES"

// keyModesUndeclared lists every observed mode the profile did not declare.
const keyModesUndeclared = "accelerator_modes_undeclared"

// modeAny accepts every value of a dimension.
const modeAny = "any"

// modeDimension is one axis of accelerator mode.
type modeDimension struct {
	// name is the spelling a profile uses in BURNIN_ACCELERATOR_MODES.
	name string
	// key is the metric this runner emits the observed mode under.
	key string
	// values is the whole vocabulary. A declaration naming anything else is a
	// configuration error, because a typo that silently accepted nothing would
	// refuse every node, and one that silently accepted everything would
	// certify them.
	values []string
	// defaults is what is accepted when a profile declares nothing: the mode in
	// which a runner sees the whole device.
	defaults []string
	// equivalent maps an observed value onto the value it is judged as. A part
	// that does not support MIG at all ("unsupported") is a whole device, and
	// refusing it under a declaration of `mig=disabled` would be absurd.
	equivalent map[string]string
}

const (
	dimMIG              = "mig"
	dimCC               = "cc"
	dimVirtualization   = "virtualization"
	dimComputePartition = "computePartition"
	dimMemoryPartition  = "memoryPartition"
)

var modeDimensions = []modeDimension{
	{
		name: dimMIG, key: "mig_mode",
		values:     []string{"enabled", "disabled"},
		defaults:   []string{"disabled"},
		equivalent: map[string]string{"unsupported": "disabled"},
	},
	{
		name: dimCC, key: "cc_mode",
		values:   []string{"on", "off", "devtools"},
		defaults: []string{"off"},
	},
	{
		// nvidia-smi's virtualization_mode, normalised: "Pass-Through" is
		// passthrough, "Host VGPU" is hostvgpu. Pass-through hands a guest the
		// whole device, so it is accepted by default; every other mode shares it.
		name: dimVirtualization, key: "virtualization_mode",
		values:   []string{"none", "passthrough", "vgpu", "hostvgpu", "hostvsga"},
		defaults: []string{"none", "passthrough"},
	},
	{
		name: dimComputePartition, key: "compute_partition",
		values:   []string{"spx", "dpx", "tpx", "qpx", "cpx"},
		defaults: []string{"spx"},
	},
	{
		name: dimMemoryPartition, key: "memory_partition",
		values:   []string{"nps1", "nps2", "nps3", "nps4", "nps6", "nps8"},
		defaults: []string{"nps1"},
	},
}

func dimensionNamed(name string) (modeDimension, bool) {
	for _, d := range modeDimensions {
		if d.name == name {
			return d, true
		}
	}
	return modeDimension{}, false
}

// modePolicy is the set of accepted values per dimension.
type modePolicy map[string]map[string]bool

// parseModePolicy reads a BURNIN_ACCELERATOR_MODES value. Empty means the
// defaults. Every error is a configuration error, reported as one.
func parseModePolicy(raw string) (modePolicy, error) {
	p := modePolicy{}
	for _, d := range modeDimensions {
		p[d.name] = setOf(d.defaults)
	}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return p, nil
	}
	seen := map[string]bool{}
	for _, clause := range strings.Split(raw, ",") {
		clause = strings.TrimSpace(clause)
		if clause == "" {
			continue
		}
		name, list, ok := strings.Cut(clause, "=")
		name = strings.TrimSpace(name)
		if !ok || strings.TrimSpace(list) == "" {
			return nil, errors.New(envAcceleratorModes + ": " + quote(clause) + " is not dimension=value[|value...]")
		}
		d, known := dimensionNamed(name)
		if !known {
			return nil, errors.New(envAcceleratorModes + ": unknown dimension " + quote(name) +
				" (known: " + strings.Join(dimensionNames(), ", ") + ")")
		}
		if seen[name] {
			return nil, errors.New(envAcceleratorModes + ": dimension " + quote(name) + " is declared twice")
		}
		seen[name] = true
		accepted := map[string]bool{}
		for _, v := range strings.Split(list, "|") {
			v = strings.ToLower(strings.TrimSpace(v))
			switch {
			case v == modeAny:
				for _, all := range d.values {
					accepted[all] = true
				}
			case contains(d.values, v):
				accepted[v] = true
			default:
				return nil, errors.New(envAcceleratorModes + ": " + quote(v) + " is not a " + name +
					" mode (known: " + strings.Join(d.values, ", ") + ", " + modeAny + ")")
			}
		}
		p[name] = accepted
	}
	return p, nil
}

func dimensionNames() []string {
	var out []string
	for _, d := range modeDimensions {
		out = append(out, d.name)
	}
	return out
}

// modeSample is what the node reported, per dimension: the distinct values
// observed across its devices. A dimension absent from the map was not read.
type modeSample map[string][]string

func (s modeSample) add(dim string, values ...string) {
	if len(values) == 0 {
		return
	}
	s[dim] = sortedUnique(append(s[dim], values...))
}

// probeModes reads every mode this node can report. It is read ONCE: a mode is
// configuration, and it cannot change inside a thirty-second window without a
// driver reload that the counters would show first.
func probeModes(cfg config) modeSample {
	s := modeSample{}
	probeNVIDIAModes(cfg, s)
	probeAMDPartitions(cfg.sysfsRoot, s)
	return s
}

// nvidia-smi --query-gpu fields for the NVIDIA modes.
const (
	fMIGMode            = "mig.mode.current"
	fVirtualizationMode = "virtualization_mode"
)

func probeNVIDIAModes(cfg config, s modeSample) {
	if cfg.run == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), cfg.probeTimeout)
	defer cancel()

	// queryGPU falls back field by field, so a driver that predates one of
	// these names loses that dimension and nothing else.
	if tbl, err := queryGPU(ctx, cfg, []string{fIndex, fMIGMode, fVirtualizationMode}); err == nil && tbl.rows > 0 {
		if vals, ok := tbl.allValues(fMIGMode, normaliseMIG); ok {
			s.add(dimMIG, vals...)
		}
		if vals, ok := tbl.allValues(fVirtualizationMode, normaliseVirtualization); ok {
			s.add(dimVirtualization, vals...)
		}
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return
	}

	// Confidential computing has no --query-gpu field; conf-compute -f prints
	// the node's CC feature state, as "CC status: ON".
	if out, err := cfg.run(ctx, cfg.nvidiaSMI, []string{"conf-compute", "-f"}); err == nil {
		if v, ok := parseCCStatus(out); ok {
			s.add(dimCC, v)
		}
	}
}

// allValues normalises a column. It reports ok only when EVERY GPU answered
// with a value the normaliser recognises: a node where one GPU's mode could
// not be read has an unknown mode, and the GPU that did not answer is the one
// whose mode matters.
func (t *gpuTable) allValues(field string, normalise func(string) (string, bool)) ([]string, bool) {
	if t == nil {
		return nil, false
	}
	vals, ok := t.col[field]
	if !ok || t.rows == 0 || len(vals) != t.rows {
		return nil, false
	}
	var out []string
	for _, v := range vals {
		n, ok := normalise(v)
		if !ok {
			return nil, false
		}
		out = append(out, n)
	}
	return out, true
}

// normaliseMIG reads mig.mode.current. "[N/A]" is the driver saying the part
// has no MIG — a positive fact, reported as "unsupported" and judged as a
// whole device — and is distinguished from a refused or garbled read.
func normaliseMIG(v string) (string, bool) {
	s := strings.ToLower(strings.Trim(strings.TrimSpace(v), "[]"))
	switch s {
	case "enabled", "disabled":
		return s, true
	case "n/a", "not supported":
		return "unsupported", true
	}
	return "", false
}

// normaliseVirtualization reads virtualization_mode ("None", "Pass-Through",
// "VGPU", "Host VGPU", "Host VSGA") into the dimension's vocabulary.
func normaliseVirtualization(v string) (string, bool) {
	s := strings.ToLower(strings.TrimSpace(v))
	s = strings.NewReplacer(" ", "", "-", "", "_", "").Replace(s)
	d, _ := dimensionNamed(dimVirtualization)
	if contains(d.values, s) {
		return s, true
	}
	return "", false
}

// parseCCStatus reads `nvidia-smi conf-compute -f`.
func parseCCStatus(out string) (string, bool) {
	for _, line := range strings.Split(out, "\n") {
		label, value, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		label = strings.ToLower(strings.TrimSpace(label))
		if label != "cc status" && label != "cc mode" {
			continue
		}
		v := strings.ToLower(strings.TrimSpace(value))
		d, _ := dimensionNamed(dimCC)
		if contains(d.values, v) {
			return v, true
		}
		return "", false
	}
	return "", false
}

// probeAMDPartitions reads amdgpu's partition modes from sysfs:
// current_compute_partition (SPX, DPX, TPX, QPX, CPX) and
// current_memory_partition (NPS1, NPS2, NPS4, NPS8), on the PCI device of each
// card.
//
// A card with neither file is a part with no partitioning, and contributes
// nothing. Cards are de-duplicated by their resolved device directory, because
// in CPX one PCI device can back several DRM nodes.
func probeAMDPartitions(sysfsRoot string, s modeSample) {
	cards, err := filepath.Glob(filepath.Join(sysfsRoot, "class", "drm", "card*"))
	if err != nil {
		return
	}
	sort.Strings(cards)
	seen := map[string]bool{}
	var compute, memory []string
	computeOK, memoryOK := true, true
	anyCompute, anyMemory := false, false
	for _, card := range cards {
		device := filepath.Join(card, "device")
		if driverOfDevice(device) != amdDriver {
			continue
		}
		resolved, err := filepath.EvalSymlinks(device)
		if err != nil {
			resolved = device
		}
		if seen[resolved] {
			continue
		}
		seen[resolved] = true

		if v, present, ok := readMode(filepath.Join(device, "current_compute_partition"), dimComputePartition); present {
			anyCompute = true
			if ok {
				compute = append(compute, v)
			} else {
				computeOK = false
			}
		}
		if v, present, ok := readMode(filepath.Join(device, "current_memory_partition"), dimMemoryPartition); present {
			anyMemory = true
			if ok {
				memory = append(memory, v)
			} else {
				memoryOK = false
			}
		}
	}
	// A partial reading is an unknown mode, for the same reason allValues says so.
	if anyCompute && computeOK {
		s.add(dimComputePartition, compute...)
	}
	if anyMemory && memoryOK {
		s.add(dimMemoryPartition, memory...)
	}
}

// readMode reads one partition file. present is false when the file does not
// exist (the part has no such partitioning); ok is false when it exists and
// could not be read or holds a value outside the vocabulary.
func readMode(path, dim string) (value string, present, ok bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", false, false
		}
		return "", true, false
	}
	v := strings.ToLower(strings.TrimSpace(string(b)))
	d, _ := dimensionNamed(dim)
	if !contains(d.values, v) {
		return "", true, false
	}
	return v, true, true
}

// emitModes records each observed mode. A dimension observed with one value
// prints it; a node whose devices disagree prints every distinct value joined
// by "+" ("disabled+enabled"), so the record says WHICH modes, not merely that
// they differ — the NodeFingerprint reads this back to refuse at plan time.
func emitModes(out *emitter, s modeSample) {
	for _, d := range modeDimensions {
		vals, ok := s[d.name]
		if !ok {
			continue
		}
		out.set(d.key, strings.Join(vals, "+"))
	}
}

// undeclaredModes returns every observed mode the policy does not accept, as
// "dimension:value" in dimension order.
func undeclaredModes(s modeSample, p modePolicy) []string {
	var out []string
	for _, d := range modeDimensions {
		for _, v := range s[d.name] {
			judged := v
			if eq, ok := d.equivalent[v]; ok {
				judged = eq
			}
			if !p[d.name][judged] {
				out = append(out, d.name+":"+v)
			}
		}
	}
	return out
}

func setOf(vals []string) map[string]bool {
	m := map[string]bool{}
	for _, v := range vals {
		m[v] = true
	}
	return m
}

func contains(vals []string, v string) bool {
	for _, x := range vals {
		if x == v {
			return true
		}
	}
	return false
}

func sortedUnique(vals []string) []string {
	m := setOf(vals)
	out := make([]string, 0, len(m))
	for v := range m {
		out = append(out, v)
	}
	sort.Strings(out)
	return out
}

func quote(s string) string { return "\"" + s + "\"" }

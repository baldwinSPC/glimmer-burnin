package contract

import (
	"errors"
	"sort"
	"strings"
)

// Accelerator modes: the vocabulary for MIG, confidential computing,
// virtualisation and AMD's compute and memory partitions.
//
// Each changes WHAT a burn-in measures without changing the part, so a verdict
// taken in one is a statement about the mode. A profile declares the modes it
// accepts; a node observed in any other is refused, never passed and never
// skipped. The default accepts only the whole-device mode.
//
// This is the one definition. The host-health runner carries a copy (its image
// is standard-library-only and cannot import this package), and a test there
// holds the copy to this one.

// EnvAcceleratorModes is the variable that carries a policy to a runner, in
// the syntax ParseAcceleratorModePolicy reads:
// "mig=enabled,computePartition=cpx|spx".
const EnvAcceleratorModes = "BURNIN_ACCELERATOR_MODES"

// AcceleratorModeAny accepts every value of a dimension.
const AcceleratorModeAny = "any"

// Accelerator mode dimension names. They are the spelling of a policy clause,
// of the profile's spec.acceleratorModes fields, and of the NodeFingerprint's
// status.acceleratorModes fields.
const (
	ModeDimensionMIG              = "mig"
	ModeDimensionCC               = "cc"
	ModeDimensionVirtualization   = "virtualization"
	ModeDimensionComputePartition = "computePartition"
	ModeDimensionMemoryPartition  = "memoryPartition"
)

// AcceleratorModeDimension is one axis of accelerator mode.
type AcceleratorModeDimension struct {
	// Name is the dimension's spelling in a policy.
	Name string
	// Metric is the canonical metric a runner reports the observed mode under.
	Metric string
	// Values is the whole vocabulary, lower-case.
	Values []string
	// Defaults is what a profile that declares nothing accepts: the mode in
	// which a runner sees the whole device.
	Defaults []string
	// Equivalent maps an observed value onto the value it is judged as. A part
	// with no MIG at all is a whole device.
	Equivalent map[string]string
}

// AcceleratorModeDimensions is the vocabulary, in a fixed order.
//
// The compute and memory partition values are the strings amdgpu prints in
// current_compute_partition (SPX, DPX, TPX, QPX, CPX) and
// current_memory_partition (NPS1, NPS2, NPS3, NPS4, NPS6, NPS8), lower-cased.
var AcceleratorModeDimensions = []AcceleratorModeDimension{
	{
		Name: ModeDimensionMIG, Metric: "migMode",
		Values:     []string{"enabled", "disabled"},
		Defaults:   []string{"disabled"},
		Equivalent: map[string]string{"unsupported": "disabled"},
	},
	{
		Name: ModeDimensionCC, Metric: "ccMode",
		Values:   []string{"on", "off", "devtools"},
		Defaults: []string{"off"},
	},
	{
		// Pass-through hands a guest the whole device, so it is accepted by
		// default; every other virtualised mode shares it.
		Name: ModeDimensionVirtualization, Metric: "virtualizationMode",
		Values:   []string{"none", "passthrough", "vgpu", "hostvgpu", "hostvsga"},
		Defaults: []string{"none", "passthrough"},
	},
	{
		Name: ModeDimensionComputePartition, Metric: "computePartition",
		Values:   []string{"spx", "dpx", "tpx", "qpx", "cpx"},
		Defaults: []string{"spx"},
	},
	{
		Name: ModeDimensionMemoryPartition, Metric: "memoryPartition",
		Values:   []string{"nps1", "nps2", "nps3", "nps4", "nps6", "nps8"},
		Defaults: []string{"nps1"},
	},
}

// AcceleratorModeDimensionNamed looks a dimension up by name.
func AcceleratorModeDimensionNamed(name string) (AcceleratorModeDimension, bool) {
	for _, d := range AcceleratorModeDimensions {
		if d.Name == name {
			return d, true
		}
	}
	return AcceleratorModeDimension{}, false
}

// AcceleratorModePolicy is the set of accepted values per dimension. Every
// dimension is always present.
type AcceleratorModePolicy map[string]map[string]bool

// DefaultAcceleratorModePolicy accepts only the whole-device modes.
func DefaultAcceleratorModePolicy() AcceleratorModePolicy {
	p := AcceleratorModePolicy{}
	for _, d := range AcceleratorModeDimensions {
		p[d.Name] = map[string]bool{}
		for _, v := range d.Defaults {
			p[d.Name][v] = true
		}
	}
	return p
}

// WithDimension returns the policy with one dimension's accepted values
// replaced. An empty list keeps the default. Every value must be in the
// dimension's vocabulary or be AcceleratorModeAny.
func (p AcceleratorModePolicy) WithDimension(name string, values []string) (AcceleratorModePolicy, error) {
	d, ok := AcceleratorModeDimensionNamed(name)
	if !ok {
		var names []string
		for _, d := range AcceleratorModeDimensions {
			names = append(names, d.Name)
		}
		return nil, errors.New("unknown accelerator mode dimension \"" + name + "\" (known: " + strings.Join(names, ", ") + ")")
	}
	if len(values) == 0 {
		return p, nil
	}
	accepted := map[string]bool{}
	for _, v := range values {
		v = strings.ToLower(strings.TrimSpace(v))
		switch {
		case v == AcceleratorModeAny:
			for _, all := range d.Values {
				accepted[all] = true
			}
		case contains(d.Values, v):
			accepted[v] = true
		default:
			return nil, errors.New("\"" + v + "\" is not a " + name + " mode (known: " +
				strings.Join(d.Values, ", ") + ", " + AcceleratorModeAny + ")")
		}
	}
	out := AcceleratorModePolicy{}
	for k, v := range p {
		out[k] = v
	}
	out[name] = accepted
	return out, nil
}

// ParseAcceleratorModePolicy reads the EnvAcceleratorModes syntax. Empty means
// the defaults. Each listed dimension replaces its default.
func ParseAcceleratorModePolicy(raw string) (AcceleratorModePolicy, error) {
	p := DefaultAcceleratorModePolicy()
	seen := map[string]bool{}
	for _, clause := range strings.Split(raw, ",") {
		clause = strings.TrimSpace(clause)
		if clause == "" {
			continue
		}
		name, list, ok := strings.Cut(clause, "=")
		name = strings.TrimSpace(name)
		if !ok || strings.TrimSpace(list) == "" {
			return nil, errors.New("\"" + clause + "\" is not dimension=value[|value...]")
		}
		if seen[name] {
			return nil, errors.New("dimension \"" + name + "\" is declared twice")
		}
		seen[name] = true
		var err error
		if p, err = p.WithDimension(name, strings.Split(list, "|")); err != nil {
			return nil, err
		}
	}
	return p, nil
}

// Render writes the policy in the EnvAcceleratorModes syntax, listing only the
// dimensions that differ from the default, in dimension order with values in
// vocabulary order. Two equal policies render identically.
func (p AcceleratorModePolicy) Render() string {
	def := DefaultAcceleratorModePolicy()
	var clauses []string
	for _, d := range AcceleratorModeDimensions {
		if equalSets(p[d.Name], def[d.Name]) {
			continue
		}
		var vals []string
		for _, v := range d.Values {
			if p[d.Name][v] {
				vals = append(vals, v)
			}
		}
		clauses = append(clauses, d.Name+"="+strings.Join(vals, "|"))
	}
	return strings.Join(clauses, ",")
}

// Undeclared returns every observed mode the policy does not accept, as
// "dimension:value", in dimension order. observed maps a dimension to the
// distinct values seen on the node; a dimension absent from it was not read
// and refuses nothing.
func (p AcceleratorModePolicy) Undeclared(observed map[string][]string) []string {
	var out []string
	for _, d := range AcceleratorModeDimensions {
		vals := append([]string(nil), observed[d.Name]...)
		sort.Strings(vals)
		for _, v := range vals {
			judged := v
			if eq, ok := d.Equivalent[v]; ok {
				judged = eq
			}
			if !p[d.Name][judged] {
				out = append(out, d.Name+":"+v)
			}
		}
	}
	return out
}

// SplitObservedMode splits a recorded mode ("cpx" or "cpx+spx", the form a
// runner prints when a node's devices disagree) into its distinct values.
func SplitObservedMode(recorded string) []string {
	var out []string
	for _, v := range strings.Split(recorded, "+") {
		if v = strings.ToLower(strings.TrimSpace(v)); v != "" {
			out = append(out, v)
		}
	}
	return out
}

func contains(vals []string, v string) bool {
	for _, x := range vals {
		if x == v {
			return true
		}
	}
	return false
}

func equalSets(a, b map[string]bool) bool {
	n := 0
	for k, v := range a {
		if !v {
			continue
		}
		n++
		if !b[k] {
			return false
		}
	}
	m := 0
	for _, v := range b {
		if v {
			m++
		}
	}
	return n == m
}

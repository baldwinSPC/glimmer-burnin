// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"sort"
	"strconv"
	"strings"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/hwcatalog"
	"github.com/baldwinSPC/glimmer-burnin/pkg/hwcatalog/predict"
)

const predictUsage = `burnin predict — predicted thresholds for a part nobody has measured

USAGE
  burnin predict --device VENDOR:DEVICE [--name NAME] [--gpus N]
                 [--reference VENDOR:DEVICE --reference-value METRIC=VALUE...
                  [--reference-source TEXT]]
  burnin predict --kind gemm-sweep --device VENDOR:DEVICE [--name NAME] [--gpus N]

  Prints a BurnInTest (kind memory-bw) whose thresholds are derived from the
  hardware catalog: device memory bandwidth from the memory specification,
  host copies from PCIe generation and width, and the worst peer cell from the
  interconnect's links. Every threshold is marked provenance: predicted, and a
  run that passes one is reported as "Passed (provisional thresholds)".

  Each floor is at most half the vendor's peak. A measured reference part of
  the same vendor may LOOSEN a floor (its efficiency scaled onto this part's
  peak, less 30%) and never tightens it. A figure the catalog does not know is
  not predicted; the output says which metrics were left ungated and why.

  With --kind gemm-sweep it prints a gemm-sweep BurnInTest and a BurnInProfile
  with one variant per precision, each predicted precision carrying an
  achievedTflops floor. These are scaled from the built-in GB10 measurements
  (runners/gemm-sweep/testdata), never up from them: the runner's fixed
  1024^3 problem does not grow with a part's peak, so a larger part is held to
  no more than the GB10 reached, less 30%, and never above half its own dense
  peak. Only parts the image builds for (sm_120, sm_121) are predicted.

  The test requests the node's accelerators (nvidia.com/gpu or amd.com/gpu),
  as many as the catalog's reference platform carries, or --gpus. A part whose
  catalog entry states no count needs --gpus: a test that requests no device is
  given none by a cluster's device plugin or by burnin run on an AMD host, and
  its runner then skips instead of measuring.

  Replace the predicted test with a measured one once a baseline exists; do
  not tighten a predicted value in place.

FLAGS
  --device            the part's PCI IDs, e.g. 10de:2330 or 0x1002:0x74a1
  --kind              memory-bw (default) or gemm-sweep
  --name              the BurnInTest's name (default predicted-VENDOR-DEVICE-KIND)
  --gpus              accelerators per node, for the resource request; required
                      when the catalog does not state the count for the part
  --reference         a measured part's PCI IDs
  --reference-value   METRIC=VALUE measured on the reference (repeatable)
  --reference-source  where the reference values came from, for the record
`

func runPredict(args []string) error {
	return predictTo(os.Stdout, args)
}

func predictTo(w io.Writer, args []string) error {
	fs := flag.NewFlagSet("predict", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	fs.Usage = func() { fmt.Fprint(os.Stderr, predictUsage) }
	var device, name, refDevice, refSource, kind string
	var refValues multiFlag
	var gpus int
	fs.StringVar(&device, "device", "", "the part's PCI IDs")
	fs.IntVar(&gpus, "gpus", 0, "accelerators per node, for the resource request")
	fs.StringVar(&name, "name", "", "the BurnInTest's name")
	fs.StringVar(&kind, "kind", string(predict.Kind), "memory-bw or gemm-sweep")
	fs.StringVar(&refDevice, "reference", "", "a measured part's PCI IDs")
	fs.Var(&refValues, "reference-value", "METRIC=VALUE measured on the reference (repeatable)")
	fs.StringVar(&refSource, "reference-source", "", "where the reference values came from")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return exitWith(exitError, err)
	}
	if device == "" || fs.NArg() != 0 {
		fs.Usage()
		return exitWith(exitError, fmt.Errorf("--device is required, and there are no positional arguments"))
	}
	part, err := lookupPCI(device)
	if err != nil {
		return exitWith(exitError, err)
	}
	if gpus < 0 {
		return exitWith(exitError, fmt.Errorf("--gpus %d: want a positive count", gpus))
	}
	switch contract.TestKind(kind) {
	case predict.Kind:
	case predict.GEMMKind:
		if refDevice != "" || len(refValues) > 0 {
			return exitWith(exitError, fmt.Errorf("--kind gemm-sweep uses the built-in GB10 reference; --reference is for memory-bw"))
		}
		return predictGEMM(w, part, name, gpus)
	default:
		return exitWith(exitError, fmt.Errorf("--kind %q: want %s or %s", kind, predict.Kind, predict.GEMMKind))
	}

	var ref *predict.Reference
	switch {
	case refDevice == "" && len(refValues) > 0:
		return exitWith(exitError, fmt.Errorf("--reference-value needs --reference"))
	case refDevice != "" && len(refValues) == 0:
		return exitWith(exitError, fmt.Errorf("--reference needs at least one --reference-value"))
	case refDevice != "":
		re, err := lookupPCI(refDevice)
		if err != nil {
			return exitWith(exitError, fmt.Errorf("--reference: %w", err))
		}
		ref = &predict.Reference{Entry: re, Measured: map[string]float64{}, Source: refSource}
		if ref.Source == "" {
			ref.Source = "source not stated"
		}
		for _, kv := range refValues {
			k, v, ok := strings.Cut(kv, "=")
			f, perr := strconv.ParseFloat(strings.TrimSpace(v), 64)
			if !ok || perr != nil || !(f > 0) || f > 1e12 {
				return exitWith(exitError, fmt.Errorf("--reference-value %q: want METRIC=VALUE with a positive finite value", kv))
			}
			k = strings.TrimSpace(k)
			if _, dup := ref.Measured[k]; dup {
				return exitWith(exitError, fmt.Errorf("--reference-value: %s given twice", k))
			}
			ref.Measured[k] = f
		}
	}

	res := predict.For(part, ref)
	if len(res.Predictions) == 0 {
		writeSkipped(os.Stderr, res)
		return exitWith(exitError, fmt.Errorf("nothing can be predicted for %s %s from what the catalog knows", part.Key, part.Model))
	}
	limit, err := acceleratorLimit(part, gpus)
	if err != nil {
		return exitWith(exitError, err)
	}
	if name == "" {
		name = fmt.Sprintf("predicted-%04x-%04x-memory-bw", part.Vendor, part.Device)
	}
	return writePredictedTest(w, name, res, limit)
}

func predictGEMM(w io.Writer, part hwcatalog.Entry, name string, gpus int) error {
	res := predict.ForGEMM(part, &predict.GEMMReference)
	if len(res.Predictions) == 0 {
		for _, sk := range res.Skipped {
			fmt.Fprintf(os.Stderr, "not predicted: %s: %s\n", sk.Metric, sk.Reason)
		}
		return exitWith(exitError, fmt.Errorf("no gemm-sweep floor can be predicted for %s %s", part.Key, part.Model))
	}
	limit, err := acceleratorLimit(part, gpus)
	if err != nil {
		return exitWith(exitError, err)
	}
	if name == "" {
		name = fmt.Sprintf("predicted-%04x-%04x-gemm-sweep", part.Vendor, part.Device)
	}
	return writePredictedGEMM(w, name, res, limit)
}

// writePredictedGEMM prints the test (no thresholds of its own) and a profile
// that sweeps every precision, carrying a predicted floor on each precision
// that has one. Variant thresholds REPLACE the parent's, which is why the
// floors live on the variants: an FP4 floor is not an FP64 floor.
func writePredictedGEMM(w io.Writer, name string, res predict.GEMMResult, limit string) error {
	part := res.Part
	by := map[string]predict.GEMMPrediction{}
	for _, p := range res.Predictions {
		by[p.Precision] = p
	}
	why := map[string]string{}
	for _, s := range res.Skipped {
		why[s.Metric] = s.Reason
	}
	var b strings.Builder
	fmt.Fprintf(&b, "# PREDICTED by `burnin predict --kind gemm-sweep` for %s %s from pkg/hwcatalog\n", part.Key, part.Model)
	b.WriteString("# and the GB10 captures in runners/gemm-sweep/testdata. Nobody has measured\n")
	b.WriteString("# these on this part. A pass against them is reported as \"Passed (provisional\n")
	b.WriteString("# thresholds)\". Replace with measured floors once a baseline exists.\n")
	b.WriteString("apiVersion: burnin.glimmer.ai/v1alpha1\nkind: BurnInTest\nmetadata:\n")
	fmt.Fprintf(&b, "  name: %s\n", name)
	b.WriteString("  annotations:\n")
	fmt.Fprintf(&b, "    %s: %s\n", annProvenance(), contract.ProvenancePredicted)
	b.WriteString("spec:\n")
	fmt.Fprintf(&b, "  kind: %s\n  scope: Node\n  durationSeconds: 60\n", predict.GEMMKind)
	b.WriteString(limit)
	b.WriteString("---\napiVersion: burnin.glimmer.ai/v1alpha1\nkind: BurnInProfile\nmetadata:\n")
	fmt.Fprintf(&b, "  name: %s\n", name)
	b.WriteString("  annotations:\n")
	fmt.Fprintf(&b, "    %s: %s\n", annProvenance(), contract.ProvenancePredicted)
	fmt.Fprintf(&b, "spec:\n  tests:\n    - testRef: %s\n      variants:\n", name)
	for _, prec := range predict.GEMMPrecisions {
		fmt.Fprintf(&b, "        - name: %s\n          axes: {precision: %s}\n", prec, prec)
		p, ok := by[prec]
		if !ok {
			fmt.Fprintf(&b, "          # NOT GATED: %s\n", why[prec])
			continue
		}
		for _, line := range wrap(p.Basis, 68) {
			fmt.Fprintf(&b, "          # %s\n", line)
		}
		th := p.Threshold()
		fmt.Fprintf(&b, "          thresholds:\n            - metric: %s\n              comparison: %s\n              value: %q\n              provenance: %s\n",
			th.Metric, th.Comparison, th.Value, th.Provenance)
	}
	_, err := io.WriteString(w, b.String())
	return err
}

func lookupPCI(s string) (hwcatalog.Entry, error) {
	v, d, ok := strings.Cut(strings.TrimSpace(s), ":")
	if !ok {
		return hwcatalog.Entry{}, fmt.Errorf("%q: want VENDOR:DEVICE in hexadecimal, e.g. 10de:2330", s)
	}
	return hwcatalog.LookupString(v, d)
}

// gpuResource is the extended resource each catalogued vendor's device plugin
// advertises. The limit asks for the reference platform's whole board, because
// a Node verdict describes every accelerator on the node.
var gpuResource = map[uint16]string{
	hwcatalog.VendorNVIDIA: "nvidia.com/gpu",
	hwcatalog.VendorAMD:    "amd.com/gpu",
}

// acceleratorLimit is the spec.resources block of a predicted test: the part's
// vendor resource, for the reference platform's devices per node or --gpus.
//
// Every predicted kind drives the accelerator, and a test that requests none is
// given none wherever the request decides: by a cluster's device plugin, and by
// `burnin run` on an AMD host. Its runner then skips ("libcuda.so.1 is not
// present") rather than measuring, which is how a predicted memory-bw test for
// a part the catalog gives no count for ran on a 4-GPU node and measured
// nothing. So a count is required, never guessed: the catalog's, or --gpus.
func acceleratorLimit(part hwcatalog.Entry, gpus int) (string, error) {
	r, ok := gpuResource[part.Vendor]
	if !ok {
		return "", fmt.Errorf("%s %s: no accelerator resource is known for this vendor, so the predicted test could not request a device", part.Key, part.Model)
	}
	n := gpus
	if n == 0 {
		if g := part.Platform.GPUsPerNode; g.Known() && g.Value > 0 {
			n = g.Value
		}
	}
	if n == 0 {
		return "", fmt.Errorf("the catalog does not state how many %s a node carries; pass --gpus so the predicted test requests them (%s), or the runner is given no device and skips", part.Model, r)
	}
	return fmt.Sprintf("  resources:\n    limits:\n      %s: %q\n", r, strconv.Itoa(n)), nil
}

func writePredictedTest(w io.Writer, name string, res predict.Result, limit string) error {
	part := res.Part
	var b strings.Builder
	fmt.Fprintf(&b, "# PREDICTED by `burnin predict` for %s %s from pkg/hwcatalog.\n", part.Key, part.Model)
	b.WriteString("# Nobody has measured these on this part. A pass against them is reported as\n")
	b.WriteString("# \"Passed (provisional thresholds)\". Replace this test with a measured one\n")
	b.WriteString("# once a baseline exists; do not tighten a predicted value in place.\n")
	b.WriteString("apiVersion: burnin.glimmer.ai/v1alpha1\nkind: BurnInTest\nmetadata:\n")
	fmt.Fprintf(&b, "  name: %s\n", name)
	b.WriteString("  annotations:\n")
	fmt.Fprintf(&b, "    %s: %s\n", annProvenance(), contract.ProvenancePredicted)
	fmt.Fprintf(&b, "    %s: %s\n", annBasis(), strconv.Quote(fmt.Sprintf(
		"pkg/hwcatalog entry %s (%s); floors at most %g x peak; see each threshold's comment",
		part.Key, part.Model, predict.SpecFraction)))
	b.WriteString("spec:\n")
	fmt.Fprintf(&b, "  kind: %s\n  scope: Node\n  durationSeconds: 180\n  thresholds:\n", predict.Kind)
	for _, p := range res.Predictions {
		for _, line := range wrap(p.Basis, 72) {
			fmt.Fprintf(&b, "    # %s\n", line)
		}
		fmt.Fprintf(&b, "    # expected about %s GB/s on a healthy part; band [%s, %s]\n",
			fmtGBs(p.Expected), fmtGBs(p.Bound), fmtGBs(p.Expected))
		th := p.Threshold()
		fmt.Fprintf(&b, "    - metric: %s\n      comparison: %s\n      value: %q\n", th.Metric, th.Comparison, th.Value)
		if th.Applicability != "" && th.Applicability != contract.Required {
			fmt.Fprintf(&b, "      applicability: %s\n", th.Applicability)
		}
		fmt.Fprintf(&b, "      provenance: %s\n", th.Provenance)
	}
	for _, s := range res.Skipped {
		fmt.Fprintf(&b, "    # NOT GATED: %s: %s\n", s.Metric, s.Reason)
	}
	b.WriteString(limit)
	_, err := io.WriteString(w, b.String())
	return err
}

func writeSkipped(w io.Writer, res predict.Result) {
	sort.SliceStable(res.Skipped, func(i, j int) bool { return res.Skipped[i].Metric < res.Skipped[j].Metric })
	for _, s := range res.Skipped {
		fmt.Fprintf(w, "not predicted: %s: %s\n", s.Metric, s.Reason)
	}
}

func fmtGBs(v float64) string { return strconv.FormatFloat(v, 'f', 1, 64) }

// wrap breaks s at spaces into lines of at most width runes where it can.
func wrap(s string, width int) []string {
	var lines []string
	var cur strings.Builder
	for _, word := range strings.Fields(s) {
		if cur.Len() > 0 && cur.Len()+1+len(word) > width {
			lines = append(lines, cur.String())
			cur.Reset()
		}
		if cur.Len() > 0 {
			cur.WriteByte(' ')
		}
		cur.WriteString(word)
	}
	if cur.Len() > 0 {
		lines = append(lines, cur.String())
	}
	return lines
}

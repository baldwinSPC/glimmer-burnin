package main

import (
	"archive/tar"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/report"
)

// rmaSchema versions MANIFEST.json, so a vendor-side reader can tell a bundle
// layout it understands from one it does not.
const rmaSchema = "burnin.glimmer.ai/rma-bundle/v1"

const rmaUsage = `burnin rma — evidence for a returned part

USAGE
  burnin rma bundle --results-dir DIR | --run <ns>/<name>
                    [--out DIR] [--node NAME]... [--keep-identifiers]
                    [--host NAME]... [--user NAME]... [--kubeconfig PATH]

  Writes one sealed archive (.tar.gz) per FAILING node, holding what a vendor
  needs to accept a return: the verdict, each failing metric with the reason
  its threshold was missed, the device identity the run recorded, the raw
  artifacts and per-attempt telemetry, and a markdown summary a person can read.

INPUTS (exactly one)
  --results-dir  a sealed results directory from "burnin run" or "burnin merge".
                 It must verify clean: evidence that changed since the run
                 sealed it is not evidence.
  --run          a BurnInRun, read through the kubeconfig: its status, the
                 artifacts ConfigMap, its events, the NodeFingerprint, and the
                 logs of the failing pods if they still exist.

FLAGS
  --out              directory to write archives into (default ".")
  --node             bundle this node even if it did not fail (repeatable).
                     Without it, every node with a Failed result is bundled
  --keep-identifiers keep node names, serials, addresses and other identity
                     as recorded, for the vendor. WITHOUT this flag the bundle
                     is passed through "burnin sanitize"'s rules and the
                     archive is a TERMINAL pseudonymised copy
  --host, --user     extra names to treat as identity when redacting
  --kubeconfig       path to a kubeconfig (--run only)

Only a Failed result puts a node in the default selection. An Errored one
measured nothing and is not a verdict on the part, so it is listed and left
out unless named with --node.

An archive proves integrity (SHA256SUMS inside it covers every file), not
origin: nothing here signs it.
`

type rmaFlags struct {
	resultsDir string
	run        string
	kubeconfig string
	out        string
	nodes      multiFlag
	keep       bool
	hosts      multiFlag
	users      multiFlag
}

func runRMA(args []string) error {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		fmt.Fprint(os.Stderr, rmaUsage)
		if len(args) == 0 {
			return exitWith(exitError, fmt.Errorf("rma needs a subcommand: bundle"))
		}
		return nil
	}
	if args[0] != "bundle" {
		fmt.Fprint(os.Stderr, rmaUsage)
		return exitWith(exitError, fmt.Errorf("unknown rma subcommand %q", args[0]))
	}

	var f rmaFlags
	fs := flag.NewFlagSet("rma bundle", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	fs.Usage = func() { fmt.Fprint(os.Stderr, rmaUsage) }
	fs.StringVar(&f.resultsDir, "results-dir", "", "a sealed results directory")
	fs.StringVar(&f.run, "run", "", "a BurnInRun as <namespace>/<name>")
	fs.StringVar(&f.kubeconfig, "kubeconfig", "", "path to a kubeconfig")
	fs.StringVar(&f.out, "out", ".", "directory to write archives into")
	fs.Var(&f.nodes, "node", "bundle this node even if it did not fail (repeatable)")
	fs.BoolVar(&f.keep, "keep-identifiers", false, "keep identity in the bundle, for the vendor")
	fs.Var(&f.hosts, "host", "a host name to replace when redacting (repeatable)")
	fs.Var(&f.users, "user", "a user name to replace when redacting (repeatable)")
	if err := fs.Parse(args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return exitWith(exitError, err)
	}

	if (f.resultsDir == "") == (f.run == "") {
		fs.Usage()
		return exitWith(exitError, fmt.Errorf("pass exactly one of --results-dir and --run"))
	}

	var src *rmaSource
	var err error
	if f.resultsDir != "" {
		src, err = collectResultsDir(f.resultsDir)
	} else {
		ns, name, ok := strings.Cut(f.run, "/")
		if !ok || ns == "" || name == "" {
			return exitWith(exitError, fmt.Errorf("--run wants <namespace>/<name>, got %q", f.run))
		}
		src, err = collectFromCluster(ns, name, f.kubeconfig)
	}
	if err != nil {
		return exitWith(exitError, err)
	}

	made, err := writeBundles(src, rmaOptions{
		out: f.out, nodes: f.nodes, keep: f.keep, hosts: f.hosts, users: f.users, now: time.Now().UTC(),
	})
	for _, m := range made {
		fmt.Printf("%s  %s\n", m.sha256, m.path)
	}
	if err != nil {
		return exitWith(exitError, err)
	}
	return nil
}

// rmaSource is everything known about one finished run, whichever side it was
// read from. The bundle assembler reads only this, so a results directory and a
// cluster produce the same archive layout.
type rmaSource struct {
	// Kind is "results-dir" or "cluster".
	Kind string
	// Ref names the source for the manifest: a directory path or ns/name.
	Ref string
	// Env is the verdict of record, and Final says the run had finished.
	Env   *contract.Envelope
	Final bool

	// Nodes is the structured inventory per node, where one was read.
	Nodes map[string]report.NodeInfo
	// Attempts are per-execution records, where the source keeps them.
	Attempts []rmaAttempt
	// Events are the run's and its pods' events.
	Events []rmaEvent
	// RunFiles are run-wide files (status, run record), keyed by bundle path.
	RunFiles map[string][]byte
	// NodeFiles are files that belong to one node, keyed by node then path.
	// A file that cannot be attributed to a node is not put here.
	NodeFiles map[string]map[string][]byte
	// Artifact fetches a stored artifact by ConfigMap and key; nil when the
	// source has no such store. Log fetches a pod's log; nil likewise.
	Artifact func(configMap, key string) ([]byte, error)
	Log      func(pod string) ([]byte, error)
	// Notes are facts about how the source was read that the bundle must carry.
	Notes []string
}

// refName is the source as the manifest names it: a results directory by its
// final element, so the local path is not shipped with the evidence.
func (s *rmaSource) refName() string {
	if s.Kind == "results-dir" {
		return filepath.Base(s.Ref)
	}
	return s.Ref
}

type rmaAttempt struct {
	Test       string            `json:"test"`
	Attempt    int32             `json:"attempt"`
	Trigger    string            `json:"trigger,omitempty"`
	Node       string            `json:"node,omitempty"`
	Pod        string            `json:"pod,omitempty"`
	Phase      string            `json:"phase,omitempty"`
	ExitCode   *int32            `json:"exitCode,omitempty"`
	StartedAt  *time.Time        `json:"startedAt,omitempty"`
	FinishedAt *time.Time        `json:"finishedAt,omitempty"`
	Metrics    map[string]string `json:"metrics,omitempty"`
	Message    string            `json:"message,omitempty"`
}

type rmaEvent struct {
	Object  string    `json:"object"`
	Kind    string    `json:"kind,omitempty"`
	Type    string    `json:"type,omitempty"`
	Reason  string    `json:"reason,omitempty"`
	Message string    `json:"message,omitempty"`
	Count   int32     `json:"count,omitempty"`
	Last    time.Time `json:"lastTimestamp,omitempty"`
}

type rmaOptions struct {
	out   string
	nodes []string
	keep  bool
	hosts []string
	users []string
	now   time.Time
}

type rmaMade struct {
	node   string
	path   string
	sha256 string
}

// collectResultsDir reads a bare-metal results directory.
//
// It insists on a sealed, unchanged directory for the reason `burnin sanitize`
// does: a bundle is evidence for a claim against a vendor, and a directory
// edited after the run is not what the run wrote.
func collectResultsDir(dir string) (*rmaSource, error) {
	if isSanitized(dir) {
		return nil, fmt.Errorf("%s is sanitised, so its machine identity is a pseudonym and no vendor can match it to a part; bundle the original", dir)
	}
	problems, err := verifyDir(dir)
	if err != nil {
		return nil, err
	}
	if len(problems) > 0 {
		return nil, fmt.Errorf("%s is not sealed and unchanged, so it cannot stand as evidence: %s (see: burnin verify)",
			dir, strings.Join(problems, "; "))
	}

	// The envelopes directory, not the whole tree: run.json and the rank records
	// are JSON that is not an envelope, and the loader rightly refuses those.
	in, err := report.LoadDir(filepath.Join(dir, "envelopes"))
	if err != nil {
		return nil, fmt.Errorf("reading the verdict from %s: %w", dir, err)
	}
	env, final := in.Verdict()

	src := &rmaSource{
		Kind: "results-dir", Ref: dir, Env: env, Final: final,
		RunFiles: map[string][]byte{}, NodeFiles: map[string]map[string][]byte{},
	}

	files, err := listRegular(dir)
	if err != nil {
		return nil, err
	}
	// run.json names the node a bare-metal directory was produced on. Its raw/
	// and sidecar/ belong to that node. In a merged directory there is no single
	// node, so only a file whose own path names the node is attributed to it:
	// putting every rank's raw output in every node's bundle would hand a
	// vendor evidence about parts it was not asked about.
	var runNode string
	if b, err := os.ReadFile(filepath.Join(dir, "run.json")); err == nil {
		var rj struct {
			Node string `json:"node"`
		}
		if json.Unmarshal(b, &rj) == nil {
			runNode = rj.Node
		}
		src.RunFiles["run/run.json"] = b
	}
	nodes := nodesOf(env)
	for _, rel := range files {
		top, _, _ := strings.Cut(rel, "/")
		if top != "raw" && top != "sidecar" && top != "ranks" {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(rel)))
		if err != nil {
			return nil, err
		}
		for _, n := range nodes {
			attributed := false
			switch {
			case top == "ranks":
				var rr struct {
					Node string `json:"node"`
				}
				attributed = json.Unmarshal(data, &rr) == nil && rr.Node == n
			case runNode != "":
				attributed = runNode == n
			default:
				attributed = strings.Contains(rel, n)
			}
			if attributed {
				if src.NodeFiles[n] == nil {
					src.NodeFiles[n] = map[string][]byte{}
				}
				src.NodeFiles[n][rel] = data
			}
		}
	}
	if len(nodes) > 1 && runNode == "" {
		src.Notes = append(src.Notes, "the results directory has no run.json, so raw output was attributed to a node only where its path names that node")
	}
	return src, nil
}

// nodesOf lists every node a result names, sorted.
func nodesOf(env *contract.Envelope) []string {
	set := map[string]bool{}
	for _, r := range env.Results {
		for _, n := range r.Nodes {
			if n != "" {
				set[n] = true
			}
		}
	}
	out := make([]string, 0, len(set))
	for n := range set {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// failingNodes returns the nodes with a Failed result, and the nodes whose only
// non-passing results are Errors (listed, never bundled by default).
func failingNodes(env *contract.Envelope) (failed, errored []string) {
	f, e := map[string]bool{}, map[string]bool{}
	for _, r := range env.Results {
		if r.IsSynthetic() {
			continue
		}
		for _, n := range r.Nodes {
			switch r.Phase {
			case "Failed":
				f[n] = true
			case "Error":
				e[n] = true
			}
		}
	}
	for n := range f {
		failed = append(failed, n)
	}
	for n := range e {
		if !f[n] {
			errored = append(errored, n)
		}
	}
	sort.Strings(failed)
	sort.Strings(errored)
	return failed, errored
}

// writeBundles selects the nodes and writes one archive for each. It returns
// what it made even on error, so a partial success is not hidden.
func writeBundles(src *rmaSource, o rmaOptions) ([]rmaMade, error) {
	if !src.Final {
		return nil, fmt.Errorf("run %s is still %s: a bundle is built from a finished verdict, and a checkpoint is not one",
			src.Ref, src.Env.Phase)
	}
	failed, errored := failingNodes(src.Env)

	var picks []string
	if len(o.nodes) > 0 {
		known := map[string]bool{}
		for _, n := range nodesOf(src.Env) {
			known[n] = true
		}
		for _, n := range o.nodes {
			if !known[n] {
				return nil, fmt.Errorf("no result in %s names node %q", src.Ref, n)
			}
		}
		picks = append(picks, o.nodes...)
		sort.Strings(picks)
	} else {
		picks = failed
	}
	if len(picks) == 0 {
		msg := fmt.Sprintf("nothing to bundle: no node in %s has a Failed result", src.Ref)
		if len(errored) > 0 {
			msg += fmt.Sprintf("; %s errored, which measured nothing and is not a verdict on the part (name one with --node to bundle it anyway)",
				strings.Join(errored, ", "))
		}
		return nil, errors.New(msg)
	}
	if len(o.nodes) == 0 && len(errored) > 0 {
		warn("not bundled: %s errored and measured nothing; --node names one to bundle it anyway", strings.Join(errored, ", "))
	}

	if err := os.MkdirAll(o.out, 0o755); err != nil {
		return nil, err
	}
	var made []rmaMade
	for i, node := range picks {
		files, missing, err := assembleNode(src, node)
		if err != nil {
			return made, fmt.Errorf("node %s: %w", node, err)
		}
		m, err := packNode(src, node, i+1, files, missing, o)
		if err != nil {
			// The node name is identity; say it only where it is kept.
			label := fmt.Sprintf("bundle %d of %d", i+1, len(picks))
			if o.keep {
				label = "node " + node
			}
			return made, fmt.Errorf("%s: %w", label, err)
		}
		made = append(made, m)
	}
	return made, nil
}

// rmaMissing is a piece of evidence the bundle should have held and does not.
// Absence is recorded rather than left to be noticed: a vendor reading a bundle
// with no log must be able to tell "there was none" from "it was not kept".
type rmaMissing struct {
	What string `json:"what"`
	Why  string `json:"why"`
}

// identityKeys are the metrics that describe the part rather than measure it.
var identityKeys = []string{
	"gpuName", "driverVersion", "computeCap", "builtCudaArch", "acceleratorDrivers",
	"acceleratorVendors", "pciBusId", "pciAddresses", "pciVendorIds", "pciDeviceIds",
	"worstDeviceIndex", "worstDevicePciBusId", "deviceHomogeneous",
	"nvmeModels", "nvmePciAddresses", "nvmeSerialDigests",
}

// assembleNode builds every evidence file for one node, unredacted.
func assembleNode(src *rmaSource, node string) (map[string][]byte, []rmaMissing, error) {
	files := map[string][]byte{}
	var missing []rmaMissing
	put := func(path string, v any) error {
		b, err := json.MarshalIndent(v, "", "  ")
		if err != nil {
			return err
		}
		files[path] = append(b, '\n')
		return nil
	}

	var mine, failing []contract.TestResult
	for _, r := range src.Env.Results {
		if r.IsSynthetic() || !contains(r.Nodes, node) {
			continue
		}
		mine = append(mine, r)
		if r.Phase == "Failed" {
			failing = append(failing, r)
		}
	}
	// With --node on a node that did not fail, the bundle holds whatever did go
	// wrong there, or says there was nothing.
	evidence := failing
	if len(evidence) == 0 {
		for _, r := range mine {
			if r.Phase != "Passed" && r.Phase != "Skipped" {
				evidence = append(evidence, r)
			}
		}
	}

	if err := put("verdict.json", verdictDoc(src, node, mine)); err != nil {
		return nil, nil, err
	}
	if err := put("identity.json", identityDoc(src, node, mine, evidence)); err != nil {
		return nil, nil, err
	}

	for _, r := range evidence {
		dir := "tests/" + safeName(r.Name) + "/"
		if err := put(dir+"result.json", r); err != nil {
			return nil, nil, err
		}
		var atts []rmaAttempt
		for _, a := range src.Attempts {
			if a.Test == r.Name && (a.Node == "" || a.Node == node || contains(r.Nodes, a.Node)) {
				atts = append(atts, a)
			}
		}
		if len(atts) > 0 {
			if err := put(dir+"attempts.json", atts); err != nil {
				return nil, nil, err
			}
		}

		for _, ref := range r.Artifacts {
			if ref.Dropped != "" {
				missing = append(missing, rmaMissing{"artifact " + ref.Name + " of " + r.Name, "the operator did not keep it: " + ref.Dropped})
				continue
			}
			if src.Artifact == nil || ref.ConfigMap == "" || ref.Key == "" {
				missing = append(missing, rmaMissing{"artifact " + ref.Name + " of " + r.Name, "no stored payload to fetch"})
				continue
			}
			data, err := src.Artifact(ref.ConfigMap, ref.Key)
			if err != nil {
				missing = append(missing, rmaMissing{"artifact " + ref.Name + " of " + r.Name, err.Error()})
				continue
			}
			if ref.Digest != "" && ref.Digest != "sha256:"+sha256Hex(data) {
				// Kept, because it is still what the cluster holds, but flagged:
				// a payload that no longer matches its recorded digest is the
				// signal that it was altered or mangled in storage.
				missing = append(missing, rmaMissing{"integrity of artifact " + ref.Name + " of " + r.Name,
					"the stored payload does not match the digest recorded when it was stored (" + ref.Digest + ")"})
			}
			files["artifacts/"+safeName(ref.Key)] = data
		}

		if src.Log != nil {
			for _, a := range atts {
				if a.Pod == "" || a.Phase == "Passed" {
					continue
				}
				data, err := src.Log(a.Pod)
				if err != nil {
					missing = append(missing, rmaMissing{"log of pod " + a.Pod, err.Error()})
					continue
				}
				files["logs/"+safeName(a.Pod)+".log"] = data
			}
		}
	}

	if len(src.Events) > 0 {
		pods := map[string]bool{}
		for _, a := range src.Attempts {
			if a.Pod != "" && (a.Node == node || a.Node == "") {
				pods[a.Pod] = true
			}
		}
		var evs []rmaEvent
		for _, e := range src.Events {
			if e.Kind == "BurnInRun" || pods[e.Object] {
				evs = append(evs, e)
			}
		}
		if len(evs) > 0 {
			if err := put("events.json", evs); err != nil {
				return nil, nil, err
			}
		}
	}

	for p, data := range src.RunFiles {
		files[p] = data
	}
	for p, data := range src.NodeFiles[node] {
		files[p] = data
	}
	return files, missing, nil
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// safeName makes one path component out of a name a runner or an operator chose.
func safeName(s string) string {
	b := []byte(s)
	for i, c := range b {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '-', c == '_', c == '.':
		default:
			b[i] = '_'
		}
	}
	out := strings.TrimLeft(string(b), ".")
	if out == "" {
		return "_"
	}
	return out
}

// violationDoc is one missed threshold, beside the value that missed it.
type violationDoc struct {
	Index    int32  `json:"index"`
	Metric   string `json:"metric"`
	Cause    string `json:"cause"`
	Kind     string `json:"kind"`
	Reason   string `json:"reason,omitempty"`
	Observed string `json:"observed,omitempty"`
}

type verdictTest struct {
	Name       string                  `json:"name"`
	Kind       string                  `json:"kind"`
	Phase      string                  `json:"phase"`
	Message    string                  `json:"message,omitempty"`
	Violations []violationDoc          `json:"violations,omitempty"`
	Satisfied  []contract.AppliedGate  `json:"satisfiedGates,omitempty"`
	NotApplied []contract.NotEvaluated `json:"notEvaluated,omitempty"`
}

func verdictDoc(src *rmaSource, node string, mine []contract.TestResult) map[string]any {
	var tests []verdictTest
	for _, r := range mine {
		vt := verdictTest{Name: r.Name, Kind: r.Kind, Phase: r.Phase, Message: r.Message,
			Satisfied: r.Applied, NotApplied: r.NotEvaluated}
		for _, v := range r.Violations {
			vt.Violations = append(vt.Violations, violationDoc{
				Index: v.Index, Metric: v.Metric, Cause: v.Cause, Kind: v.Kind,
				Reason: v.Reason, Observed: r.Metrics[v.Metric],
			})
		}
		tests = append(tests, vt)
	}
	return map[string]any{
		"node":  node,
		"run":   src.Env.Run,
		"phase": src.Env.Phase,
		"note": "Each violation's reason states the threshold it missed; observed is the value " +
			"the verdict was rendered over. Cause says who should act: Measurement means the part fell short, " +
			"Evidence means the runner's report could not support a judgement, Authoring means the threshold itself is broken.",
		"tests": tests,
	}
}

func identityDoc(src *rmaSource, node string, mine, evidence []contract.TestResult) map[string]any {
	id := map[string]any{"node": node}
	if fp := src.Env.Fingerprint[node]; fp != "" {
		id["fingerprint"] = fp
	}

	// Identity metrics come from the failing tests first: they describe the
	// hardware that failed. A later passing test on the same node fills a gap
	// but never overrides what the failing one recorded.
	ordered := append(append([]contract.TestResult{}, evidence...), mine...)
	metrics := map[string]string{}
	for _, r := range ordered {
		for _, k := range identityKeys {
			if v := r.Metrics[k]; v != "" && metrics[k] == "" {
				metrics[k] = v
			}
		}
	}
	if len(metrics) > 0 {
		id["metrics"] = metrics
	}

	// Devices, from the index-aligned PCI lists the fingerprint test records.
	addrs := splitList(metrics["pciAddresses"])
	vendors := splitList(metrics["pciVendorIds"])
	devs := splitList(metrics["pciDeviceIds"])
	type device struct {
		PCIAddress string `json:"pciAddress,omitempty"`
		PCIVendor  string `json:"pciVendorId,omitempty"`
		PCIDevice  string `json:"pciDeviceId,omitempty"`
		Model      string `json:"model,omitempty"`
		Driver     string `json:"driver,omitempty"`
		Arch       string `json:"arch,omitempty"`
		Serial     string `json:"serial,omitempty"`
		Index      *int32 `json:"index,omitempty"`
		Implicated bool   `json:"implicated,omitempty"`
	}
	var devices []device
	n := max(len(addrs), len(vendors), len(devs))
	for i := 0; i < n; i++ {
		d := device{Model: metrics["gpuName"], Driver: metrics["driverVersion"]}
		if i < len(addrs) {
			d.PCIAddress = addrs[i]
		}
		if i < len(vendors) {
			d.PCIVendor = vendors[i]
		}
		if i < len(devs) {
			d.PCIDevice = devs[i]
		}
		devices = append(devices, d)
	}
	if ni, ok := src.Nodes[node]; ok {
		id["nodeInventory"] = map[string]any{"os": ni.OSImage, "kernel": ni.Kernel}
		for _, g := range ni.GPUs {
			gi := g.Index
			d := device{Index: &gi, Model: g.Model, Driver: g.DriverVer, Arch: g.Arch,
				Serial: g.Serial, PCIAddress: g.PCIBusID}
			// Merge into a PCI-identified device when the address agrees.
			merged := false
			for i := range devices {
				if d.PCIAddress != "" && strings.EqualFold(devices[i].PCIAddress, d.PCIAddress) {
					devices[i].Index, devices[i].Serial, devices[i].Arch = d.Index, d.Serial, d.Arch
					if d.Model != "" {
						devices[i].Model = d.Model
					}
					if d.Driver != "" {
						devices[i].Driver = d.Driver
					}
					merged = true
				}
			}
			if !merged {
				devices = append(devices, d)
			}
		}
	}

	// Which device each failing test pointed at. A fold across windows can name
	// only the last window's worst device, so this is a pointer, not a proof.
	type implicated struct {
		Test       string `json:"test"`
		Index      string `json:"deviceIndex,omitempty"`
		PCIAddress string `json:"pciAddress,omitempty"`
	}
	var imp []implicated
	for _, r := range evidence {
		idx, bus := r.Metrics["worstDeviceIndex"], r.Metrics["worstDevicePciBusId"]
		if idx == "" && bus == "" {
			continue
		}
		imp = append(imp, implicated{r.Name, idx, bus})
		for i := range devices {
			if bus != "" && strings.EqualFold(devices[i].PCIAddress, bus) {
				devices[i].Implicated = true
			}
		}
	}
	if len(devices) > 0 {
		id["devices"] = devices
	}
	if len(imp) > 0 {
		id["implicatedBy"] = imp
	}
	if len(devices) == 0 && len(metrics) == 0 && src.Env.Fingerprint[node] == "" {
		// Said outright: a bundle with no identity must not read as one whose
		// identity was blank.
		id["captured"] = false
	}
	return id
}

func splitList(s string) []string {
	if s == "" {
		return nil
	}
	parts := strings.Split(s, ",")
	for i := range parts {
		parts[i] = strings.TrimSpace(parts[i])
	}
	return parts
}

// packNode seals, optionally redacts, and archives one node's evidence.
func packNode(src *rmaSource, node string, seq int, files map[string][]byte, missing []rmaMissing, o rmaOptions) (rmaMade, error) {
	if !o.keep {
		// A file that is not text cannot be scanned, and an unscanned file is
		// not allowed to leave. It is dropped and the manifest says so.
		for p, data := range files {
			if !utf8.Valid(data) {
				delete(files, p)
				// By directory only: a file name is itself what a redaction may
				// have to rewrite.
				top, _, _ := strings.Cut(p, "/")
				missing = append(missing, rmaMissing{"a non-text file under " + top,
					"it cannot be scanned for identity, so it is omitted from the redacted bundle (--keep-identifiers includes it)"})
			}
		}
	}
	sort.Slice(missing, func(i, j int) bool { return missing[i].What < missing[j].What })
	if missing == nil {
		missing = []rmaMissing{} // an empty list says "nothing missing"; null would say "not checked"
	}
	notes := src.Notes
	if notes == nil {
		notes = []string{}
	}

	files["SUMMARY.md"] = []byte(summaryMarkdown(src, node, files, missing, o))
	manifest := map[string]any{
		"schema":          rmaSchema,
		"producer":        cliProducer(),
		"createdAt":       o.now.UTC().Format(time.RFC3339),
		"source":          map[string]string{"kind": src.Kind, "ref": src.refName()},
		"node":            node,
		"identifiersKept": o.keep,
		"missing":         missing,
		"notes":           notes,
		"integrity": "SHA256SUMS covers every file in this archive, including this one; " +
			"check it with `burnin verify` on the extracted directory. It proves the files are unchanged, not who made them.",
	}
	mb, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return rmaMade{}, err
	}
	files["MANIFEST.json"] = append(mb, '\n')

	staging, err := os.MkdirTemp("", "burnin-rma-*")
	if err != nil {
		return rmaMade{}, err
	}
	defer func() { _ = os.RemoveAll(staging) }() // best-effort cleanup of a temp dir
	dir := filepath.Join(staging, "bundle")
	for p, data := range files {
		full := filepath.Join(dir, filepath.FromSlash(p))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			return rmaMade{}, err
		}
		if err := os.WriteFile(full, data, 0o644); err != nil {
			return rmaMade{}, err
		}
	}
	// The existing seal, so the unpacked bundle verifies like any results directory.
	if err := sealDir(dir); err != nil {
		return rmaMade{}, err
	}

	final := dir
	name := "rma-" + safeName(node) + ".tar.gz"
	mode := os.FileMode(0o600)
	if !o.keep {
		// The existing sanitiser, verbatim: it verifies the seal, pseudonymises
		// identity, runs the residual scan, and re-seals its own output. Any
		// finding means no archive at all.
		final = filepath.Join(staging, "redacted")
		if _, err := sanitizeDir(dir, final, o.hosts, o.users); err != nil {
			return rmaMade{}, err
		}
		// Not named after the node, which is exactly what was just removed.
		name = fmt.Sprintf("rma-redacted-%02d.tar.gz", seq)
		mode = 0o644
	}

	dest := filepath.Join(o.out, name)
	if _, err := os.Lstat(dest); err == nil {
		return rmaMade{}, fmt.Errorf("%s already exists; refusing to overwrite evidence", dest)
	}
	sum, err := writeArchive(final, dest, mode)
	if err != nil {
		return rmaMade{}, err
	}
	return rmaMade{node: node, path: dest, sha256: sum}, nil
}

// writeArchive packs a sealed directory into a gzip tar under a single
// top-level directory. Entry order, mode and mtime are fixed so the same
// directory always packs to the same bytes.
func writeArchive(dir, dest string, mode os.FileMode) (string, error) {
	files, err := listRegular(dir)
	if err != nil {
		return "", err
	}
	// SHA256SUMS is excluded by listRegular and belongs in the archive.
	files = append(files, sumsFile)
	sort.Strings(files)

	tmp, err := os.CreateTemp(filepath.Dir(dest), ".rma-*.tmp")
	if err != nil {
		return "", err
	}
	defer func() { _ = os.Remove(tmp.Name()) }() // best-effort: gone after the rename, stray only on failure
	gz := gzip.NewWriter(tmp)
	tw := tar.NewWriter(gz)
	for _, rel := range files {
		data, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(rel)))
		if err != nil {
			_ = tmp.Close() // the error being returned is the one that matters
			return "", err
		}
		hdr := &tar.Header{
			Name: "rma-bundle/" + rel, Mode: 0o644, Size: int64(len(data)),
			ModTime: time.Unix(0, 0), Typeflag: tar.TypeReg,
		}
		if err := tw.WriteHeader(hdr); err != nil {
			_ = tmp.Close() // the error being returned is the one that matters
			return "", err
		}
		if _, err := tw.Write(data); err != nil {
			_ = tmp.Close() // the error being returned is the one that matters
			return "", err
		}
	}
	if err := tw.Close(); err != nil {
		_ = tmp.Close()
		return "", err
	}
	if err := gz.Close(); err != nil {
		_ = tmp.Close()
		return "", err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return "", err
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}
	if err := os.Chmod(tmp.Name(), mode); err != nil {
		return "", err
	}
	if err := os.Rename(tmp.Name(), dest); err != nil {
		return "", err
	}
	return hashFile(dest)
}

func summaryMarkdown(src *rmaSource, node string, files map[string][]byte, missing []rmaMissing, o rmaOptions) string {
	var b strings.Builder
	w := func(format string, a ...any) { fmt.Fprintf(&b, format, a...) }

	w("# Return evidence: %s\n\n", node)
	w("- Run: %s/%s (%s)\n", src.Env.Run.Namespace, src.Env.Run.Name, src.Kind)
	w("- Run verdict: **%s**\n", src.Env.Phase)
	if o.keep {
		w("- Identity: kept as recorded.\n")
	} else {
		w("- Identity: redacted. Names, serials, UUIDs and addresses are pseudonyms; every measurement is as recorded.\n")
	}
	w("\n")

	var mine []contract.TestResult
	for _, r := range src.Env.Results {
		if !r.IsSynthetic() && contains(r.Nodes, node) {
			mine = append(mine, r)
		}
	}

	measurement := false
	anyViolation := false
	w("## What failed\n\n")
	wrote := false
	for _, r := range mine {
		if r.Phase == "Passed" || r.Phase == "Skipped" {
			continue
		}
		wrote = true
		w("### %s (%s): %s\n\n", r.Name, r.Kind, r.Phase)
		if len(r.Violations) == 0 {
			if r.Message != "" {
				w("%s\n\n", r.Message)
			}
			continue
		}
		w("| Metric | Observed | Cause | Detail |\n|---|---|---|---|\n")
		for _, v := range r.Violations {
			anyViolation = true
			if v.Cause == "Measurement" {
				measurement = true
			}
			obs := r.Metrics[v.Metric]
			if obs == "" {
				obs = "not measured"
			}
			w("| %s | %s | %s | %s |\n", mdCell(v.Metric), mdCell(obs), mdCell(v.Cause), mdCell(v.Reason))
		}
		w("\n")
	}
	if !wrote {
		w("No test on this node is in a failing phase; it was bundled because it was named.\n\n")
	}
	if anyViolation && !measurement {
		w("> **Check before returning the part.** None of these violations has the cause `Measurement`. " +
			"`Evidence` means the runner's report could not support a judgement, and `Authoring` means the " +
			"threshold itself is broken; neither is a finding against the hardware.\n\n")
	}

	w("## Passed on this node\n\n")
	var passed []string
	for _, r := range mine {
		if r.Phase == "Passed" {
			passed = append(passed, r.Name)
		}
	}
	if len(passed) == 0 {
		w("None.\n\n")
	} else {
		w("%s\n\n", strings.Join(passed, ", "))
	}

	w("## Device identity\n\nThe identity file in this archive holds what the run recorded about the part.")
	var id struct {
		Captured *bool `json:"captured"`
	}
	if json.Unmarshal(files["identity.json"], &id) == nil && id.Captured != nil && !*id.Captured {
		w(" **The run recorded no device identity for this node.** Nothing here has been guessed.")
	}
	// No file names below. Under redaction this document goes through the
	// sanitiser, which reads "result.json" as a host name and rewrites it, so a
	// list of names would arrive as a list of pseudonyms.
	w("\n\n## Contents\n\nThe verdict, the device identity, one directory per failing test holding its full result " +
		"and attempts, and, where they exist, stored artifacts, pod logs, events, the run status and raw output. " +
		"SHA256SUMS lists every file with its checksum.\n\n")

	w("## Not included\n\n")
	if len(missing) == 0 {
		w("Nothing known to be missing.\n\n")
	}
	for _, m := range missing {
		w("- %s: %s\n", m.What, m.Why)
	}
	if len(src.Notes) > 0 {
		w("\n")
		for _, n := range src.Notes {
			w("- %s\n", n)
		}
	}
	w("\n## Checking this bundle\n\nExtract the archive and run `burnin verify rma-bundle`. " +
		"That proves no file changed after the bundle was made; it does not prove who made it.\n")
	return b.String()
}

func mdCell(s string) string {
	s = strings.ReplaceAll(s, "|", "\\|")
	return strings.ReplaceAll(s, "\n", " ")
}

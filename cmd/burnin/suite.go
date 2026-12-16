package main

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/yaml"
	kjson "sigs.k8s.io/json"
	sigsyaml "sigs.k8s.io/yaml"

	api "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/pkg/hostinfo"
	"github.com/baldwinSPC/glimmer-burnin/pkg/localrun"
	"github.com/baldwinSPC/glimmer-burnin/pkg/modelbaseline"
	"github.com/baldwinSPC/glimmer-burnin/pkg/plan"
)

// A suite file is multi-document YAML of the SAME objects the CRDs use.
//
// Not a CLI-native schema, deliberately. The apimachinery dependency costs this
// binary some size, and what it buys is that a profile is copy-paste identical
// between `kubectl apply` and a bare host: one schema to document, one linter to
// run, and a site that has tuned an acceptance profile in-cluster can run it on
// a fresh box without translating anything.
//
// A slimmer parallel schema would be a third contract that can drift, which is
// the disease this whole design exists to cure.

// suite is what a file declares.
type suite struct {
	Profiles map[string]*api.BurnInProfile
	Tests    map[string]*api.BurnInTest
	// ConfigMaps are kept only so a profile's spec.manifestRef resolves from
	// the same file it does in a cluster.
	ConfigMaps map[string]*corev1.ConfigMap
	// Order records the order profiles appeared, so "the only profile" and "the
	// first profile" are answerable without a map iteration.
	Order []string
	// library is the per-model baseline library fromBaseline thresholds read
	// (--baseline-library). Empty means none was given.
	library string
}

// typeMeta is the minimum needed to route a document to its type.
type typeMeta struct {
	Kind       string `json:"kind"`
	APIVersion string `json:"apiVersion"`
}

// loadSuite reads one or more YAML files.
func loadSuite(paths []string) (*suite, error) {
	s := &suite{
		Profiles:   map[string]*api.BurnInProfile{},
		Tests:      map[string]*api.BurnInTest{},
		ConfigMaps: map[string]*corev1.ConfigMap{},
	}
	for _, p := range paths {
		f, err := os.Open(p)
		if err != nil {
			return nil, fmt.Errorf("opening %s: %w", p, err)
		}
		err = s.readAll(f, p)
		_ = f.Close() // read side
		if err != nil {
			return nil, err
		}
	}
	if len(s.Profiles) == 0 {
		return nil, fmt.Errorf("no BurnInProfile found — a suite needs one to say what runs and in what order")
	}
	return s, nil
}

func (s *suite) readAll(r io.Reader, name string) error {
	// A YAMLReader splits on the document separator and hands back raw bytes,
	// which is what this needs: each document is routed by its own kind before
	// anything tries to give it a type.
	rdr := yaml.NewYAMLReader(bufio.NewReader(r))
	for i := 0; ; i++ {
		raw, err := rdr.Read()
		if err != nil {
			if err == io.EOF {
				return nil
			}
			return fmt.Errorf("%s: document %d: %w", name, i+1, err)
		}
		if len(bytes.TrimSpace(raw)) == 0 {
			continue
		}

		var tm typeMeta
		if err := yaml.Unmarshal(raw, &tm); err != nil {
			return fmt.Errorf("%s: document %d: %w", name, i+1, err)
		}

		switch tm.Kind {
		case "BurnInProfile":
			var p api.BurnInProfile
			if err := decodeStrict(raw, &p); err != nil {
				return fmt.Errorf("%s: document %d (BurnInProfile): %w", name, i+1, err)
			}
			if _, dup := s.Profiles[p.Name]; dup {
				return fmt.Errorf("%s: two profiles named %q", name, p.Name)
			}
			s.Profiles[p.Name] = &p
			s.Order = append(s.Order, p.Name)

		case "BurnInTest":
			var t api.BurnInTest
			if err := decodeStrict(raw, &t); err != nil {
				return fmt.Errorf("%s: document %d (BurnInTest): %w", name, i+1, err)
			}
			if _, dup := s.Tests[t.Name]; dup {
				return fmt.Errorf("%s: two tests named %q", name, t.Name)
			}
			s.Tests[t.Name] = &t

		case "ConfigMap":
			var cm corev1.ConfigMap
			if err := decodeStrict(raw, &cm); err != nil {
				return fmt.Errorf("%s: document %d (ConfigMap): %w", name, i+1, err)
			}
			s.ConfigMaps[cm.Name] = &cm

		case "":
			// A document of comments alone (a file's header above its first
			// `---`) holds nothing to route. kubectl skips it, and so does this:
			// config/samples has two files shaped so.
			var anything map[string]any
			if err := yaml.Unmarshal(raw, &anything); err == nil && len(anything) == 0 {
				continue
			}
			return fmt.Errorf("%s: document %d has no kind — is it a Kubernetes object?", name, i+1)

		default:
			// A suite file may sit beside sinks, schedules and runs that only
			// mean something in a cluster. Ignoring them lets one file serve
			// both paths, which is the entire reason for reusing the schema.
			continue
		}
	}
}

// decodeStrict decodes one suite document and refuses a field the type does
// not declare, and a field given twice.
//
// A plain decode drops an unknown field without a word, so `durationSecnds: 1800`
// passed --dry-run and the test then ran its default duration: a misspelling
// changed what was measured and nothing said so. The apiserver refuses the same
// document (strict field validation), and config/samples is held to the same bar
// by api/v1alpha1/samples_test.go, so this makes the bare-metal path agree with
// both rather than adding a rule of its own.
func decodeStrict(raw []byte, into any) error {
	js, err := sigsyaml.YAMLToJSONStrict(raw) // refuses a key given twice
	if err != nil {
		return err
	}
	strictErrs, err := kjson.UnmarshalStrict(js, into)
	if err != nil {
		return err
	}
	if len(strictErrs) == 0 {
		return nil
	}
	msgs := make([]string, 0, len(strictErrs))
	for _, e := range strictErrs {
		msgs = append(msgs, e.Error())
	}
	return fmt.Errorf("%s (a misspelled or misplaced field is refused, not ignored)", strings.Join(msgs, "; "))
}

// probeHost reads the machine the CLI is running on. A variable so a test can
// hand it a simulated machine (internal/simdevice) instead: the vendor that
// picks a runner image, and the fingerprint an envelope carries, both come from
// here, and a test that could only ever see the CI runner's own hardware could
// exercise neither for any part that runner is not.
var probeHost = func() hostinfo.Host { return hostinfo.Probe(hostinfo.Options{}) }

// buildPlan resolves a profile into something localrun can execute.
func (s *suite) buildPlan(profileName, node string, retries int32, rz *localrun.Rendezvous) (localrun.Plan, []string, error) {
	profile, err := s.profile(profileName)
	if err != nil {
		return localrun.Plan{}, nil, err
	}

	// Both host facts are probed ONCE, here, and pinned into the plan. The
	// alternative — probing inside Translate — would make translation depend on
	// the machine it happens to run on, and would re-answer the same question
	// per test.
	h := probeHost()
	p := localrun.Plan{
		Node:              node,
		Vendors:           vendorsOf(h),
		HostIP:            h.PrimaryIP,
		PCIAccelerators:   acceleratorsByVendor(h),
		FailFast:          profile.Spec.FailFast,
		MinimumEvidence:   minimumEvidence(profile.Spec.MinimumEvidence),
		RetryOnErrorLimit: retries,
		Rendezvous:        rz,
	}

	var warnings []string
	seen := map[string]bool{}

	for i, pt := range profile.Spec.Tests {
		spec, name, err := s.resolveTest(profile.Name, i, pt)
		if err != nil {
			return localrun.Plan{}, nil, err
		}

		// Variants expand HERE, before anything downstream, exactly as they do
		// in the operator — and through the same function, so the two
		// dispatchers cannot plan a different number of executions from one
		// profile. Until this call existed, spec.tests[].variants was read,
		// parsed, validated by the CRD schema, and then silently discarded: a
		// four-cell precision sweep ran once, under the parent's name, with
		// none of the cell's thresholds and no BURNIN_VARIANT_* reaching the
		// runner. Nothing in the output said a cell was missing.
		//
		// Every check below (the duplicate-name check, the cluster-only
		// warnings) then applies PER CELL, which is what makes a cell's name a
		// result identity here as well.
		for _, cell := range plan.ExpandVariants(name, spec, pt.Required == nil || *pt.Required, pt.Variants) {
			// Test name is result identity, and the operator enforces
			// uniqueness at plan time. Enforced here too, or two results would
			// collide in the report and one would silently win. After expansion
			// this also catches two variants of one test sharing a name, which
			// is the same failure by a different route.
			if seen[cell.Name] {
				return localrun.Plan{}, nil, fmt.Errorf(
					"profile %s names the test %q twice — a test name is a result's identity", profile.Name, cell.Name)
			}
			seen[cell.Name] = true

			warnings = append(warnings, clusterOnlyFields(cell.Name, cell.Spec, rz)...)
			warnings = append(warnings, unresolvableEnvWarnings(p, cell.Name, cell.Spec)...)
			// Every cell of a staged entry joins the entry's stage, as in the
			// operator; pkg/localrun runs the stage's members concurrently.
			cell.Stage = pt.Stage
			p.Tests = append(p.Tests, cell)
		}
	}

	if len(p.Tests) == 0 {
		return localrun.Plan{}, nil, fmt.Errorf("profile %s lists no tests", profile.Name)
	}

	// The same refusal the operator makes, for the same reason and with the
	// same message: an axis that cannot become an environment variable would
	// run the cell's DEFAULT configuration while the run reported it under a
	// distinct label. Refused before a single container starts, because a run
	// that quietly produces a meaningless sweep is a much worse report than one
	// that refuses at start and says which axis and why.
	if err := plan.RefuseUnreachableAxes(p.Tests); err != nil {
		return localrun.Plan{}, nil, err
	}
	// Mixed-load stages: refused here by the operator's rules, and each
	// stage's combined window pinned onto its members, so the plan (and its
	// digest) says what will run. pkg/localrun runs the members together.
	if err := plan.PlanStages(p.Tests); err != nil {
		return localrun.Plan{}, nil, fmt.Errorf("profile %s: %w", profile.Name, err)
	}
	// The CRD's capability enum (#302: SYSLOG only), which no apiserver
	// enforces here — without this, a value the operator would never admit
	// would reach the runtime as --cap-add.
	if err := plan.RefuseUnsupportedCapabilities(p.Tests); err != nil {
		return localrun.Plan{}, nil, err
	}
	// And the operator's refusal of capabilities without uid 0 (#567), which
	// means as little under --cap-add as under a pod's securityContext.
	if err := plan.RefuseCapabilitiesWithoutRunAsUserZero(p.Tests); err != nil {
		return localrun.Plan{}, nil, err
	}
	if err := plan.RefuseInvalidSharedMemorySize(p.Tests); err != nil {
		return localrun.Plan{}, nil, err
	}
	// A dcgm-diag level that cannot fit its durationSeconds, refused before a
	// container starts. GPU count is unknown here, so the 4-GPU basis.
	if err := plan.RefuseDCGMDurationBelowLevel(p.Tests, 0); err != nil {
		return localrun.Plan{}, nil, err
	}
	// fromBaseline resolves here, before anything runs, through the same
	// function the operator calls (#699): the plan holds plain values from
	// then on, and the library is not read again.
	if err := plan.ResolveFromBaseline(p.Tests, s.baselineSource()); err != nil {
		return localrun.Plan{}, nil, err
	}
	for _, t := range p.Tests {
		if len(t.Spec.FleetGates) > 0 {
			warnings = append(warnings, fmt.Sprintf(
				"test %s has fleetGates, which judge a node against its peers: this run is one node, so they are applied by `burnin outliers` over every node's results", t.Name))
		}
	}
	// spec.redfish on the wrong kind is refused here exactly as in-cluster.
	if err := plan.RefuseMisplacedRedfish(p.Tests); err != nil {
		return localrun.Plan{}, nil, err
	}
	// And redfish-oob itself is cluster-only for now (#680): its credential
	// comes from a Secret carrying the bmc-credential opt-in, and bare metal
	// has no Secret to read or label to check. Refusing says so; running it
	// would exit 3 on every host for want of credentials.
	if err := plan.RefuseMisplacedCycle(p.Tests); err != nil {
		return localrun.Plan{}, nil, err
	}
	if err := plan.RefuseMisplacedThermalCycle(p.Tests); err != nil {
		return localrun.Plan{}, nil, err
	}
	for _, t := range p.Tests {
		// A thermal cycling soak (#943) is a loop of load windows, cool-downs
		// and health checks the operator drives across pods (and, with a
		// power cycle, across reboots). One container here would run the
		// load and drop the cycling silently, so it is refused instead.
		if t.Spec.Soak != nil && t.Spec.Soak.ThermalCycle != nil {
			return localrun.Plan{}, nil, fmt.Errorf(
				"test %q sets spec.soak.thermalCycle, which `burnin run` does not support: the cool-downs, "+
					"health checks and optional power cycles between load windows are driven by the operator — "+
					"run it through the operator", t.Name)
		}
		// node-cycle reboots or power-cycles the host it would be running on,
		// and only the operator can drive a loop across that (#764).
		if t.Spec.Kind == api.KindNodeCycle {
			return localrun.Plan{}, nil, fmt.Errorf(
				"test %q is kind %s, which `burnin run` does not support: a loop that reboots or power-cycles "+
					"the machine cannot be driven from that machine — run it through the operator",
				t.Name, api.KindNodeCycle)
		}
		// DRA claims (#675) are allocated by a Kubernetes DRA driver; a bare
		// host has none, so running the test without them would measure
		// whatever --gpus hands the container instead of what was claimed.
		if plan.HasResourceClaims(t.Spec) {
			return localrun.Plan{}, nil, fmt.Errorf(
				"test %q lists resource claims (spec.resourceClaims / spec.resources.claims), which `burnin run` "+
					"cannot honour: they are allocated by a Kubernetes DRA driver and a bare host has none — "+
					"run it through the operator, or drop the claims and use --gpus", t.Name)
		}
		if t.Spec.Kind == api.KindRedfishOOB {
			return localrun.Plan{}, nil, fmt.Errorf(
				"test %q is kind %s, which `burnin run` does not support yet: its BMC credential comes from a "+
					"Kubernetes Secret labelled %s, and there is none on bare metal — run it through the operator",
				t.Name, api.KindRedfishOOB, api.BMCCredentialLabelKey())
		}
	}
	// And the host-access deny-lists, which nothing else checks here: these
	// files never pass an apiserver's CEL rules.
	if err := plan.RefuseUnsafeHostAccess(p.Tests); err != nil {
		return localrun.Plan{}, nil, err
	}
	return p, warnings, nil
}

// resolveTest turns a profile entry into a concrete spec.
func (s *suite) resolveTest(profile string, i int, pt api.ProfileTest) (api.BurnInTestSpec, string, error) {
	switch {
	case pt.Inline != nil && pt.TestRef != "":
		return api.BurnInTestSpec{}, "", fmt.Errorf(
			"profile %s test %d sets both testRef and inline — they are mutually exclusive", profile, i+1)

	case pt.Inline != nil:
		name := pt.TestRef
		if name == "" {
			name = fmt.Sprintf("%s-%d", pt.Inline.Kind, i+1)
		}
		return *pt.Inline, name, nil

	case pt.TestRef != "":
		t, ok := s.Tests[pt.TestRef]
		if !ok {
			return api.BurnInTestSpec{}, "", fmt.Errorf(
				"profile %s references the test %q, which is not in this suite — "+
					"add its BurnInTest document, or pass the file that has it", profile, pt.TestRef)
		}
		return t.Spec, t.Name, nil

	default:
		return api.BurnInTestSpec{}, "", fmt.Errorf("profile %s test %d names nothing", profile, i+1)
	}
}

// profile picks the profile to run.
func (s *suite) profile(name string) (*api.BurnInProfile, error) {
	if name != "" {
		p, ok := s.Profiles[name]
		if !ok {
			return nil, fmt.Errorf("no profile %q in this suite; found: %s", name, strings.Join(s.profileNames(), ", "))
		}
		return p, nil
	}
	if len(s.Profiles) == 1 {
		return s.Profiles[s.Order[0]], nil
	}
	// Refused rather than defaulting to the first. Picking one silently means a
	// user gets a run they did not ask for, against hardware they care about.
	return nil, fmt.Errorf("this suite declares %d profiles; name one with --profile: %s",
		len(s.Profiles), strings.Join(s.profileNames(), ", "))
}

func (s *suite) profileNames() []string {
	out := append([]string(nil), s.Order...)
	sort.Strings(out)
	return out
}

// clusterOnlyFields reports the parts of a spec that only mean something under a
// scheduler.
//
// Warned about rather than silently ignored: a user whose profile sets a
// nodeSelector has a belief about where this runs, and letting that pass without
// a word would leave the belief intact and wrong.
func clusterOnlyFields(name string, spec api.BurnInTestSpec, rz *localrun.Rendezvous) []string {
	var out []string

	if spec.PairSchedule != nil {
		// A matrix is a SCHEDULE over many machines, and this process is one
		// machine. Said rather than silently ignored, because the author
		// believes N(N-1)/2 links are about to be measured.
		out = append(out, fmt.Sprintf(
			"%s has a %s pairSchedule, which only a cluster can execute: here it runs as ONE link, "+
				"between this machine and --peer. Preview the full schedule with `burnin plan --nodes a,b,c`",
			name, spec.PairSchedule.Pattern))
	}

	switch spec.Scope {
	case api.ScopePair:
		if rz == nil {
			out = append(out, fmt.Sprintf(
				"%s is Pair-scope and no --role was given: it will run with BURNIN_ROLE unset, "+
					"which a runner treats as not-applicable and skips — pass --role server here and "+
					"--role client --peer <ip> on the other machine to actually measure the link", name))
		}
	case api.ScopeGroup:
		if rz == nil || rz.Rank == nil {
			out = append(out, fmt.Sprintf(
				"%s is Group-scope and no --rank was given: it will run with BURNIN_RANK unset, which a "+
					"fabric runner treats as not-applicable and skips — pass --rank i --nranks n --collective-id ID on each "+
					"machine (--root <ip> on every rank but 0), then `burnin merge` the records", name))
		}
	case api.ScopeRack:
		out = append(out, fmt.Sprintf(
			"%s is Rack-scope: here it runs on this machine as one tray, and no rack verdict is formed — "+
				"that needs the operator, which places every tray in its rack", name))
	}
	if spec.ScaleUpDomain == api.ScaleUpDomainSame && (spec.Scope == api.ScopePair || spec.Scope == api.ScopeGroup) {
		out = append(out, fmt.Sprintf(
			"%s sets scaleUpDomain: Same, which nothing here checks — make sure the machines you pair or "+
				"group share one scale-up domain", name))
	}

	if spec.Runner != nil && spec.Runner.ReadinessProbe != nil && spec.Scope != api.ScopePair {
		// A probe on a Pair test is honoured here — the server end watches it to
		// announce its listener. Anywhere else there is nothing to gate.
		out = append(out, fmt.Sprintf(
			"%s declares a readinessProbe, which nothing here acts on outside a Pair-scope server", name))
	}
	return out
}

// unresolvableEnvWarnings names the variables a test declares that will NOT be
// set on this machine.
//
// Warned about for the same reason clusterOnlyFields warns about a
// nodeSelector: the author has a belief about what the runner will receive, and
// letting it pass without a word would leave the belief intact and wrong. The
// variable is left UNSET rather than set to "" — see localrun.ResolveEnv — so
// this warning is the only thing standing between a profile that reads a Secret
// and a runner that quietly behaves as if the Secret were blank.
func unresolvableEnvWarnings(p localrun.Plan, name string, spec api.BurnInTestSpec) []string {
	var out []string
	for _, v := range localrun.UnresolvableEnv(p, spec) {
		out = append(out, fmt.Sprintf(
			"%s declares env %s, which has no meaning outside a cluster: it will be UNSET rather than "+
				"empty, so a runner can tell it apart from a variable the cluster set to nothing", name, v))
	}
	return out
}

// acceleratorsByVendor counts the accelerators the PCI bus lists, per vendor.
func acceleratorsByVendor(h hostinfo.Host) map[string]int {
	if len(h.Accelerators) == 0 {
		return nil
	}
	out := map[string]int{}
	for _, a := range h.Accelerators {
		out[a.Vendor]++
	}
	return out
}

// vendorsOf preserves the PCI inventory so a profile can select either GPU on a hybrid host.
func vendorsOf(h hostinfo.Host) []string {
	var vendors []string
	for _, a := range h.Accelerators {
		vendors = append(vendors, a.Vendor)
	}
	return vendors
}

// baselineSource reads fromBaseline entries from --baseline-library by key,
// newest revision, or is nil when no library was given.
func (s *suite) baselineSource() plan.BaselineSource {
	if s.library == "" {
		return nil
	}
	return func(key string) (*modelbaseline.Entry, string, error) {
		revs, err := modelbaseline.Revisions(s.library, key)
		if err != nil || len(revs) == 0 {
			return nil, "", err
		}
		// Read once: the digest recorded in the plan is of the bytes decoded.
		data, err := os.ReadFile(revs[len(revs)-1])
		if err != nil {
			return nil, "", err
		}
		e, err := modelbaseline.DecodeEntry(data)
		if err != nil {
			return nil, "", fmt.Errorf("%s: %w", revs[len(revs)-1], err)
		}
		return e, modelbaseline.ContentDigest(data), nil
	}
}

// minimumEvidence resolves spec.minimumEvidence; unset is zero, which
// localrun.MissingEvidence reads as the default of one.
func minimumEvidence(v *int32) int32 {
	if v == nil {
		return 0
	}
	return *v
}

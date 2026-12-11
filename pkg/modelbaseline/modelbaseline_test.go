package modelbaseline

import (
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/verdict"
)

const rtx = "NVIDIA RTX PRO 6000 Blackwell Server Edition"

var now = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

// nodeEnv is one bare-metal run of one node, as `burnin run` files it.
func nodeEnv(node, gpu string, tflops string) contract.Envelope {
	return contract.Envelope{
		Version: contract.Version, Reason: contract.ReasonPhaseChanged, Phase: "Passed",
		DeliveryID: "d-" + node, SentAt: now,
		Run:         contract.RunRef{Namespace: "local", Name: node, UID: "uid-" + node},
		Fingerprint: map[string]string{node: "kernel=6.11.0 os=Ubuntu 24.04.3 LTS arch=amd64"},
		Results: []contract.TestResult{
			{Name: "gemm", Kind: "gemm-sweep", Scope: "Node", Phase: "Passed",
				Metrics: map[string]string{"gemmTflops": tflops, "gpuName": gpu, "deviceCount": "8", "driverVersion": "580.82.09"}},
		},
	}
}

func inputOf(t *testing.T, name string, env contract.Envelope) Input {
	t.Helper()
	b, err := json.Marshal(env)
	if err != nil {
		t.Fatal(err)
	}
	return Input{Name: name, Data: b}
}

func fiveNodes(t *testing.T) []Input {
	var in []Input
	for i, v := range []string{"100", "101", "99", "100", "102"} {
		n := "n" + strconv.Itoa(i)
		in = append(in, inputOf(t, n+"/envelopes/001.json", nodeEnv(n, rtx, v)))
	}
	return in
}

// Known answer, worked by hand: 99 100 100 101 102. Median 100; absolute
// deviations 1 0 0 1 2, so MAD 1; mean 100.4; sample SD sqrt(5.2/4); type-7
// p05 = 99 + 0.2*(100-99) = 99.2 and p95 = 101 + 0.8*(102-101) = 101.8.
func TestBuildKnownAnswer(t *testing.T) {
	e, err := Build(fiveNodes(t), Options{Now: now})
	if err != nil {
		t.Fatal(err)
	}
	if want := "nvidia-rtx-pro-6000-blackwell-server-edition-x8--driver-580.82.09"; e.Key != want {
		t.Errorf("key = %q, want %q", e.Key, want)
	}
	if e.Signature.GPUCount != 8 || e.Signature.DriverVersion != "580.82.09" || e.Signature.GPUModel != rtx {
		t.Errorf("signature = %+v", e.Signature)
	}
	d, ok := e.Metrics["gemm/gemmTflops"]
	if !ok {
		t.Fatalf("metrics = %v", e.Metrics)
	}
	approx := func(a, b float64) bool { return math.Abs(a-b) < 1e-9 }
	if d.N != 5 || d.Nodes != 5 || d.Median != 100 || d.MAD != 1 || !approx(d.Mean, 100.4) ||
		d.SD == nil || !approx(*d.SD, math.Sqrt(1.3)) || !approx(d.P05, 99.2) || !approx(d.P95, 101.8) || !d.Enforceable {
		t.Errorf("distribution = %+v", d)
	}
	if _, ok := e.Metrics["gemm/gpuName"]; ok {
		t.Error("a label entered the baseline as a quantity")
	}
	if _, ok := e.Metrics["gemm/driverVersion"]; ok {
		t.Error("an Evidence metric entered the baseline")
	}
	if len(e.Sources) != 5 || e.InputDigest != InputDigest(e.Sources) {
		t.Errorf("sources = %+v", e.Sources)
	}
	for _, s := range e.Sources {
		if len(s.SHA256) != 64 || len(s.Nodes) != 1 || s.RunUID == "" {
			t.Errorf("source without provenance: %+v", s)
		}
	}
}

func TestBuildDigestIgnoresOrderAndName(t *testing.T) {
	a := fiveNodes(t)
	b := make([]Input, len(a))
	for i := range a {
		b[len(a)-1-i] = Input{Name: "elsewhere/" + strconv.Itoa(i), Data: a[i].Data}
	}
	ea, _ := Build(a, Options{Now: now})
	eb, _ := Build(b, Options{Now: now})
	if ea.InputDigest != eb.InputDigest {
		t.Error("the input digest depends on read order or path")
	}
}

func TestBuildRefusals(t *testing.T) {
	in := fiveNodes(t)
	mixed := append(append([]Input(nil), in...), inputOf(t, "x", nodeEnv("x", "NVIDIA H100 80GB HBM3", "60")))
	noModel := nodeEnv("y", "", "100")
	delete(noModel.Results[0].Metrics, "gpuName")
	for name, c := range map[string]struct {
		in []Input
		o  Options
	}{
		"two models":         {mixed, Options{}},
		"same file twice":    {append(append([]Input(nil), in...), Input{Name: "copy", Data: in[0].Data}), Options{}},
		"asserted otherwise": {in, Options{Signature: Signature{DriverVersion: "570.1"}}},
		"no model at all":    {[]Input{inputOf(t, "y", noModel)}, Options{}},
		"not an envelope":    {[]Input{{Name: "junk", Data: []byte(`{"verdict":"ok"}`)}}, Options{}},
		"nothing finished":   {nil, Options{}},
		"one run re-encoded": {append(append([]Input(nil), in...), inputOf(t, "copy", func() contract.Envelope { e := nodeEnv("n0", rtx, "100"); e.DeliveryID = "other"; return e }())), Options{}},
	} {
		if _, err := Build(c.in, c.o); err == nil {
			t.Errorf("%s: built", name)
		}
	}
}

// What no runner prints is asserted, and narrows the key; a node label spelling
// of the same model is the same model.
func TestBuildAssertionsAndLabelSpelling(t *testing.T) {
	in := fiveNodes(t)
	env := nodeEnv("lbl", "", "100")
	delete(env.Results[0].Metrics, "gpuName")
	env.Fingerprint["lbl"] += " nvidia.com/gpu.product=NVIDIA-RTX-PRO-6000-Blackwell-Server-Edition"
	in = append(in, inputOf(t, "lbl", env))
	e, err := Build(in, Options{Now: now, Signature: Signature{CPUModel: "AMD EPYC 9575F", RunnerTag: "v0.10.4"}})
	if err != nil {
		t.Fatal(err)
	}
	if want := "nvidia-rtx-pro-6000-blackwell-server-edition-x8--cpu-amd-epyc-9575f--driver-580.82.09--runner-v0.10.4"; e.Key != want {
		t.Errorf("key = %q, want %q", e.Key, want)
	}
	if e.Metrics["gemm/gemmTflops"].Nodes != 6 {
		t.Error("the label-identified node was not pooled with its model")
	}
}

func TestBuildSkipsWhatMeasuredNothing(t *testing.T) {
	in := fiveNodes(t)
	errored := nodeEnv("bad", rtx, "1")
	errored.Results[0].Phase = "Error"
	checkpoint := nodeEnv("cp", rtx, "1")
	checkpoint.Reason = contract.ReasonCheckpoint
	pair := nodeEnv("pr", rtx, "1")
	pair.Results[0].Scope = "Pair"
	in = append(in, inputOf(t, "bad", errored), inputOf(t, "cp", checkpoint), inputOf(t, "pr", pair))
	e, err := Build(in, Options{Now: now})
	if err != nil {
		t.Fatal(err)
	}
	if d := e.Metrics["gemm/gemmTflops"]; d.N != 5 || d.Values[0] != 99 {
		t.Errorf("an errored, checkpoint or pair value entered: %+v", d)
	}
}

func TestLibraryRevisions(t *testing.T) {
	dir := t.TempDir()
	e, err := Build(fiveNodes(t), Options{Now: now})
	if err != nil {
		t.Fatal(err)
	}
	p1, err := Write(dir, e)
	if err != nil || filepath.Base(p1) != "r0001.json" || filepath.Base(filepath.Dir(p1)) != e.Key {
		t.Fatalf("first write: %s %v", p1, err)
	}
	again, _ := Build(fiveNodes(t), Options{Now: now.Add(time.Hour)})
	if p, err := Write(dir, again); !errors.Is(err, ErrUnchanged) || p != p1 {
		t.Errorf("identical inputs: %s %v, want ErrUnchanged at %s", p, err, p1)
	}
	more := append(fiveNodes(t), inputOf(t, "n5", nodeEnv("n5", rtx, "100.5")))
	e2, _ := Build(more, Options{Now: now})
	p2, err := Write(dir, e2)
	if err != nil || filepath.Base(p2) != "r0002.json" {
		t.Fatalf("second write: %s %v", p2, err)
	}
	got, path, err := Latest(dir, e.Signature)
	if err != nil || path != p2 || got.Revision != 2 || got.Metrics["gemm/gemmTflops"].N != 6 {
		t.Fatalf("latest = %s rev %v, %v", path, got, err)
	}
	if none, _, err := Latest(dir, Signature{GPUModel: "AMD Instinct MI300X"}); none != nil || err != nil {
		t.Errorf("an absent model: %v %v", none, err)
	}

	// A file edited after it was written is refused, not trusted.
	var raw map[string]any
	data, _ := os.ReadFile(p1)
	_ = json.Unmarshal(data, &raw)
	raw["inputDigest"] = "0000"
	data, _ = json.Marshal(raw)
	if err := os.WriteFile(p1, data, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(p1); err == nil {
		t.Error("a tampered entry loaded")
	}
	// A renamed revision is refused too.
	if err := os.Rename(p2, filepath.Join(filepath.Dir(p2), "r0009.json")); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(filepath.Join(filepath.Dir(p2), "r0009.json")); err == nil {
		t.Error("a renamed revision loaded")
	}
}

// One operator run over two models: each model is judged against its own
// peers, and the slow node of the larger group is the only outlier.
func TestFleetValuesGroupsByModelWithinOneRun(t *testing.T) {
	env := contract.Envelope{
		Version: contract.Version, Reason: contract.ReasonPhaseChanged, Phase: "Failed",
		Run: contract.RunRef{UID: "run-1"}, Fingerprint: map[string]string{},
	}
	add := func(node, gpu, v string) {
		env.Fingerprint[node] = "kernel=6.8"
		env.Results = append(env.Results, contract.TestResult{
			Name: "gemm", Kind: "gemm-sweep", Scope: "Node", Phase: "Passed", Nodes: []string{node},
			Metrics: map[string]string{"gemmTflops": v, "gpuName": gpu, "deviceCount": "8"},
		})
	}
	for i, v := range []string{"100", "101", "99", "100", "102", "80"} {
		add("rtx-"+strconv.Itoa(i), rtx, v)
	}
	for i, v := range []string{"50", "51", "49"} {
		add("mi-"+strconv.Itoa(i), "AMD Instinct MI300X", v)
	}
	add("rtx-silent", rtx, "")
	delete(env.Results[len(env.Results)-1].Metrics, "gemmTflops")

	pvs, err := FleetValues([]*contract.Envelope{&env}, "gemm/gemmTflops", Signature{})
	if err != nil {
		t.Fatal(err)
	}
	fs, err := verdict.EvaluateFleet(verdict.FleetGate{Metric: "gemmTflops", Tail: verdict.TailLow}, pvs)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]verdict.FleetOutcome{}
	for _, f := range fs {
		got[f.Node] = f.Outcome
	}
	want := map[string]verdict.FleetOutcome{
		"rtx-0": verdict.FleetInlier, "rtx-5": verdict.FleetOutlier, "rtx-silent": verdict.FleetMissing,
		"mi-0": verdict.FleetInsufficientPeers,
	}
	for n, w := range want {
		if got[n] != w {
			t.Errorf("%s: %s, want %s", n, got[n], w)
		}
	}
}

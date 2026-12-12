package htmlreport

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/report"
)

var update = flag.Bool("update", false, "rewrite golden files")

func checkpoint(seq int, ts string, temp1, temp2 string) *contract.Envelope {
	ecc1 := "0"
	if seq == 3 {
		ecc1 = "2"
	}
	return &contract.Envelope{
		Version: contract.Version, DeliveryID: fmt.Sprintf("cp%d", seq), Reason: contract.ReasonCheckpoint,
		SentAt: at(ts), Run: contract.RunRef{Namespace: "burnin", Name: "acceptance", UID: "uid-1", Profile: "soak"},
		Phase: "Running", CheckpointSequence: seq,
		Summary:  contract.Summary{Passed: int32(seq - 1)},
		Progress: &contract.Progress{PlannedExecutions: 4, CurrentNodes: []string{"n1"}},
		Results: []contract.TestResult{
			{Name: "gpu-burn", Kind: "gpu-burn", Phase: "Running", Nodes: []string{"n1"},
				Metrics: map[string]string{"gpuTempC": temp1, "powerDrawW": "300", "eccErrors": ecc1, "sustainedClockPct": "97.5"}},
			{Name: "gpu-burn", Kind: "gpu-burn", Phase: "Running", Nodes: []string{"n2"},
				Metrics: map[string]string{"gpuTempC": temp2, "powerDrawW": "310", "eccErrors": "3", "sustainedClockPct": "n/a"}},
		},
	}
}

const perDevice = `[{"index":0,"pciBusId":"0000:17:00.0","name":"GPU A","values":{"gpuTempC":71,"powerDrawW":402.5}},
{"index":1,"pciBusId":"0000:65:00.0","name":"GPU A","values":{"gpuTempC":null,"powerDrawW":390}}]`

func timeAwareInput() report.Input {
	final := envelope("Passed", contract.TestResult{
		Name: "gpu-burn", Kind: "gpu-burn", Phase: "Passed", Nodes: []string{"n1"},
		Metrics:   map[string]string{"deviceCount": "2", "worstDeviceIndex": "1", "gemmThroughputSpreadPct": "3.2", "gpuTempC": "75"},
		Artifacts: []contract.ArtifactRef{{Name: "per-device.json", MediaType: "application/json"}},
	})
	final.DeliveryID = "final"
	final.SentAt = at("2026-08-06T12:30:00Z")
	i := in(final)
	i.Envelopes = append([]*contract.Envelope{
		checkpoint(1, "2026-08-06T12:00:00Z", "60", "58"),
		checkpoint(2, "2026-08-06T12:10:00Z", "68", "61"),
		checkpoint(3, "2026-08-06T12:20:00Z", "74", "63"),
	}, i.Envelopes...)
	i.Artifacts = []report.Artifact{{Node: "n1", Test: "gpu-burn", Name: "per-device.json", MediaType: "application/json", Payload: []byte(perDevice)}}
	return i
}

func TestTimeAwareGolden(t *testing.T) {
	got := html(t, timeAwareInput())
	path := filepath.Join("testdata", "time-aware.golden.html")
	if *update {
		if err := os.MkdirAll("testdata", 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("%v (run go test -update)", err)
	}
	if got != string(want) {
		t.Errorf("output differs from %s; run go test -update and review the diff", path)
	}
}

func TestChartsAreSelfContainedAndAccessible(t *testing.T) {
	body := html(t, timeAwareInput())
	for _, bad := range []string{"http://", "https://", "<script", "@import"} {
		// the SVG namespace is the one permitted URL-shaped string
		if strings.Contains(strings.ReplaceAll(body, `xmlns="http://www.w3.org/2000/svg"`, ""), bad) {
			t.Errorf("document contains %q", bad)
		}
	}
	svgs := regexp.MustCompile(`(?s)<svg class="chart".*?</svg>`).FindAllString(body, -1)
	if len(svgs) != 3 { // gpuTempC, powerDrawW, sustainedClockPct (n1 only has numeric points: 3, n2 none)
		t.Fatalf("got %d charts, want 3", len(svgs))
	}
	for _, s := range svgs {
		for _, want := range []string{`role="img"`, "<title id=", "<desc id=", "aria-labelledby="} {
			if !strings.Contains(s, want) {
				t.Errorf("chart lacks %s", want)
			}
		}
		// two series must differ by marker as well as colour
		if strings.Contains(s, `class="line s1"`) && !(strings.Contains(s, "<circle") && strings.Contains(s, "<rect")) {
			t.Error("series are distinguished by colour alone")
		}
	}
}

func TestNonNumericMetricIsAGapNotAZero(t *testing.T) {
	body := html(t, timeAwareInput())
	if strings.Contains(between(body, "sustainedClockPct", "</details>"), ">0<") {
		t.Error("an n/a clock reading was drawn as zero")
	}
}

func TestHistoryListsCheckpointsInOrderAndTheVerdict(t *testing.T) {
	body := between(html(t, timeAwareInput()), "Checkpoint history", "</section>")
	i1, i2, i3, f := strings.Index(body, "<td>1</td>"), strings.Index(body, "<td>2</td>"), strings.Index(body, "<td>3</td>"), strings.Index(body, "<td>final</td>")
	if !(0 < i1 && i1 < i2 && i2 < i3 && i3 < f) {
		t.Errorf("history out of order: %d %d %d %d", i1, i2, i3, f)
	}
}

func TestPerDeviceTableShowsReadingsAndMarksWorst(t *testing.T) {
	body := between(html(t, timeAwareInput()), "Per-GPU breakdown", "</section>")
	for _, want := range []string{"0000:65:00.0", "402.5", "no reading", "1 (worst)", "gemmThroughputSpreadPct"} {
		if !strings.Contains(body, want) {
			t.Errorf("per-GPU section lacks %q", want)
		}
	}
}

func TestPerDeviceTableIsNeverReconstructedFromTheFold(t *testing.T) {
	i := timeAwareInput()
	i.Artifacts = nil
	body := between(html(t, i), "Per-GPU breakdown", "</section>")
	if !strings.Contains(body, "not supplied to the renderer") {
		t.Error("a missing per-device payload was not disclosed")
	}
	if strings.Contains(body, "<tbody>") {
		t.Error("device rows were invented without a per-device payload")
	}
}

func TestNoCheckpointsMeansNoTimeSections(t *testing.T) {
	body := html(t, in(envelope("Passed", contract.TestResult{Name: "a", Kind: "k", Phase: "Passed", Nodes: []string{"n1"}})))
	for _, s := range []string{"Checkpoint history", "Metrics over time", "Per-GPU breakdown"} {
		if strings.Contains(body, s) {
			t.Errorf("%q rendered with no data behind it", s)
		}
	}
}

func TestFaultTimelineNamesTheFirstCheckpointThatRose(t *testing.T) {
	body := between(html(t, timeAwareInput()), "Fault timeline", "</section>")
	n1 := between(body, ">n1<", "</tr>")
	if !strings.Contains(n1, "eccErrors") || !strings.Contains(n1, "<td>3</td>") {
		t.Errorf("n1 ecc rise at checkpoint 3 not reported: %s", n1)
	}
	n2 := between(body, ">n2<", "</tr>")
	if !strings.Contains(n2, "already non-zero") {
		t.Errorf("a counter non-zero at the first checkpoint must not be dated: %s", n2)
	}
}

func TestMarkdownCarriesTheSameTimeSections(t *testing.T) {
	out := md(t, timeAwareInput())
	for _, want := range []string{"## Checkpoint history", "## Fault timeline", "## Metrics over time",
		"| Series | Points | Min | Max | First | Last |", "## Per-GPU breakdown", "1 (worst)", "no reading"} {
		if !strings.Contains(out, want) {
			t.Errorf("markdown lacks %q", want)
		}
	}
	if strings.Contains(out, "<svg") {
		t.Error("markdown contains SVG")
	}
}

func TestAStatusBuiltRunCarriesTheBannerInBothFormats(t *testing.T) {
	i := timeAwareInput()
	i.FromStatus = true
	if !strings.Contains(html(t, i), report.StatusBanner) || !strings.Contains(md(t, i), report.StatusBanner) {
		t.Error("banner missing from a status-built document")
	}
	i.FromStatus = false
	if strings.Contains(html(t, i), report.StatusBanner) || strings.Contains(md(t, i), report.StatusBanner) {
		t.Error("banner shown for a delivered record")
	}
}

// Test and node names are author- and cluster-supplied, and the chart markup is
// passed to the template as trusted HTML. Every such name must reach the SVG
// escaped: a <script> in a test or node name renders as text.
func TestChartMarkupEscapesTestAndNodeNames(t *testing.T) {
	const payload = `<script>alert(1)</script>`
	i := timeAwareInput()
	for _, e := range i.Envelopes {
		for r := range e.Results {
			e.Results[r].Name = "gpu-burn" + payload
			for n := range e.Results[r].Nodes {
				e.Results[r].Nodes[n] += payload
			}
		}
	}
	body := html(t, i)
	svgs := regexp.MustCompile(`(?s)<svg class="(?:chart|sw)".*?</svg>`).FindAllString(body, -1)
	if len(svgs) == 0 {
		t.Fatal("no chart rendered; the payload was never exercised")
	}
	if !strings.Contains(strings.Join(svgs, ""), "&lt;script&gt;") {
		t.Error("the payload did not reach the chart at all, so this test exercises nothing")
	}
	if regexp.MustCompile(`(?i)<script`).MatchString(body) {
		t.Error("a test or node name reached the document as a live <script> element")
	}
}

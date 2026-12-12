package main

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

const rmaNode = "spark-043a"

// failedRunDir builds the shape a bare-metal run writes for a node that failed
// a gate: a gate on bandwidth missed, a memory test passed, identity recorded
// in metrics, and raw output holding a peer address.
func failedRunDir(t *testing.T, phase string) string {
	t.Helper()
	dir := t.TempDir()
	results := `[{"name":"gpu-bw","kind":"gpu-memory-bandwidth","phase":"` + phase + `","nodes":["spark-043a"],` +
		`"metrics":{"bandwidthGBs":"212.4","pciAddresses":"0000:01:00.0,0000:02:00.0","pciDeviceIds":"0x2e12,0x2e12",` +
		`"pciVendorIds":"0x10de,0x10de","gpuName":"NVIDIA GB10","driverVersion":"580.82.09",` +
		`"worstDeviceIndex":"1","worstDevicePciBusId":"0000:02:00.0","nvmeSerialDigests":"a1b2c3d4e5f60718"},` +
		`"message":"bandwidthGBs 212.4 below 250",` +
		`"violations":[{"index":0,"metric":"bandwidthGBs","cause":"Measurement","kind":"BelowMinimum","reason":"bandwidthGBs 212.4 is below the required minimum 250"}]},` +
		`{"name":"smoke","kind":"compute-smoke","phase":"Passed","nodes":["spark-043a"],"metrics":{"tflops":"90.1"}}]`
	files := map[string]string{
		"run.json": `{"node":"spark-043a","phase":"` + phase + `"}` + "\n",
		"envelopes/001-RunPhaseChanged.json": `{"version":"burnin.glimmer.ai/v1alpha1","deliveryId":"d1","reason":"RunPhaseChanged",` +
			`"sentAt":"2026-12-01T10:00:00Z","baseline":false,` +
			`"run":{"namespace":"local","name":"spark-043a","uid":"6f0e6c62-0e6e-4d9a-9a5b-2c1f9a6d1a77"},` +
			`"phase":"Failed","fingerprint":{"spark-043a":"kernel=6.11.0 arch=arm64"},` +
			`"results":` + results + `,"summary":{"passed":1,"failed":1,"errored":0,"skipped":0}}` + "\n",
		"raw/gpu-bw.log": "peer 10.252.161.209 reported bandwidthGBs=212.4\n",
	}
	for rel, body := range files {
		p := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := sealDir(dir); err != nil {
		t.Fatal(err)
	}
	return dir
}

// extract unpacks an archive into a fresh directory and returns it, which is
// what a vendor does first.
func extract(t *testing.T, archive string) string {
	t.Helper()
	f, err := os.Open(archive)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(gz)
	dst := t.TempDir()
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		p := filepath.Join(dst, filepath.FromSlash(h.Name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(tr)
		if err := os.WriteFile(p, b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return filepath.Join(dst, "rma-bundle")
}

func bundleOpts(out string, keep bool) rmaOptions {
	return rmaOptions{out: out, keep: keep, now: time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)}
}

func TestBundleKeepingIdentifiersHoldsTheEvidenceAVendorNeeds(t *testing.T) {
	src, err := collectResultsDir(failedRunDir(t, "Failed"))
	if err != nil {
		t.Fatal(err)
	}
	out := t.TempDir()
	made, err := writeBundles(src, bundleOpts(out, true))
	if err != nil {
		t.Fatal(err)
	}
	if len(made) != 1 || filepath.Base(made[0].path) != "rma-spark-043a.tar.gz" {
		t.Fatalf("made %+v", made)
	}
	dir := extract(t, made[0].path)

	if problems, err := verifyDir(dir); err != nil || len(problems) > 0 {
		t.Fatalf("the unpacked bundle does not verify: %v %v", problems, err)
	}
	tree := readTree(t, dir)
	for _, want := range []string{
		"bandwidthGBs 212.4 is below the required minimum 250", // the threshold and the reason
		`"observed": "212.4"`,      // the value that missed it
		"0000:02:00.0",             // the slot
		"a1b2c3d4e5f60718",         // serial digest, kept for the vendor
		"NVIDIA GB10", "580.82.09", // model and driver
		"10.252.161.209",     // raw output verbatim
		`"implicated": true`, // the device the failing test named
	} {
		if !strings.Contains(tree, want) {
			t.Errorf("the bundle lacks %q\n%s", want, tree)
		}
	}
	summary, _ := os.ReadFile(filepath.Join(dir, "SUMMARY.md"))
	if !strings.Contains(string(summary), "| bandwidthGBs | 212.4 | Measurement |") {
		t.Errorf("the summary does not tabulate the failing metric:\n%s", summary)
	}
	if strings.Contains(string(summary), "Check before returning the part") {
		t.Error("a Measurement failure carries the not-a-hardware-finding warning")
	}
	// The passing test is context only: its metrics are not evidence for the return.
	if strings.Contains(tree, "tests/smoke") {
		t.Error("the passing test's result was bundled as evidence")
	}
}

func TestDefaultBundleIsRedactedAndTerminal(t *testing.T) {
	src, err := collectResultsDir(failedRunDir(t, "Failed"))
	if err != nil {
		t.Fatal(err)
	}
	out := t.TempDir()
	made, err := writeBundles(src, bundleOpts(out, false))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(made[0].path, "spark") {
		t.Errorf("the archive is named after the node it redacted: %s", made[0].path)
	}
	dir := extract(t, made[0].path)
	if problems, _ := verifyDir(dir); len(problems) > 0 {
		t.Fatalf("redacted bundle does not verify: %v", problems)
	}
	if !isSanitized(dir) {
		t.Error("a redacted bundle must carry the terminal sanitised marker")
	}
	tree := readTree(t, dir)
	for _, leak := range []string{"spark-043a", "10.252.161.209", "a1b2c3d4e5f60718", "6f0e6c62-0e6e-4d9a-9a5b-2c1f9a6d1a77"} {
		if strings.Contains(tree, leak) {
			t.Errorf("redacted bundle still holds %q", leak)
		}
	}
	// Measurements survive exactly.
	for _, keep := range []string{"212.4", "250", "0000:02:00.0"} {
		if !strings.Contains(tree, keep) {
			t.Errorf("redaction lost %q", keep)
		}
	}
}

func TestBundleRefusesWhatCannotStandAsEvidence(t *testing.T) {
	// Altered after sealing.
	dir := failedRunDir(t, "Failed")
	if err := os.WriteFile(filepath.Join(dir, "raw", "gpu-bw.log"), []byte("edited\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := collectResultsDir(dir); err == nil || !strings.Contains(err.Error(), "not sealed and unchanged") {
		t.Errorf("a modified directory was accepted: %v", err)
	}

	// Unsealed.
	dir = failedRunDir(t, "Failed")
	os.Remove(filepath.Join(dir, sumsFile))
	if _, err := collectResultsDir(dir); err == nil {
		t.Error("an unsealed directory was accepted")
	}

	// Sanitised: its identity is a pseudonym a vendor cannot match.
	in := failedRunDir(t, "Failed")
	san := filepath.Join(t.TempDir(), "s")
	if _, err := sanitizeDir(in, san, nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := collectResultsDir(san); err == nil || !strings.Contains(err.Error(), "sanitised") {
		t.Errorf("a sanitised directory was accepted: %v", err)
	}
}

func TestNodeSelection(t *testing.T) {
	// Only an Error: not a verdict on the part, so nothing is bundled by default.
	dir := failedRunDir(t, "Failed")
	src, err := collectResultsDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for i := range src.Env.Results {
		if src.Env.Results[i].Phase == "Failed" {
			src.Env.Results[i].Phase = "Error"
			src.Env.Results[i].Violations = nil
		}
	}
	out := t.TempDir()
	if _, err := writeBundles(src, bundleOpts(out, true)); err == nil || !strings.Contains(err.Error(), "errored") {
		t.Fatalf("an errored node was bundled by default, or the refusal does not say why: %v", err)
	}
	o := bundleOpts(out, true)
	o.nodes = []string{rmaNode}
	if made, err := writeBundles(src, o); err != nil || len(made) != 1 {
		t.Fatalf("--node did not bundle the named node: %v", err)
	}
	o.nodes = []string{"nowhere"}
	if _, err := writeBundles(src, o); err == nil {
		t.Error("an unknown --node was accepted")
	}
}

func TestBundleNeverOverwritesEvidence(t *testing.T) {
	src, _ := collectResultsDir(failedRunDir(t, "Failed"))
	out := t.TempDir()
	if _, err := writeBundles(src, bundleOpts(out, true)); err != nil {
		t.Fatal(err)
	}
	if _, err := writeBundles(src, bundleOpts(out, true)); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Errorf("a second bundle overwrote the first: %v", err)
	}
}

func TestArchiveIsReproducible(t *testing.T) {
	src, _ := collectResultsDir(failedRunDir(t, "Failed"))
	a, err := writeBundles(src, bundleOpts(t.TempDir(), true))
	if err != nil {
		t.Fatal(err)
	}
	b, err := writeBundles(src, bundleOpts(t.TempDir(), true))
	if err != nil {
		t.Fatal(err)
	}
	if a[0].sha256 != b[0].sha256 {
		t.Error("the same evidence packed to different bytes")
	}
}

func TestNonMeasurementFailureIsNotPresentedAsAPartFault(t *testing.T) {
	src, _ := collectResultsDir(failedRunDir(t, "Failed"))
	src.Env.Results[0].Violations[0].Cause = "Authoring"
	made, err := writeBundles(src, bundleOpts(t.TempDir(), true))
	if err != nil {
		t.Fatal(err)
	}
	summary, _ := os.ReadFile(filepath.Join(extract(t, made[0].path), "SUMMARY.md"))
	if !strings.Contains(string(summary), "Check before returning the part") {
		t.Errorf("an Authoring failure reads as a hardware finding:\n%s", summary)
	}
}

// --- cluster ---

func rmaFakeClient(t *testing.T, phase burninv1alpha1.RunPhase, digest string) client.Client {
	t.Helper()
	s := runtime.NewScheme()
	if err := scheme.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	if err := burninv1alpha1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	now := metav1.NewTime(time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC))
	exit1 := int32(1)
	run := &burninv1alpha1.BurnInRun{
		ObjectMeta: metav1.ObjectMeta{Namespace: "burnin", Name: "acceptance-1", UID: "uid-1"},
		Spec:       burninv1alpha1.BurnInRunSpec{ProfileRef: "acceptance"},
		Status: burninv1alpha1.BurnInRunStatus{
			Phase: phase, Failed: 1,
			Results: []burninv1alpha1.TestResult{{
				Name: "dcgm", Kind: "dcgm-diag", Scope: "Node", Phase: burninv1alpha1.RunFailed,
				Nodes:   []string{"gpu-node-7"},
				Metrics: map[string]string{"eccErrors": "12", "worstDevicePciBusId": "0000:41:00.0"},
				Violations: []burninv1alpha1.Violation{{Index: 0, Metric: "eccErrors", Cause: "Measurement",
					Kind: "AboveMaximum", Reason: "eccErrors 12 is above the allowed maximum 0"}},
				Artifacts: []burninv1alpha1.ArtifactRef{
					{Name: "dcgmi.json", ConfigMap: "acceptance-1-artifacts", Key: "dcgm.pod-a.dcgmi.json", Digest: digest},
					{Name: "topo.txt", Dropped: "the run's artifact budget is exhausted"},
				},
				Attempts: []burninv1alpha1.TestAttempt{
					{Attempt: 1, Trigger: burninv1alpha1.AttemptInitial, Node: "gpu-node-7", PodName: "pod-a",
						Phase: burninv1alpha1.RunFailed, ExitCode: &exit1, StartedAt: &now},
					{Attempt: 2, Trigger: burninv1alpha1.AttemptRepeat, Node: "gpu-node-7", PodName: "pod-gone",
						Phase: burninv1alpha1.RunFailed},
				},
			}},
		},
	}
	fp := &burninv1alpha1.NodeFingerprint{
		ObjectMeta: metav1.ObjectMeta{Name: "gpu-node-7"},
		Status: burninv1alpha1.NodeFingerprintStatus{
			Kernel: "6.8.0",
			GPUs:   []burninv1alpha1.GPUInfo{{Index: 0, Model: "NVIDIA H100", DriverVer: "570.1"}},
		},
	}
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: "burnin", Name: "acceptance-1-artifacts"},
		Data:       map[string]string{"dcgm.pod-a.dcgmi.json": `{"ecc":12}`},
	}
	events := []client.Object{
		&corev1.Event{ObjectMeta: metav1.ObjectMeta{Namespace: "burnin", Name: "e1"},
			InvolvedObject: corev1.ObjectReference{Kind: "BurnInRun", Name: "acceptance-1"},
			Reason:         "TestFailed", Message: "dcgm failed on gpu-node-7"},
		&corev1.Event{ObjectMeta: metav1.ObjectMeta{Namespace: "burnin", Name: "e2"},
			InvolvedObject: corev1.ObjectReference{Kind: "Pod", Name: "pod-a"}, Reason: "Killing"},
		&corev1.Event{ObjectMeta: metav1.ObjectMeta{Namespace: "burnin", Name: "e3"},
			InvolvedObject: corev1.ObjectReference{Kind: "Pod", Name: "unrelated"}, Reason: "Pulled"},
	}
	b := fake.NewClientBuilder().WithScheme(s).WithObjects(run, fp, cm)
	for _, e := range events {
		b = b.WithObjects(e)
	}
	return b.Build()
}

func podLogs(ctx context.Context, ns, pod string) ([]byte, error) {
	if pod == "pod-gone" {
		return nil, apierrors.NewNotFound(schema.GroupResource{Resource: "pods"}, pod)
	}
	return []byte("ECC uncorrectable on 0000:41:00.0\n"), nil
}

func TestClusterBundleCollectsStatusArtifactsEventsAndLogs(t *testing.T) {
	c := rmaFakeClient(t, burninv1alpha1.RunFailed, "")
	src, err := collectRun(context.Background(), c, podLogs, "burnin", "acceptance-1", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	made, err := writeBundles(src, bundleOpts(t.TempDir(), true))
	if err != nil {
		t.Fatal(err)
	}
	dir := extract(t, made[0].path)
	if problems, _ := verifyDir(dir); len(problems) > 0 {
		t.Fatalf("does not verify: %v", problems)
	}
	tree := readTree(t, dir)
	for _, want := range []string{
		"eccErrors 12 is above the allowed maximum 0",
		`{"ecc":12}`,                        // the artifact payload
		"ECC uncorrectable on 0000:41:00.0", // the live pod's log
		"dcgm failed on gpu-node-7",         // the run's event
		"Killing",                           // the failing pod's event
		"NVIDIA H100", "570.1",              // identity from the NodeFingerprint
		"run/status.json",                        // the run status
		"the pod no longer exists",               // the gone pod's log is accounted for
		"the run's artifact budget is exhausted", // so is the dropped artifact
	} {
		if !strings.Contains(tree, want) {
			t.Errorf("cluster bundle lacks %q\n%s", want, tree)
		}
	}
	if strings.Contains(tree, "Pulled") {
		t.Error("an unrelated pod's event was bundled")
	}
}

func TestClusterBundleFlagsAnArtifactThatNoLongerMatchesItsDigest(t *testing.T) {
	c := rmaFakeClient(t, burninv1alpha1.RunFailed, "sha256:"+strings.Repeat("0", 64))
	src, err := collectRun(context.Background(), c, podLogs, "burnin", "acceptance-1", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	made, err := writeBundles(src, bundleOpts(t.TempDir(), true))
	if err != nil {
		t.Fatal(err)
	}
	m, _ := os.ReadFile(filepath.Join(extract(t, made[0].path), "MANIFEST.json"))
	if !strings.Contains(string(m), "does not match the digest") {
		t.Errorf("a digest mismatch went unrecorded:\n%s", m)
	}
}

func TestClusterBundleRefusesARunThatIsStillGoing(t *testing.T) {
	c := rmaFakeClient(t, burninv1alpha1.RunRunning, "")
	src, err := collectRun(context.Background(), c, podLogs, "burnin", "acceptance-1", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := writeBundles(src, bundleOpts(t.TempDir(), true)); err == nil || !strings.Contains(err.Error(), "still") {
		t.Errorf("an unfinished run was bundled: %v", err)
	}
	if _, err := collectRun(context.Background(), c, podLogs, "burnin", "absent", time.Now()); err == nil {
		t.Error("a missing run did not fail")
	}
}

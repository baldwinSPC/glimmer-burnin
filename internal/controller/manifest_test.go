package controller

import (
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

const manifestJSON = `{"components": [{"metric": "biosVersion", "allowed": ["2.3.4"]}]}`

func fingerprintTest(name string, thresholds ...burninv1alpha1.Threshold) *burninv1alpha1.BurnInTest {
	return &burninv1alpha1.BurnInTest{
		ObjectMeta: metav1.ObjectMeta{Namespace: "burnin", Name: name},
		Spec: burninv1alpha1.BurnInTestSpec{
			Kind:       burninv1alpha1.KindFingerprintProbe,
			Scope:      burninv1alpha1.ScopeNode,
			Runner:     &burninv1alpha1.RunnerSpec{Image: "example.invalid/fingerprint-probe:v1"},
			Thresholds: thresholds,
		},
	}
}

func manifestProfile(cmName, key string) *burninv1alpha1.BurnInProfile {
	p := profile("acceptance", nil, false, testRef("fw"))
	p.Spec.ManifestRef = &burninv1alpha1.ManifestRef{Name: cmName, Key: key}
	return p
}

func manifestConfigMap(name string, data map[string]string) *corev1.ConfigMap {
	return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "burnin", Name: name}, Data: data}
}

var biosConformant = burninv1alpha1.Threshold{Metric: "biosVersionConformant", Comparison: burninv1alpha1.EQ, Value: "1"}

func runFingerprint(t *testing.T, stdout string, objs ...client.Object) *burninv1alpha1.BurnInRun {
	t.Helper()
	h := newHarness(t, append([]client.Object{gb10Node("spark-a"), newRun("run1", "acceptance", "spark-a")}, objs...)...)
	h.reconcile("run1")
	h.reconcile("run1")
	if pod, ok := h.pods("run1")["spark-a"]; ok {
		h.finishPod(pod, 0, stdout, "Completed")
	}
	h.reconcileUntilSettled("run1")
	return h.run("run1")
}

func TestManifest_OffManifestFirmwareFailsItsGate(t *testing.T) {
	run := runFingerprint(t, "biosVersion=2.3.5\nacceleratorCount=0\n",
		fingerprintTest("fw", biosConformant),
		manifestProfile("expected", ""),
		manifestConfigMap("expected", map[string]string{burninv1alpha1.ManifestKeyDefault: manifestJSON}))
	if run.Status.Phase != burninv1alpha1.RunFailed {
		t.Fatalf("phase = %q, want Failed", run.Status.Phase)
	}
	m := run.Status.Results[0].Metrics
	if m["biosVersionConformant"] != "0" || m["manifestNonConformant"] != "1" || !strings.Contains(m["manifestDetail"], "2.3.5") {
		t.Errorf("derived metrics not recorded on the result: %v", m)
	}
}

func TestManifest_ConformingFirmwarePasses(t *testing.T) {
	run := runFingerprint(t, "biosVersion=2.3.4\nacceleratorCount=0\n",
		fingerprintTest("fw", biosConformant),
		manifestProfile("expected", "bios.json"),
		manifestConfigMap("expected", map[string]string{"bios.json": manifestJSON}))
	if run.Status.Phase != burninv1alpha1.RunPassed {
		t.Fatalf("phase = %q, want Passed (%+v)", run.Status.Phase, run.Status.Results)
	}
}

// Without a manifest the gate has nothing to read and fails closed: the
// derived metric is never invented.
func TestManifest_NoManifestFailsTheGateClosed(t *testing.T) {
	run := runFingerprint(t, "biosVersion=2.3.4\nacceleratorCount=0\n",
		fingerprintTest("fw", biosConformant),
		profile("acceptance", nil, false, testRef("fw")))
	if run.Status.Phase != burninv1alpha1.RunFailed {
		t.Fatalf("phase = %q, want Failed", run.Status.Phase)
	}
}

func TestManifest_UnusableManifestRefusesTheRun(t *testing.T) {
	for name, objs := range map[string][]client.Object{
		"missing ConfigMap": {manifestProfile("expected", "")},
		"missing key":       {manifestProfile("expected", ""), manifestConfigMap("expected", map[string]string{"other": manifestJSON})},
		"does not parse":    {manifestProfile("expected", ""), manifestConfigMap("expected", map[string]string{burninv1alpha1.ManifestKeyDefault: `{"components": []}`})},
	} {
		t.Run(name, func(t *testing.T) {
			run := runFingerprint(t, "", append(objs, fingerprintTest("fw", biosConformant))...)
			if run.Status.Phase != burninv1alpha1.RunError {
				t.Fatalf("phase = %q, want Error", run.Status.Phase)
			}
			if msg := run.Status.Results[0].Message; !strings.Contains(msg, "manifestRef") {
				t.Errorf("message does not name manifestRef: %q", msg)
			}
		})
	}
}

func TestManifest_PerModelPicksTheNodesModel(t *testing.T) {
	p := manifestProfile("expected", "")
	p.Spec.ManifestRef.PerModel = true
	run := runFingerprint(t, "acceleratorModels=NVIDIA H100 SXM5 80GB\nbiosVersion=2.3.4\nacceleratorCount=1\n",
		fingerprintTest("fw", biosConformant), p,
		manifestConfigMap("expected", map[string]string{
			"NVIDIA-H100-SXM5-80GB": manifestJSON,
			"default":               `{"components": [{"metric": "biosVersion", "allowed": ["0.0.1"]}]}`,
		}))
	if run.Status.Phase != burninv1alpha1.RunPassed {
		t.Fatalf("phase = %q, want Passed: the H100 key allows 2.3.4 (%+v)", run.Status.Phase, run.Status.Results)
	}
}

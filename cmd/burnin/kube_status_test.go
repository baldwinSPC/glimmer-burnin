package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/report"
)

func TestRunWithNoSinkDeliveryRendersFromStatus(t *testing.T) {
	if err := burninv1alpha1.AddToScheme(scheme.Scheme); err != nil {
		t.Fatal(err)
	}
	run := &burninv1alpha1.BurnInRun{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "r", UID: "uid-9"},
		Spec:       burninv1alpha1.BurnInRunSpec{ProfileRef: "p"},
		Status:     burninv1alpha1.BurnInRunStatus{Phase: burninv1alpha1.RunPassed, Passed: 1},
	}
	profile := &burninv1alpha1.BurnInProfile{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "p"}}
	c := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(run, profile).Build()

	in, err := loadWith(context.Background(), c, "ns", "r")
	if err != nil {
		t.Fatalf("a run without a sink must render from status: %v", err)
	}
	v, final := in.Verdict()
	if v == nil || !final || v.Run.Name != "r" || v.Phase != "Passed" {
		t.Errorf("verdict = %+v final=%v", v, final)
	}
	if len(in.Checkpoints()) != 0 {
		t.Error("status rendering must not invent checkpoints")
	}
}

func TestPerDeviceTableIsReadFromTheReferencedConfigMap(t *testing.T) {
	payload := `[{"index":0,"values":{}}]`
	sum := sha256.Sum256([]byte(payload))
	good := "sha256:" + hex.EncodeToString(sum[:])
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "r-artifacts"},
		Data: map[string]string{"k": payload}}
	c := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(cm).Build()

	for _, tc := range []struct {
		digest string
		want   int
	}{{good, 1}, {"sha256:" + hex.EncodeToString(make([]byte, 32)), 0}} {
		e := envelopeFromStatus(&burninv1alpha1.BurnInRun{
			ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "r", UID: "u"},
			Status:     burninv1alpha1.BurnInRunStatus{Phase: burninv1alpha1.RunPassed},
		}, time.Now())
		e.Results = append(e.Results, resultWithArtifact("n1", "gpu-burn", "r-artifacts", "k", tc.digest))
		if got := artifactsFor(context.Background(), c, "ns", e1(e)); len(got) != tc.want {
			t.Errorf("digest %s: got %d artifacts, want %d", tc.digest[:12], len(got), tc.want)
		}
	}
}

func e1(e *contract.Envelope) []*contract.Envelope { return []*contract.Envelope{e} }

func resultWithArtifact(node, test, cm, key, digest string) contract.TestResult {
	return contract.TestResult{Name: test, Kind: test, Phase: "Passed", Nodes: []string{node},
		Artifacts: []contract.ArtifactRef{{Name: "per-device.json", ConfigMap: cm, Key: key, Digest: digest}}}
}

func TestMachineFormatsRefuseStatusFallbackUnlessAllowed(t *testing.T) {
	in := report.Input{FromStatus: true}
	for _, format := range []string{"nvvs-json", "junit"} {
		if checkStatusFallback(in, reportFlags{format: format}) == nil {
			t.Errorf("%s rendered a status-built run without --allow-status-fallback", format)
		}
		if err := checkStatusFallback(in, reportFlags{format: format, allowStatusFallback: true}); err != nil {
			t.Errorf("%s with the flag: %v", format, err)
		}
	}
	for _, format := range []string{"html", "markdown"} {
		if err := checkStatusFallback(in, reportFlags{format: format}); err != nil {
			t.Errorf("%s carries a banner and must render: %v", format, err)
		}
	}
	if err := checkStatusFallback(report.Input{}, reportFlags{format: "junit"}); err != nil {
		t.Errorf("a delivered record must be unaffected: %v", err)
	}
}

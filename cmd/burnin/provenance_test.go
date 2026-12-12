package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/baldwinSPC/glimmer-burnin/internal/sink"
	"github.com/baldwinSPC/glimmer-burnin/pkg/attest"
	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/localrun"
)

const (
	imageA = "ghcr.io/example/runner@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	imageB = "ghcr.io/example/other:v2"
)

// ─── Runner images in the predicate ──────────────────────────────────────────

// The images `burnin run` handed to the runtime reach the signed predicate,
// through the envelope, where verify re-derives them.
func TestASignedRunNamesTheRunnerImagesItExecuted(t *testing.T) {
	keyPath, pubPath, _ := testKeys(t)
	signer, err := attest.LoadSigner(keyPath)
	if err != nil {
		t.Fatal(err)
	}
	rep := sampleReport()
	rep.Results[0].RunnerImages = []string{imageA}
	rep.Results[1].RunnerImages = []string{imageB, imageA}
	dir := t.TempDir()
	fileResults(dir, rep, nil, localrun.Plan{Tests: []localrun.PlannedTest{{Name: "smoke", Required: true}}}, signer)

	if err := runVerify([]string{"--key", pubPath, dir}); err != nil {
		t.Fatalf("verify --key: %v", err)
	}
	ab, err := os.ReadFile(filepath.Join(dir, attestFile))
	if err != nil {
		t.Fatal(err)
	}
	v, err := loadVerifier(pubPath)
	if err != nil {
		t.Fatal(err)
	}
	st, problems, err := verifyAttestation(dir, ab, v)
	if err != nil || len(problems) > 0 {
		t.Fatalf("verify: %v %v", err, problems)
	}
	if want := []string{imageB, imageA}; st.Predicate.Verdict == nil || !reflect.DeepEqual(st.Predicate.Verdict.RunnerImages, want) {
		t.Fatalf("signed runnerImages = %+v, want sorted and de-duplicated %v", st.Predicate.Verdict, want)
	}
}

// Tamper tests: the images are bound both ways. A predicate naming other
// images than the evidence fails even under the right key, and evidence edited
// to name other images fails the digest.
func TestRunnerImagesCannotBeSwappedInThePredicateOrTheEnvelope(t *testing.T) {
	keyPath, pubPath, pub := testKeys(t)
	env := contract.Envelope{}
	if err := json.Unmarshal(terminalEnvelopeJSON(t, "Passed"), &env); err != nil {
		t.Fatal(err)
	}
	env.Results[0].RunnerImages = []string{imageA}
	b, _ := json.MarshalIndent(env, "", "  ")
	f := filepath.Join(t.TempDir(), "envelope.json")
	if err := os.WriteFile(f, b, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := runAttest([]string{"sign", "--key", keyPath, f}); err != nil {
		t.Fatal(err)
	}
	if err := runAttest([]string{"verify", "--key", pubPath, f}); err != nil {
		t.Fatalf("verify: %v", err)
	}

	// The signer's tool claims a different image than the evidence names.
	st, err := statementFor(f)
	if err != nil {
		t.Fatal(err)
	}
	st.Predicate.Verdict.RunnerImages = []string{imageB}
	kb, _ := os.ReadFile(keyPath)
	key, _ := attest.ParsePrivateKey(kb)
	forged, err := attest.Sign(st, key)
	if err != nil {
		t.Fatal(err)
	}
	forgedPath := filepath.Join(t.TempDir(), "forged.dsse.json")
	if err := writeAttestation(forgedPath, forged); err != nil {
		t.Fatal(err)
	}
	if p := attestProblems(t, f, forgedPath, pub); len(p) != 1 || !strings.Contains(p[0], "predicate does not match") {
		t.Errorf("forged predicate: problems = %v", p)
	}

	// The evidence edited to name another image.
	edited := strings.Replace(string(b), imageA, imageB, 1)
	if err := os.WriteFile(f, []byte(edited), 0o644); err != nil {
		t.Fatal(err)
	}
	if p := attestProblems(t, f, f+".dsse.json", pub); len(p) != 1 || !strings.Contains(p[0], "has changed since it was signed") {
		t.Errorf("edited image: problems = %v", p)
	}
}

// ─── ConfigMap sink entries ──────────────────────────────────────────────────

// exportSink delivers envs through the real ConfigMap sink and writes the
// result as 'kubectl get configmap -o json' would.
func exportSink(t *testing.T, signer attest.Signer, envs ...*contract.Envelope) (string, *corev1.ConfigMap) {
	t.Helper()
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	c := fake.NewClientBuilder().WithScheme(scheme).Build()
	s := &sink.ConfigMap{Client: c, Namespace: "burnin", Name: "results", Signer: signer}
	for _, e := range envs {
		if err := s.Deliver(context.Background(), e); err != nil {
			t.Fatal(err)
		}
	}
	var cm corev1.ConfigMap
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "burnin", Name: "results"}, &cm); err != nil {
		t.Fatal(err)
	}
	return writeExport(t, &cm), &cm
}

func writeExport(t *testing.T, cm *corev1.ConfigMap) string {
	t.Helper()
	cm.APIVersion, cm.Kind = "v1", "ConfigMap"
	b, err := json.Marshal(cm)
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(t.TempDir(), "cm.json")
	if err := os.WriteFile(p, b, 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func sinkEnvelope(t *testing.T, phase string) *contract.Envelope {
	t.Helper()
	var e contract.Envelope
	if err := json.Unmarshal(terminalEnvelopeJSON(t, phase), &e); err != nil {
		t.Fatal(err)
	}
	e.Results[0].RunnerImages = []string{imageA}
	return &e
}

func TestVerifyConfigMapAcceptsSignedEntries(t *testing.T) {
	keyPath, pubPath, _ := testKeys(t)
	signer, err := attest.LoadSigner(keyPath)
	if err != nil {
		t.Fatal(err)
	}
	running := sinkEnvelope(t, "Running")
	path, _ := exportSink(t, signer, running, sinkEnvelope(t, "Passed"))
	if err := runVerify([]string{"--key", pubPath, "--configmap", path}); err != nil {
		t.Fatalf("verify --configmap: %v", err)
	}
	if err := runVerify([]string{"--key", pubPath, "--configmap", path, "--entry", running.DeliveryID}); err != nil {
		t.Fatalf("verify --entry: %v", err)
	}
	_, otherPub, _ := testKeys(t)
	if err := runVerify([]string{"--key", otherPub, "--configmap", path}); exitCodeOf(err) != exitFail {
		t.Errorf("the wrong key: err = %v, want exit %d", err, exitFail)
	}
}

// Every way a ConfigMap's record can be falsified fails closed.
func TestVerifyConfigMapCatchesTampering(t *testing.T) {
	keyPath, pubPath, _ := testKeys(t)
	signer, err := attest.LoadSigner(keyPath)
	if err != nil {
		t.Fatal(err)
	}
	passed := sinkEnvelope(t, "Passed")
	attKey := passed.DeliveryID + sink.ConfigMapAttestationSuffix

	cases := []struct {
		name   string
		mutate func(cm *corev1.ConfigMap)
		want   string
	}{
		{"an edited verdict", func(cm *corev1.ConfigMap) {
			cm.Data[passed.DeliveryID] = strings.Replace(cm.Data[passed.DeliveryID], `"Passed"`, `"Failed"`, 1)
		}, "has changed since it was signed"},
		{"an edited runner image", func(cm *corev1.ConfigMap) {
			cm.Data[passed.DeliveryID] = strings.Replace(cm.Data[passed.DeliveryID], imageA, imageB, 1)
		}, "has changed since it was signed"},
		{"a stripped attestation", func(cm *corev1.ConfigMap) {
			delete(cm.BinaryData, attKey)
		}, "not signed"},
		{"a deleted verdict", func(cm *corev1.ConfigMap) {
			delete(cm.Data, passed.DeliveryID)
		}, "its envelope is gone"},
		{"an injected unsigned entry", func(cm *corev1.ConfigMap) {
			cm.Data["forged"] = cm.Data[passed.DeliveryID]
		}, "not signed"},
		{"a corrupted signature", func(cm *corev1.ConfigMap) {
			cm.BinaryData[attKey] = bytes.Replace(cm.BinaryData[attKey], []byte(`"sig":"`), []byte(`"sig":"AAAA`), 1)
		}, "signature"},
		{"everything removed", func(cm *corev1.ConfigMap) {
			cm.Data, cm.BinaryData = nil, nil
		}, "nothing was verified"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, cm := exportSink(t, signer, sinkEnvelope(t, "Running"), passed)
			tc.mutate(cm)
			path := writeExport(t, cm)
			if err := runVerify([]string{"--key", pubPath, "--configmap", path}); exitCodeOf(err) != exitFail {
				t.Fatalf("err = %v, want exit %d", err, exitFail)
			}
			if p := configMapProblems(t, path, pubPath); !strings.Contains(p, tc.want) {
				t.Errorf("problems do not say %q:\n%s", tc.want, p)
			}
		})
	}
}

// configMapProblems is every problem verify reports for an export, joined.
func configMapProblems(t *testing.T, path, pubPath string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var cm exportedConfigMap
	if err := json.Unmarshal(b, &cm); err != nil {
		t.Fatal(err)
	}
	v, err := loadVerifier(pubPath)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, r := range verifyConfigMap(cm, v, "") {
		for _, p := range r.problems {
			out = append(out, r.key+": "+p)
		}
	}
	return strings.Join(out, "\n")
}

func TestVerifyConfigMapUsage(t *testing.T) {
	_, pubPath, _ := testKeys(t)
	for _, args := range [][]string{
		{"--configmap", "cm.json"},                          // no key
		{"--key", pubPath, "--configmap", "cm.json", "DIR"}, // a DIR too
		{"--key", pubPath, "--entry", "x", "DIR"},           // --entry alone
		{"--key", pubPath, "--configmap", filepath.Join(t.TempDir(), "missing.json")},
	} {
		if err := runVerify(args); exitCodeOf(err) != exitError {
			t.Errorf("verify %v: err = %v, want exit %d", args, err, exitError)
		}
	}
}

// ─── HMAC from the CLI ───────────────────────────────────────────────────────

func TestSinkHMACKeyFileSignsDeliveries(t *testing.T) {
	key := bytes.Repeat([]byte{0x5a}, sink.MinHMACKeyBytes)
	keyFile := filepath.Join(t.TempDir(), "hmac")
	if err := os.WriteFile(keyFile, key, 0o600); err != nil {
		t.Fatal(err)
	}
	var body []byte
	var header string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ = io.ReadAll(r.Body)
		header = r.Header.Get(sink.HMACHeader)
	}))
	defer srv.Close()

	s, err := sinkFlags{url: srv.URL, hmacKeyFile: keyFile, timeout: time.Second}.deliverer()
	if err != nil {
		t.Fatal(err)
	}
	deliver(context.Background(), io.Discard, s, *sinkEnvelope(t, "Passed"))
	if !sink.VerifyHMAC(key, body, header) {
		t.Fatalf("the delivery's %s does not verify: %q", sink.HMACHeader, header)
	}
	if sink.VerifyHMAC(key, bytes.Replace(body, []byte(`"Passed"`), []byte(`"Failed"`), 1), header) {
		t.Error("a modified body verified")
	}

	short := filepath.Join(t.TempDir(), "short")
	if err := os.WriteFile(short, []byte("short\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := (sinkFlags{url: srv.URL, hmacKeyFile: short}).deliverer(); err == nil {
		t.Error("a short HMAC key was accepted")
	}
	if _, err := (sinkFlags{hmacKeyFile: keyFile}).deliverer(); err == nil {
		t.Error("--sink-hmac-key-file without --sink-url was accepted")
	}
}

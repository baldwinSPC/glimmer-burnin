package report

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
)

func writeRunDir(t *testing.T, digest string, payload []byte) string {
	t.Helper()
	dir := t.TempDir()
	env := contract.Envelope{
		Version: contract.Version, DeliveryID: "d1", Reason: contract.ReasonPhaseChanged,
		SentAt: time.Date(2026, 8, 6, 12, 0, 0, 0, time.UTC),
		Run:    contract.RunRef{Namespace: "ns", Name: "r", UID: "u1"}, Phase: "Passed",
		Results: []contract.TestResult{{Name: "gpu-burn", Kind: "gpu-burn", Phase: "Passed", Nodes: []string{"n1"},
			Artifacts: []contract.ArtifactRef{{Name: PerDeviceArtifact, Digest: digest}}}},
	}
	b, _ := json.Marshal(env)
	if err := os.WriteFile(filepath.Join(dir, "d1.json"), b, 0o644); err != nil {
		t.Fatal(err)
	}
	if payload != nil {
		sub := filepath.Join(dir, "n1", "gpu-burn")
		if err := os.MkdirAll(sub, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(sub, PerDeviceArtifact), payload, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestLoadDirFillsPerDeviceArtifacts(t *testing.T) {
	payload := []byte(`[{"index":0,"values":{}}]`)
	sum := sha256.Sum256(payload)
	in, err := LoadDir(writeRunDir(t, "sha256:"+hex.EncodeToString(sum[:]), payload))
	if err != nil {
		t.Fatal(err)
	}
	if len(in.Artifacts) != 1 || in.Artifacts[0].Node != "n1" || in.Artifacts[0].Test != "gpu-burn" || string(in.Artifacts[0].Payload) != string(payload) {
		t.Errorf("artifacts = %+v", in.Artifacts)
	}
}

func TestLoadDirRefusesAnArtifactThatChangedSinceItWasRecorded(t *testing.T) {
	_, err := LoadDir(writeRunDir(t, "sha256:"+strings.Repeat("0", 64), []byte(`[]`)))
	if err == nil || !strings.Contains(err.Error(), "digest") {
		t.Fatalf("err = %v, want a digest mismatch", err)
	}
}

func TestLoadDirWithoutTheArtifactFileSuppliesNothing(t *testing.T) {
	in, err := LoadDir(writeRunDir(t, "", nil))
	if err != nil || len(in.Artifacts) != 0 {
		t.Fatalf("artifacts = %v, err = %v", in.Artifacts, err)
	}
}

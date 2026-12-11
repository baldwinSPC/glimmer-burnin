package main

import (
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/baldwinSPC/glimmer-burnin/pkg/attest"
	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
)

func testKeys(t *testing.T) (keyPath, pubPath string, pub ed25519.PublicKey) {
	t.Helper()
	dir := t.TempDir()
	priv, pubPEM, err := attest.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	keyPath, pubPath = filepath.Join(dir, "k.key"), filepath.Join(dir, "k.pub")
	if err := os.WriteFile(keyPath, priv, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pubPath, pubPEM, 0o644); err != nil {
		t.Fatal(err)
	}
	pub, err = attest.ParsePublicKey(pubPEM)
	if err != nil {
		t.Fatal(err)
	}
	return keyPath, pubPath, pub
}

func terminalEnvelopeJSON(t *testing.T, phase string) []byte {
	t.Helper()
	env := contract.Envelope{
		Version:     contract.Version,
		DeliveryID:  contract.NewDeliveryID("uid-1", contract.ReasonPhaseChanged, phase),
		Reason:      contract.ReasonPhaseChanged,
		SentAt:      time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC),
		Run:         contract.RunRef{Namespace: "local", Name: "spark-a", UID: "uid-1"},
		Phase:       phase,
		Fingerprint: map[string]string{"gpu.0.serial": "S123"},
		Results:     []contract.TestResult{{Name: "smoke", Kind: "ComputeSmoke", Phase: phase, Nodes: []string{"spark-a"}}},
	}
	b, err := json.MarshalIndent(env, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// signedResultsDir is a sealed directory holding a real terminal envelope,
// signed through the CLI.
func signedResultsDir(t *testing.T) (dir, keyPath, pubPath string, pub ed25519.PublicKey) {
	t.Helper()
	dir = t.TempDir()
	for rel, body := range map[string][]byte{
		"run.json":              []byte(`{"node":"spark-a"}`),
		terminalEnvelopeRel:     terminalEnvelopeJSON(t, "Failed"),
		"raw/compute-smoke.log": []byte("throughput_tflops=12\n"),
	} {
		p := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, body, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := sealDir(dir); err != nil {
		t.Fatal(err)
	}
	keyPath, pubPath, pub = testKeys(t)
	if err := runAttest([]string{"sign", "--key", keyPath, dir}); err != nil {
		t.Fatalf("attest sign: %v", err)
	}
	return dir, keyPath, pubPath, pub
}

func attestProblems(t *testing.T, target, attPath string, pub ed25519.PublicKey) []string {
	t.Helper()
	b, err := os.ReadFile(attPath)
	if err != nil {
		t.Fatal(err)
	}
	v, err := attest.NewVerifier(pub)
	if err != nil {
		t.Fatal(err)
	}
	_, p, err := verifyAttestation(target, b, v)
	if err != nil {
		t.Fatalf("verifyAttestation: %v", err)
	}
	return p
}

func TestASignedResultsDirectoryVerifies(t *testing.T) {
	dir, _, pubPath, pub := signedResultsDir(t)
	if err := runAttest([]string{"verify", "--key", pubPath, dir}); err != nil {
		t.Fatalf("attest verify: %v", err)
	}
	b, _ := os.ReadFile(filepath.Join(dir, attestFile))
	var env attest.Envelope
	if err := json.Unmarshal(b, &env); err != nil {
		t.Fatal(err)
	}
	st, err := attest.Verify(env, pub)
	if err != nil {
		t.Fatal(err)
	}
	v := st.Predicate.Verdict
	if st.Predicate.Kind != attest.KindResultsDirectory || v == nil || v.Phase != "Failed" || v.Run.UID != "uid-1" ||
		strings.Join(v.Nodes, ",") != "spark-a" || v.Fingerprint["gpu.0.serial"] != "S123" {
		t.Errorf("predicate does not carry the envelope's verdict: %+v", st.Predicate)
	}
	if st.Subject[0].Name != sumsFile {
		t.Errorf("subject = %s, want %s", st.Subject[0].Name, sumsFile)
	}
}

// The attestation lives in the directory but is not part of the seal, so it
// must not make `burnin verify` report an unlisted file.
func TestTheAttestationDoesNotBreakTheSeal(t *testing.T) {
	dir, _, _, _ := signedResultsDir(t)
	if p := mustVerify(t, dir); len(p) != 0 {
		t.Fatalf("burnin verify on a signed directory: %v", p)
	}
	// ...but only at the top level. One nested anywhere else is an ordinary
	// file the run did not write.
	nested := filepath.Join(dir, "raw", attestFile)
	if err := os.WriteFile(nested, []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	if p := mustVerify(t, dir); len(p) != 1 || !strings.Contains(p[0], "not in SHA256SUMS") {
		t.Fatalf("a nested %s was ignored by the seal: %v", attestFile, p)
	}
}

func TestAFileEditedAfterSigningFails(t *testing.T) {
	dir, _, _, pub := signedResultsDir(t)
	log := filepath.Join(dir, "raw", "compute-smoke.log")
	if err := os.WriteFile(log, []byte("throughput_tflops=99\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	p := attestProblems(t, dir, filepath.Join(dir, attestFile), pub)
	if len(p) == 0 || !strings.Contains(strings.Join(p, "\n"), "has changed since the run sealed it") {
		t.Fatalf("edit without reseal: problems = %v", p)
	}

	// Resealing is exactly what a checksum cannot catch and a signature must.
	if err := sealDir(dir); err != nil {
		t.Fatal(err)
	}
	if p := mustVerify(t, dir); len(p) != 0 {
		t.Fatalf("precondition: the forged seal should verify: %v", p)
	}
	p = attestProblems(t, dir, filepath.Join(dir, attestFile), pub)
	if len(p) != 1 || !strings.Contains(p[0], "SHA256SUMS has changed since it was signed") {
		t.Fatalf("edit and reseal: problems = %v", p)
	}
}

func TestTheWrongKeyFails(t *testing.T) {
	dir, _, _, _ := signedResultsDir(t)
	_, otherPub, _ := testKeys(t)
	err := runAttest([]string{"verify", "--key", otherPub, dir})
	if code := exitCodeOf(err); code != exitFail {
		t.Fatalf("verify with another key: err = %v (code %d), want exit %d", err, code, exitFail)
	}
}

// A signer holding the right key cannot vouch for a verdict the evidence does
// not hold: the predicate is re-derived and compared.
func TestAPredicateThatDisagreesWithTheEvidenceFails(t *testing.T) {
	dir, keyPath, _, pub := signedResultsDir(t)
	st, err := statementFor(dir)
	if err != nil {
		t.Fatal(err)
	}
	st.Predicate.Verdict.Phase = "Passed"
	kb, _ := os.ReadFile(keyPath)
	key, _ := attest.ParsePrivateKey(kb)
	env, err := attest.Sign(st, key)
	if err != nil {
		t.Fatal(err)
	}
	forged := filepath.Join(t.TempDir(), "forged.json")
	if err := writeAttestation(forged, env); err != nil {
		t.Fatal(err)
	}
	p := attestProblems(t, dir, forged, pub)
	if len(p) != 1 || !strings.Contains(p[0], "predicate does not match") {
		t.Fatalf("problems = %v", p)
	}
}

func TestAnUnsealedOrTamperedDirectoryIsNotSigned(t *testing.T) {
	keyPath, _, _ := testKeys(t)
	unsealed := t.TempDir()
	if err := os.WriteFile(filepath.Join(unsealed, "run.json"), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	err := runAttest([]string{"sign", "--key", keyPath, unsealed})
	if exitCodeOf(err) != exitError || !strings.Contains(err.Error(), "not sealed") {
		t.Fatalf("sign unsealed: %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(unsealed, attestFile)); statErr == nil {
		t.Fatal("an attestation was written for an unsealed directory")
	}
}

func TestAnEnvelopeFileSignsAndVerifies(t *testing.T) {
	keyPath, pubPath, pub := testKeys(t)
	f := filepath.Join(t.TempDir(), "envelope.json")
	if err := os.WriteFile(f, terminalEnvelopeJSON(t, "Passed"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := runAttest([]string{"sign", "--key", keyPath, f}); err != nil {
		t.Fatalf("sign: %v", err)
	}
	att := f + ".dsse.json"
	if err := runAttest([]string{"verify", "--key", pubPath, f}); err != nil {
		t.Fatalf("verify: %v", err)
	}

	// One byte: whitespace, even, because the subject is the exact bytes.
	b, _ := os.ReadFile(f)
	if err := os.WriteFile(f, append(b, ' '), 0o644); err != nil {
		t.Fatal(err)
	}
	if p := attestProblems(t, f, att, pub); len(p) != 1 || !strings.Contains(p[0], "has changed since it was signed") {
		t.Fatalf("problems = %v", p)
	}
}

func TestAnInvalidEnvelopeIsNotSigned(t *testing.T) {
	keyPath, _, _ := testKeys(t)
	f := filepath.Join(t.TempDir(), "envelope.json")
	if err := os.WriteFile(f, []byte(`{"phase":"Passed"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := runAttest([]string{"sign", "--key", keyPath, f}); exitCodeOf(err) != exitError {
		t.Fatalf("sign of an invalid envelope: %v", err)
	}
}

// An attestation about one kind of thing is not accepted for another, even
// when the key is right.
func TestAnAttestationForADirectoryIsNotAcceptedForAFile(t *testing.T) {
	dir, _, _, pub := signedResultsDir(t)
	f := filepath.Join(t.TempDir(), "SHA256SUMS")
	b, _ := os.ReadFile(filepath.Join(dir, sumsFile))
	if err := os.WriteFile(f, b, 0o644); err != nil {
		t.Fatal(err)
	}
	p := attestProblems(t, f, filepath.Join(dir, attestFile), pub)
	if len(p) != 1 || !strings.Contains(p[0], "not an envelope file") {
		t.Fatalf("problems = %v", p)
	}
}

// A directory with no terminal envelope — a rank's record — is signable, and
// says it carries no verdict rather than implying one.
func TestADirectoryWithoutAVerdictSignsWithNone(t *testing.T) {
	dir := sealedDir(t)
	if err := os.Remove(filepath.Join(dir, terminalEnvelopeRel)); err != nil {
		t.Fatal(err)
	}
	if err := sealDir(dir); err != nil {
		t.Fatal(err)
	}
	st, err := statementFor(dir)
	if err != nil {
		t.Fatal(err)
	}
	if st.Predicate.Verdict != nil {
		t.Fatalf("verdict invented for a directory without one: %+v", st.Predicate.Verdict)
	}
}

func TestKeygenRefusesToOverwrite(t *testing.T) {
	prefix := filepath.Join(t.TempDir(), "k")
	if err := runAttest([]string{"keygen", "--out", prefix}); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(prefix + ".key")
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("private key mode %v, want 0600", fi.Mode().Perm())
	}
	if err := runAttest([]string{"keygen", "--out", prefix}); exitCodeOf(err) != exitError {
		t.Fatalf("second keygen over the same prefix: %v", err)
	}
}

// exitCodeOf is the code main would exit with: 0 for nil, the carried code
// for an exitErr, and -1 for anything else (main would exit 1, but a test that
// sees -1 knows a path forgot to classify its error).
func exitCodeOf(err error) int {
	if err == nil {
		return 0
	}
	var ex *exitErr
	if errors.As(err, &ex) {
		return ex.code
	}
	return -1
}

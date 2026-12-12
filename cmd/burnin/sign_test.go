package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/baldwinSPC/glimmer-burnin/internal/sink"
	"github.com/baldwinSPC/glimmer-burnin/pkg/attest"
	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/localrun"
)

// filedRun is what 'burnin run --results-dir D --sign-key K' leaves behind.
func filedRun(t *testing.T, keyPath string) string {
	t.Helper()
	signer, err := attest.LoadSigner(keyPath)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	fileResults(dir, sampleReport(), nil, localrun.Plan{Tests: []localrun.PlannedTest{{Name: "compute-smoke", Required: true}}}, signer)
	return dir
}

func TestRunSignsItsResultsAndVerifyKeyChecksThem(t *testing.T) {
	keyPath, pubPath, _ := testKeys(t)
	dir := filedRun(t, keyPath)

	if _, err := os.Stat(filepath.Join(dir, attestFile)); err != nil {
		t.Fatalf("run --sign-key wrote no attestation: %v", err)
	}
	if err := runVerify([]string{"--key", pubPath, dir}); err != nil {
		t.Fatalf("verify --key on a freshly signed run: %v", err)
	}
	// The signed verdict is the one the run wrote.
	st, err := statementFor(dir)
	if err != nil {
		t.Fatal(err)
	}
	if st.Predicate.Verdict == nil {
		t.Fatal("the run's terminal envelope is not in the signed predicate")
	}

	// Another key does not vouch for it.
	_, otherPub, _ := testKeys(t)
	if err := runVerify([]string{"--key", otherPub, dir}); exitCodeOf(err) != exitFail {
		t.Errorf("verify with the wrong key: err = %v, want exit %d", err, exitFail)
	}
}

// The case the issue exists for: a results file is edited AND SHA256SUMS is
// rewritten to match. Integrity alone passes it; origin does not.
func TestVerifyKeyCatchesAResealedTamperedRun(t *testing.T) {
	keyPath, pubPath, _ := testKeys(t)
	dir := filedRun(t, keyPath)

	env := filepath.Join(dir, filepath.FromSlash(terminalEnvelopeRel))
	b, err := os.ReadFile(env)
	if err != nil {
		t.Fatal(err)
	}
	forged := strings.Replace(string(b), `"phase": "Failed"`, `"phase": "Passed"`, 1)
	if forged == string(b) {
		t.Fatalf("fixture has no Failed phase to forge:\n%s", b)
	}
	if err := os.WriteFile(env, []byte(forged), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := sealDir(dir); err != nil {
		t.Fatal(err)
	}

	if err := runVerify([]string{dir}); err != nil {
		t.Fatalf("plain verify should pass a resealed directory (that is the gap): %v", err)
	}
	if err := runVerify([]string{"--key", pubPath, dir}); exitCodeOf(err) != exitFail {
		t.Fatalf("verify --key passed a forged, resealed verdict: %v", err)
	}
}

func TestVerifyKeyCatchesAnEditedFile(t *testing.T) {
	keyPath, pubPath, _ := testKeys(t)
	dir := filedRun(t, keyPath)
	if err := os.WriteFile(filepath.Join(dir, "run.json"), []byte(`{}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := runVerify([]string{"--key", pubPath, dir}); exitCodeOf(err) != exitFail {
		t.Fatalf("verify --key passed an edited file: %v", err)
	}
}

func TestVerifyKeyFailsAnUnsignedDirectory(t *testing.T) {
	_, pubPath, _ := testKeys(t)
	dir := t.TempDir()
	fileResults(dir, sampleReport(), nil, localrun.Plan{Tests: []localrun.PlannedTest{{Name: "compute-smoke", Required: true}}}, nil)
	if _, err := os.Stat(filepath.Join(dir, attestFile)); err == nil {
		t.Fatal("a run without --sign-key wrote an attestation")
	}
	err := runVerify([]string{"--key", pubPath, dir})
	if exitCodeOf(err) != exitFail || !strings.Contains(err.Error(), "not signed") {
		t.Fatalf("unsigned directory: err = %v, want exit %d 'not signed'", err, exitFail)
	}
	if err := runVerify([]string{dir}); err != nil {
		t.Errorf("plain verify of the same intact directory: %v", err)
	}
	if err := runVerify([]string{"--attestation", "x", dir}); exitCodeOf(err) != exitError {
		t.Errorf("--attestation without --key: err = %v", err)
	}
}

// A bad --sign-key is reported before the suite is even read, never after a
// soak has produced results nobody can sign.
func TestRunChecksTheSigningKeyBeforeRunning(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing.pem")
	err := runRun([]string{"-f", "no-such-suite.yaml", "--results-dir", t.TempDir(), "--sign-key", missing})
	if exitCodeOf(err) != exitError || !strings.Contains(err.Error(), "missing.pem") {
		t.Errorf("missing key: err = %v", err)
	}
	keyPath, _, _ := testKeys(t)
	err = runRun([]string{"-f", "no-such-suite.yaml", "--sign-key", keyPath})
	if exitCodeOf(err) != exitError || !strings.Contains(err.Error(), "neither was given") {
		t.Errorf("--sign-key with nothing to sign: err = %v", err)
	}
}

// writeECDSAKeys writes a P-256 key pair as a KMS export or 'openssl genpkey
// -algorithm EC -pkeyopt ec_paramgen_curve:P-256' would.
func writeECDSAKeys(t *testing.T) (keyPath, pubPath string) {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	p8, _ := x509.MarshalPKCS8PrivateKey(k)
	pk, _ := x509.MarshalPKIXPublicKey(&k.PublicKey)
	d := t.TempDir()
	keyPath, pubPath = filepath.Join(d, "ec.key"), filepath.Join(d, "ec.pub")
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: p8}), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pubPath, pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pk}), 0o644); err != nil {
		t.Fatal(err)
	}
	return keyPath, pubPath
}

func TestAnECDSAKeySignsAndVerifiesResults(t *testing.T) {
	keyPath, pubPath := writeECDSAKeys(t)
	dir := filedRun(t, keyPath)
	if err := runVerify([]string{"--key", pubPath, dir}); err != nil {
		t.Fatalf("ECDSA-signed run: %v", err)
	}
	if err := runAttest([]string{"verify", "--key", pubPath, dir}); err != nil {
		t.Fatalf("attest verify, ECDSA: %v", err)
	}
	_, edPub, _ := testKeys(t)
	if err := runVerify([]string{"--key", edPub, dir}); exitCodeOf(err) != exitFail {
		t.Errorf("an Ed25519 key verified an ECDSA signature: %v", err)
	}
}

// A receiver of a signed webhook delivery verifies it with the CLI: the body
// saved as a file, the decoded header as FILE.dsse.json.
func TestASignedWebhookDeliveryVerifiesWithTheCLI(t *testing.T) {
	keyPath, pubPath, _ := testKeys(t)
	signer, err := attest.LoadSigner(keyPath)
	if err != nil {
		t.Fatal(err)
	}
	var body []byte
	var header string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ = io.ReadAll(r.Body)
		header = r.Header.Get(sink.AttestationHeader)
	}))
	defer srv.Close()

	wh := sink.NewWebhook(srv.URL, "", false, time.Second)
	wh.Signer = signer
	env := contract.Envelope{
		Version:    contract.Version,
		DeliveryID: contract.NewDeliveryID("uid-9", contract.ReasonPhaseChanged, "Failed"),
		Reason:     contract.ReasonPhaseChanged,
		SentAt:     time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC),
		Run:        contract.RunRef{Namespace: "burnin", Name: "r", UID: "uid-9"},
		Phase:      "Failed",
	}
	if err := wh.Deliver(context.Background(), &env); err != nil {
		t.Fatal(err)
	}

	d := t.TempDir()
	bodyPath := filepath.Join(d, "delivery.json")
	att, err := base64.StdEncoding.DecodeString(header)
	if err != nil {
		t.Fatalf("header: %v", err)
	}
	if err := os.WriteFile(bodyPath, body, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bodyPath+".dsse.json", att, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := runAttest([]string{"verify", "--key", pubPath, bodyPath}); err != nil {
		t.Fatalf("receiver could not verify a signed delivery: %v", err)
	}

	// The envelope modified after delivery: the verdict flipped.
	if err := os.WriteFile(bodyPath, []byte(strings.Replace(string(body), `"Failed"`, `"Passed"`, 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := runAttest([]string{"verify", "--key", pubPath, bodyPath}); exitCodeOf(err) != exitFail {
		t.Fatalf("a modified envelope verified: %v", err)
	}
}

package sink

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/baldwinSPC/glimmer-burnin/pkg/attest"
)

// received is what a webhook receiver saw.
type received struct {
	body   []byte
	header string
	n      int
}

func signingReceiver(t *testing.T, status int) (*httptest.Server, *received) {
	t.Helper()
	got := &received{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got.n++
		got.body, _ = io.ReadAll(r.Body)
		got.header = r.Header.Get(AttestationHeader)
		w.WriteHeader(status)
	}))
	t.Cleanup(srv.Close)
	return srv, got
}

// verifyReceived is what a receiver does with the header: verify the signature,
// then compare the signed digest with the body it actually got.
func verifyReceived(t *testing.T, got *received, v attest.Verifier) (attest.Statement, error) {
	t.Helper()
	raw, err := base64.StdEncoding.DecodeString(got.header)
	if err != nil {
		t.Fatalf("header is not base64: %v", err)
	}
	var env attest.Envelope
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatalf("header is not a DSSE envelope: %v", err)
	}
	st, err := attest.VerifyWith(env, v)
	if err != nil {
		return st, err
	}
	if st.Digest() != attest.SHA256(got.body) {
		return st, errors.New("body does not match the signed digest")
	}
	return st, nil
}

func ed25519Pair(t *testing.T) (attest.Signer, attest.Verifier) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	s, err := attest.NewSigner(priv)
	if err != nil {
		t.Fatal(err)
	}
	v, err := attest.NewVerifier(pub)
	if err != nil {
		t.Fatal(err)
	}
	return s, v
}

func TestWebhookSignsTheExactBodyItSends(t *testing.T) {
	signer, verifier := ed25519Pair(t)
	srv, got := signingReceiver(t, http.StatusOK)

	wh := NewWebhook(srv.URL, "", false, time.Second)
	wh.Signer = signer
	if err := wh.Deliver(context.Background(), testEnvelope()); err != nil {
		t.Fatalf("Deliver: %v", err)
	}
	if got.header == "" {
		t.Fatal("no attestation header")
	}
	st, err := verifyReceived(t, got, verifier)
	if err != nil {
		t.Fatalf("receiver could not verify: %v", err)
	}
	if st.Predicate.Kind != attest.KindEnvelope || st.Predicate.Verdict == nil ||
		st.Predicate.Verdict.Phase != "Passed" || st.Predicate.Verdict.Run.UID != "uid-1" {
		t.Errorf("predicate = %+v", st.Predicate)
	}

	// Tampering: a body changed in flight no longer matches what was signed.
	got.body = []byte(strings.Replace(string(got.body), `"Passed"`, `"Failed"`, 1))
	if _, err := verifyReceived(t, got, verifier); err == nil {
		t.Error("a modified body still verified")
	}
	// And another key does not vouch for it at all.
	_, other := ed25519Pair(t)
	got.body, _ = json.Marshal(testEnvelope())
	if _, err := verifyReceived(t, got, other); err == nil || !strings.Contains(err.Error(), "no signature verifies") {
		t.Errorf("verified with the wrong key: %v", err)
	}
}

func TestWebhookWithoutSignerSendsNoHeader(t *testing.T) {
	SetEnvelopeSigner(nil)
	srv, got := signingReceiver(t, http.StatusOK)
	if err := NewWebhook(srv.URL, "", false, time.Second).Deliver(context.Background(), testEnvelope()); err != nil {
		t.Fatal(err)
	}
	if got.header != "" {
		t.Error("an unsigned webhook sent an attestation header")
	}
}

// The operator installs its key once; NewWebhook, which Build calls for every
// Webhook sink, picks it up without the sink having any say.
func TestLoadEnvelopeSignerAppliesToNewWebhooks(t *testing.T) {
	privPEM, pubPEM, err := attest.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "key.pem")
	if err := os.WriteFile(path, privPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	id, err := LoadEnvelopeSigner(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { SetEnvelopeSigner(nil) })
	v, err := attest.ParseVerifier(pubPEM)
	if err != nil {
		t.Fatal(err)
	}
	if id != v.KeyID() {
		t.Errorf("key id %s, want %s", id, v.KeyID())
	}

	srv, got := signingReceiver(t, http.StatusOK)
	if err := NewWebhook(srv.URL, "", false, time.Second).Deliver(context.Background(), testEnvelope()); err != nil {
		t.Fatal(err)
	}
	if _, err := verifyReceived(t, got, v); err != nil {
		t.Fatalf("verify: %v", err)
	}

	if _, err := LoadEnvelopeSigner(filepath.Join(t.TempDir(), "missing.pem")); err == nil {
		t.Error("a missing key file loaded")
	}
}

// A key behind a KMS is reached through crypto.Signer. This stands in for one:
// it signs only through the interface and can be made to fail.
type remoteSigner struct {
	k    *ecdsa.PrivateKey
	down bool
}

func (r *remoteSigner) Public() crypto.PublicKey { return &r.k.PublicKey }
func (r *remoteSigner) Sign(rnd io.Reader, digest []byte, o crypto.SignerOpts) ([]byte, error) {
	if r.down {
		return nil, errors.New("kms unavailable")
	}
	return r.k.Sign(rnd, digest, o)
}

func TestWebhookSignsThroughAKMSStyleSignerAndNeverSendsUnsigned(t *testing.T) {
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	remote := &remoteSigner{k: k}
	signer, err := attest.NewSigner(remote)
	if err != nil {
		t.Fatal(err)
	}
	verifier, err := attest.NewVerifier(&k.PublicKey)
	if err != nil {
		t.Fatal(err)
	}

	srv, got := signingReceiver(t, http.StatusOK)
	wh := NewWebhook(srv.URL, "", false, time.Second)
	wh.Signer = signer
	if err := wh.Deliver(context.Background(), testEnvelope()); err != nil {
		t.Fatal(err)
	}
	if _, err := verifyReceived(t, got, verifier); err != nil {
		t.Fatalf("verify ECDSA attestation: %v", err)
	}

	// The KMS is down: the delivery fails, retryably, and nothing is sent.
	remote.down = true
	got.n = 0
	err = wh.Deliver(context.Background(), testEnvelope())
	if err == nil || IsPermanent(err) {
		t.Fatalf("err = %v, want a retryable signing failure", err)
	}
	if got.n != 0 {
		t.Error("the envelope was sent unsigned")
	}
}

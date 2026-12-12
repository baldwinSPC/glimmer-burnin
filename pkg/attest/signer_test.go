package attest

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"strings"
	"testing"
	"time"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
)

func envelopeBody(t *testing.T) []byte {
	t.Helper()
	b, err := json.Marshal(contract.Envelope{
		Version:    contract.Version,
		DeliveryID: contract.NewDeliveryID("uid-1", contract.ReasonPhaseChanged, "Failed"),
		Reason:     contract.ReasonPhaseChanged,
		SentAt:     time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC),
		Run:        contract.RunRef{Namespace: "ns", Name: "r", UID: "uid-1"},
		Phase:      "Failed",
	})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// opaqueSigner hides the concrete key type the way a KMS handle does: the
// package sees only crypto.Signer.
type opaqueSigner struct{ crypto.Signer }

func TestSignersRoundTripForEachSupportedKeyType(t *testing.T) {
	edPub, edPriv, _ := ed25519.GenerateKey(rand.Reader)
	ec, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	for _, tc := range []struct {
		name string
		k    crypto.Signer
		pub  crypto.PublicKey
	}{
		{"ed25519", edPriv, edPub},
		{"ecdsa-p256", ec, &ec.PublicKey},
		{"opaque ecdsa (KMS-style)", opaqueSigner{ec}, &ec.PublicKey},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, err := NewSigner(tc.k)
			if err != nil {
				t.Fatal(err)
			}
			v, err := NewVerifier(tc.pub)
			if err != nil {
				t.Fatal(err)
			}
			if s.KeyID() != v.KeyID() {
				t.Errorf("signer and verifier key IDs differ: %s / %s", s.KeyID(), v.KeyID())
			}
			st, err := EnvelopeStatement("e.json", envelopeBody(t))
			if err != nil {
				t.Fatal(err)
			}
			env, err := SignWith(st, s)
			if err != nil {
				t.Fatal(err)
			}
			got, err := VerifyWith(env, v)
			if err != nil {
				t.Fatalf("verify: %v", err)
			}
			if got.Digest() != SHA256(envelopeBody(t)) || got.Predicate.Verdict.Phase != "Failed" {
				t.Errorf("statement = %+v", got)
			}

			// Tampered payload: re-encode with the verdict flipped, keep the sig.
			p, _ := base64.StdEncoding.DecodeString(env.Payload)
			env.Payload = base64.StdEncoding.EncodeToString([]byte(strings.Replace(string(p), `"Failed"`, `"Passed"`, 1)))
			if _, err := VerifyWith(env, v); err == nil || !strings.Contains(err.Error(), "no signature verifies") {
				t.Errorf("tampered payload: err = %v", err)
			}
		})
	}
}

func TestUnsupportedKeysAreRefused(t *testing.T) {
	p384, _ := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	rk, _ := rsa.GenerateKey(rand.Reader, 2048)
	for name, k := range map[string]crypto.Signer{"p384": p384, "rsa": rk} {
		if _, err := NewSigner(k); err == nil {
			t.Errorf("%s: NewSigner accepted it", name)
		}
		if _, err := NewVerifier(k.Public()); err == nil {
			t.Errorf("%s: NewVerifier accepted it", name)
		}
	}
	if _, err := NewSigner(nil); err == nil {
		t.Error("nil signer accepted")
	}
	if _, err := SignWith(Statement{}, nil); err == nil {
		t.Error("SignWith(nil) signed")
	}
	if _, err := VerifyWith(Envelope{}, nil); err == nil {
		t.Error("VerifyWith(nil) verified")
	}
}

func TestParseSignerAndVerifierReadPEM(t *testing.T) {
	ec, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	p8, _ := x509.MarshalPKCS8PrivateKey(ec)
	pk, _ := x509.MarshalPKIXPublicKey(&ec.PublicKey)
	s, err := ParseSigner(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: p8}))
	if err != nil {
		t.Fatal(err)
	}
	v, err := ParseVerifier(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pk}))
	if err != nil {
		t.Fatal(err)
	}
	if s.KeyID() != v.KeyID() {
		t.Error("PEM-loaded ECDSA key IDs differ")
	}
	priv, pub, _ := GenerateKey()
	if _, err := ParseSigner(pub); err == nil {
		t.Error("a public key parsed as a signer")
	}
	if _, err := ParseVerifier(priv); err == nil {
		t.Error("a private key parsed as a verifier")
	}
}

// Cross-algorithm: an ECDSA signature does not verify under an Ed25519 key
// and vice versa, even with a matching keyid hint.
func TestSignaturesDoNotCrossKeyTypes(t *testing.T) {
	_, edPriv, _ := ed25519.GenerateKey(rand.Reader)
	ec, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	es, _ := NewSigner(edPriv)
	cs, _ := NewSigner(ec)
	ev, _ := NewVerifier(edPriv.Public())
	cv, _ := NewVerifier(&ec.PublicKey)
	st, _ := EnvelopeStatement("e.json", envelopeBody(t))
	a, _ := SignWith(st, es)
	b, _ := SignWith(st, cs)
	if _, err := VerifyWith(a, cv); err == nil {
		t.Error("Ed25519 signature verified under ECDSA")
	}
	b.Signatures[0].KeyID = ev.KeyID()
	if _, err := VerifyWith(b, ev); err == nil {
		t.Error("ECDSA signature verified under Ed25519")
	}
}

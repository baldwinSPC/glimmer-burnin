package attest

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"strings"
	"testing"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
)

// The DSSE specification's own PAE example.
func TestPAEMatchesTheDSSESpecVector(t *testing.T) {
	got := string(PAE("http://example.com/HelloWorld", []byte("hello world")))
	want := "DSSEv1 29 http://example.com/HelloWorld 11 hello world"
	if got != want {
		t.Fatalf("PAE = %q, want %q", got, want)
	}
	// Lengths are BYTES, not runes: a multi-byte payload type must not be
	// counted as characters.
	if got := string(PAE("é", []byte("x"))); got != "DSSEv1 2 é 1 x" {
		t.Fatalf("PAE counted runes, not bytes: %q", got)
	}
}

// vectorKey is RFC 8032 section 7.1 TEST 1's secret key, so the vector below
// is reproducible by any Ed25519 implementation.
func vectorKey(t *testing.T) ed25519.PrivateKey {
	t.Helper()
	seed, err := hex.DecodeString("9d61b19deffd5a60ba844af492ec2cc44449c5697b326919703bac031cae7f60")
	if err != nil {
		t.Fatal(err)
	}
	k := ed25519.NewKeyFromSeed(seed)
	if got := hex.EncodeToString(k.Public().(ed25519.PublicKey)); got != "d75a980182b10ab7d54bfed3c964073a0ee172f3daa62325af021a68f707511a" {
		t.Fatalf("RFC 8032 TEST 1 public key = %s", got)
	}
	return k
}

func vectorStatement() Statement {
	return NewStatement("SHA256SUMS", []byte("abc"), Predicate{
		Kind: KindResultsDirectory,
		Verdict: &Verdict{
			Run:    contract.RunRef{Namespace: "local", Name: "node-a", UID: "00000000-0000-4000-8000-000000000001"},
			Reason: contract.ReasonPhaseChanged,
			Phase:  "Passed",
			Nodes:  []string{"node-a"},
		},
	})
}

// A fixed key and a fixed statement give fixed bytes: Ed25519 is deterministic
// and the payload is Go's canonical struct-order JSON. A change to either the
// wire shape or the signing input shows up here as a changed vector, which is
// a format break for every verifier already deployed.
func TestTheSigningVectorIsStable(t *testing.T) {
	const wantPayload = `{"_type":"https://in-toto.io/Statement/v1","subject":[{"name":"SHA256SUMS","digest":{"sha256":"ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"}}],"predicateType":"https://github.com/baldwinSPC/glimmer-burnin/attestation/burnin/v1","predicate":{"kind":"results-directory","verdict":{"run":{"namespace":"local","name":"node-a","uid":"00000000-0000-4000-8000-000000000001"},"reason":"RunPhaseChanged","phase":"Passed","baseline":false,"nodes":["node-a"]}}}`
	env, err := Sign(vectorStatement(), vectorKey(t))
	if err != nil {
		t.Fatal(err)
	}
	payload, _ := base64.StdEncoding.DecodeString(env.Payload)
	if string(payload) != wantPayload {
		t.Errorf("payload changed:\n got %s\nwant %s", payload, wantPayload)
	}
	if env.Signatures[0].KeyID != vectorKeyID {
		t.Errorf("keyid = %s, want %s", env.Signatures[0].KeyID, vectorKeyID)
	}
	if env.Signatures[0].Sig != vectorSig {
		t.Errorf("sig = %s, want %s", env.Signatures[0].Sig, vectorSig)
	}
	// And the vector verifies with nothing but the standard library and the
	// public key, the way an independent verifier would check it.
	sig, _ := base64.StdEncoding.DecodeString(vectorSig)
	if !ed25519.Verify(vectorKey(t).Public().(ed25519.PublicKey), PAE(PayloadType, []byte(wantPayload)), sig) {
		t.Error("the recorded vector does not verify over PAE")
	}
}

const (
	// sha256 of the PKIX DER of RFC 8032 TEST 1's public key
	// (302a300506032b6570032100 || d75a98…511a).
	vectorKeyID = "06e3fd8fda29bb60ab59557de61edb0aecdb231134be30e75b455f8e1b792fa9"
	vectorSig   = "kF7kJi1jYiKzYkxY+8cYDdBSZO+SlZxohzVPtpFTxkv+PxI+af2cxKw7FtoNYmOBUyy/i/Hv1Mw/HxbE4oWpBw=="
)

func signed(t *testing.T) (Envelope, ed25519.PublicKey) {
	t.Helper()
	k := vectorKey(t)
	env, err := Sign(vectorStatement(), k)
	if err != nil {
		t.Fatal(err)
	}
	return env, k.Public().(ed25519.PublicKey)
}

func TestARoundTripVerifies(t *testing.T) {
	env, pub := signed(t)
	b, _ := json.Marshal(env)
	var back Envelope
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatal(err)
	}
	st, err := Verify(back, pub)
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if st.Predicate.Verdict == nil || st.Predicate.Verdict.Phase != "Passed" || st.Digest() != SHA256([]byte("abc")) {
		t.Errorf("statement did not round-trip: %+v", st)
	}
}

// Every way of altering a signed envelope must fail, and none may fall through
// to parsing an unauthenticated payload.
func TestTamperingFails(t *testing.T) {
	_, otherPriv, _ := ed25519.GenerateKey(rand.Reader)
	reencode := func(e *Envelope, edit func(string) string) {
		p, _ := base64.StdEncoding.DecodeString(e.Payload)
		e.Payload = base64.StdEncoding.EncodeToString([]byte(edit(string(p))))
	}
	resign := func(t *testing.T, payload string) Envelope {
		k := vectorKey(t)
		return Envelope{
			PayloadType: PayloadType,
			Payload:     base64.StdEncoding.EncodeToString([]byte(payload)),
			Signatures:  []Signature{{Sig: base64.StdEncoding.EncodeToString(ed25519.Sign(k, PAE(PayloadType, []byte(payload))))}},
		}
	}
	for _, tc := range []struct {
		name   string
		mutate func(t *testing.T, e *Envelope)
		want   string
	}{
		{"verdict flipped in the payload", func(t *testing.T, e *Envelope) {
			reencode(e, func(s string) string { return strings.Replace(s, `"Passed"`, `"Failed"`, 1) })
		}, "no signature verifies"},
		{"one signature byte flipped", func(t *testing.T, e *Envelope) {
			s, _ := base64.StdEncoding.DecodeString(e.Signatures[0].Sig)
			s[0] ^= 1
			e.Signatures[0].Sig = base64.StdEncoding.EncodeToString(s)
		}, "no signature verifies"},
		{"payload type changed", func(t *testing.T, e *Envelope) {
			e.PayloadType = "application/json"
		}, "payload type"},
		{"signatures removed", func(t *testing.T, e *Envelope) {
			e.Signatures = nil
		}, "no signature"},
		{"signed by another key", func(t *testing.T, e *Envelope) {
			s, _ := Sign(vectorStatement(), otherPriv)
			*e = s
		}, "no signature verifies"},
		{"keyid claims the trusted key", func(t *testing.T, e *Envelope) {
			s, _ := Sign(vectorStatement(), otherPriv)
			s.Signatures[0].KeyID = e.Signatures[0].KeyID
			*e = s
		}, "no signature verifies"},
		{"signature truncated", func(t *testing.T, e *Envelope) {
			e.Signatures[0].Sig = e.Signatures[0].Sig[:20]
		}, "no signature verifies"},
		{"another statement version, validly signed", func(t *testing.T, e *Envelope) {
			p, _ := base64.StdEncoding.DecodeString(e.Payload)
			*e = resign(t, strings.Replace(string(p), StatementType, "https://in-toto.io/Statement/v0.1", 1))
		}, "statement type"},
		{"another predicate type, validly signed", func(t *testing.T, e *Envelope) {
			p, _ := base64.StdEncoding.DecodeString(e.Payload)
			*e = resign(t, strings.Replace(string(p), "/burnin/v1", "/burnin/v2", 1))
		}, "predicate type"},
		{"no sha256 subject, validly signed", func(t *testing.T, e *Envelope) {
			p, _ := base64.StdEncoding.DecodeString(e.Payload)
			*e = resign(t, strings.Replace(string(p), `"sha256"`, `"sha1"`, 1))
		}, "sha256"},
		{"unknown kind, validly signed", func(t *testing.T, e *Envelope) {
			p, _ := base64.StdEncoding.DecodeString(e.Payload)
			*e = resign(t, strings.Replace(string(p), KindResultsDirectory, "anything", 1))
		}, "kind"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env, pub := signed(t)
			tc.mutate(t, &env)
			_, err := Verify(env, pub)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Verify = %v, want an error containing %q", err, tc.want)
			}
		})
	}
}

// A second signature from an untrusted key does not stop the trusted one from
// verifying, and an untrusted one alone never does.
func TestOneGoodSignatureAmongSeveralVerifies(t *testing.T) {
	env, pub := signed(t)
	_, other, _ := ed25519.GenerateKey(rand.Reader)
	bad, _ := Sign(vectorStatement(), other)
	env.Signatures = append(bad.Signatures, env.Signatures...)
	if _, err := Verify(env, pub); err != nil {
		t.Fatalf("Verify: %v", err)
	}
}

func TestURLSafeBase64IsAccepted(t *testing.T) {
	env, pub := signed(t)
	p, _ := base64.StdEncoding.DecodeString(env.Payload)
	s, _ := base64.StdEncoding.DecodeString(env.Signatures[0].Sig)
	env.Payload = base64.RawURLEncoding.EncodeToString(p)
	env.Signatures[0].Sig = base64.RawURLEncoding.EncodeToString(s)
	if _, err := Verify(env, pub); err != nil {
		t.Fatalf("Verify: %v", err)
	}
}

func TestKeysRoundTripThroughPEM(t *testing.T) {
	privPEM, pubPEM, err := GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	priv, err := ParsePrivateKey(privPEM)
	if err != nil {
		t.Fatal(err)
	}
	pub, err := ParsePublicKey(pubPEM)
	if err != nil {
		t.Fatal(err)
	}
	env, err := Sign(vectorStatement(), priv)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Verify(env, pub); err != nil {
		t.Fatalf("a generated pair does not verify: %v", err)
	}
	if _, err := ParsePrivateKey(pubPEM); err == nil {
		t.Error("a public key parsed as a private one")
	}
	if _, err := ParsePublicKey(privPEM); err == nil {
		t.Error("a private key parsed as a public one")
	}
}

// Only Ed25519. An ECDSA key in the same PEM wrapping is refused, not used.
func TestOtherKeyTypesAreRefused(t *testing.T) {
	ec, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	p8, _ := x509.MarshalPKCS8PrivateKey(ec)
	if _, err := ParsePrivateKey(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: p8})); err == nil || !strings.Contains(err.Error(), "not Ed25519") {
		t.Errorf("ECDSA private key: err = %v", err)
	}
	pk, _ := x509.MarshalPKIXPublicKey(&ec.PublicKey)
	if _, err := ParsePublicKey(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pk})); err == nil || !strings.Contains(err.Error(), "not Ed25519") {
		t.Errorf("ECDSA public key: err = %v", err)
	}
}

func TestVerdictOfCollectsNodesOnce(t *testing.T) {
	v := VerdictOf(&contract.Envelope{
		Results:  []contract.TestResult{{Nodes: []string{"b", "a"}}, {Nodes: []string{"a"}}},
		Progress: &contract.Progress{Nodes: []string{"c", "b"}},
	})
	if got := strings.Join(v.Nodes, ","); got != "a,b,c" {
		t.Errorf("nodes = %s, want a,b,c", got)
	}
}

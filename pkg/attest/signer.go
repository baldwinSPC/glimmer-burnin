package attest

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
)

// Signer produces one DSSE signature over the PAE bytes it is given.
//
// It is the seam between this package and wherever a private key lives. A key
// in a PEM file is one implementation (ParseSigner, LoadSigner); a key held in
// a KMS or HSM is another, and needs no change here: anything that exposes the
// standard library's crypto.Signer — which is what KMS client libraries
// conventionally offer — becomes a Signer through NewSigner, and the key never
// leaves the KMS.
type Signer interface {
	// KeyID is the hint written beside the signature: the hex SHA-256 of the
	// public key's PKIX DER, so a verifier can compute it independently.
	KeyID() string
	// Sign signs pae (see PAE) and returns the raw signature bytes.
	Sign(pae []byte) ([]byte, error)
}

// Verifier checks one DSSE signature over PAE bytes.
type Verifier interface {
	KeyID() string
	Verify(pae, sig []byte) bool
}

// Supported key types. Both are what KMS products commonly sign with; RSA is
// left out on purpose, as one more algorithm to get wrong for no reader who
// needs it.
//
//   - Ed25519: the signature is over PAE directly.
//   - ECDSA P-256: the signature is ASN.1 DER over SHA-256(PAE), the
//     convention DSSE implementations (and cosign) use for ECDSA.

type cryptoSigner struct {
	k     crypto.Signer
	keyID string
	ecdsa bool
}

// NewSigner adapts any crypto.Signer whose public key is Ed25519 or ECDSA
// P-256: a key in memory, or a handle on one held in a KMS.
func NewSigner(k crypto.Signer) (Signer, error) {
	if k == nil {
		return nil, errors.New("attest: nil signer")
	}
	id, isECDSA, err := keyInfo(k.Public())
	if err != nil {
		return nil, err
	}
	return &cryptoSigner{k: k, keyID: id, ecdsa: isECDSA}, nil
}

func (s *cryptoSigner) KeyID() string { return s.keyID }

func (s *cryptoSigner) Sign(pae []byte) ([]byte, error) {
	if s.ecdsa {
		d := sha256.Sum256(pae)
		return s.k.Sign(rand.Reader, d[:], crypto.SHA256)
	}
	// Ed25519 signs the message itself; crypto.Hash(0) says so.
	return s.k.Sign(rand.Reader, pae, crypto.Hash(0))
}

type pubVerifier struct {
	pub   crypto.PublicKey
	keyID string
}

// NewVerifier wraps an Ed25519 or ECDSA P-256 public key.
func NewVerifier(pub crypto.PublicKey) (Verifier, error) {
	id, _, err := keyInfo(pub)
	if err != nil {
		return nil, err
	}
	return &pubVerifier{pub: pub, keyID: id}, nil
}

func (v *pubVerifier) KeyID() string { return v.keyID }

func (v *pubVerifier) Verify(pae, sig []byte) bool {
	switch k := v.pub.(type) {
	case ed25519.PublicKey:
		return len(sig) == ed25519.SignatureSize && ed25519.Verify(k, pae, sig)
	case *ecdsa.PublicKey:
		d := sha256.Sum256(pae)
		return ecdsa.VerifyASN1(k, d[:], sig)
	}
	return false
}

// keyInfo accepts exactly the supported key types and returns the key ID.
func keyInfo(pub crypto.PublicKey) (keyID string, isECDSA bool, err error) {
	switch k := pub.(type) {
	case ed25519.PublicKey:
		if len(k) != ed25519.PublicKeySize {
			return "", false, errors.New("attest: not an Ed25519 public key")
		}
	case *ecdsa.PublicKey:
		if k == nil || k.Curve != elliptic.P256() {
			return "", false, errors.New("attest: ECDSA keys must be on P-256")
		}
		isECDSA = true
	default:
		return "", false, fmt.Errorf("attest: key type %T is not supported (Ed25519 or ECDSA P-256)", pub)
	}
	der, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		return "", false, err
	}
	return SHA256(der), isECDSA, nil
}

// ParseSigner reads a PKCS#8 "PRIVATE KEY" PEM block holding an Ed25519 or
// ECDSA P-256 key, as `openssl genpkey` writes either.
func ParseSigner(b []byte) (Signer, error) {
	blk, _ := pem.Decode(b)
	if blk == nil || blk.Type != "PRIVATE KEY" {
		return nil, errors.New("no PKCS#8 \"PRIVATE KEY\" PEM block")
	}
	k, err := x509.ParsePKCS8PrivateKey(blk.Bytes)
	if err != nil {
		return nil, err
	}
	cs, ok := k.(crypto.Signer)
	if !ok {
		return nil, fmt.Errorf("key is %T, which cannot sign", k)
	}
	return NewSigner(cs)
}

// LoadSigner reads ParseSigner's format from a file — for a key mounted from a
// Kubernetes Secret or kept on a bare-metal host.
func LoadSigner(path string) (Signer, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	s, err := ParseSigner(b)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return s, nil
}

// ParseVerifier reads a PKIX "PUBLIC KEY" PEM block holding an Ed25519 or
// ECDSA P-256 key — including one exported from a KMS.
func ParseVerifier(b []byte) (Verifier, error) {
	blk, _ := pem.Decode(b)
	if blk == nil || blk.Type != "PUBLIC KEY" {
		return nil, errors.New("no PKIX \"PUBLIC KEY\" PEM block")
	}
	k, err := x509.ParsePKIXPublicKey(blk.Bytes)
	if err != nil {
		return nil, err
	}
	return NewVerifier(k)
}

// SignWith wraps st in a DSSE envelope signed by s.
func SignWith(st Statement, s Signer) (Envelope, error) {
	if s == nil {
		return Envelope{}, errors.New("attest: nil signer")
	}
	payload, err := json.Marshal(st)
	if err != nil {
		return Envelope{}, err
	}
	sig, err := s.Sign(PAE(PayloadType, payload))
	if err != nil {
		return Envelope{}, fmt.Errorf("attest: sign with key %s: %w", s.KeyID(), err)
	}
	return Envelope{
		PayloadType: PayloadType,
		Payload:     base64.StdEncoding.EncodeToString(payload),
		Signatures:  []Signature{{KeyID: s.KeyID(), Sig: base64.StdEncoding.EncodeToString(sig)}},
	}, nil
}

// EnvelopeStatement is the statement over one delivery envelope's exact bytes.
// name is the subject's name; it is signed but not compared by a verifier.
func EnvelopeStatement(name string, body []byte) (Statement, error) {
	env, err := ParseEnvelope(body)
	if err != nil {
		return Statement{}, err
	}
	return NewStatement(name, body, Predicate{Kind: KindEnvelope, Verdict: VerdictOf(env)}), nil
}

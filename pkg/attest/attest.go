// Package attest signs and verifies burn-in results as DSSE envelopes carrying
// an in-toto Statement (#703).
//
// A sealed results directory (SHA256SUMS) proves the evidence is intact, not who
// produced it: anyone able to edit a file can rewrite the sums. An attestation
// closes that gap. It names WHAT was signed by digest — the SHA256SUMS of a
// results directory, or the bytes of a delivered envelope — and states, in a
// versioned predicate, what the signer is vouching for about it.
//
// The formats are the public ones, so a verifier need not be this project:
//
//   - DSSE (https://github.com/secure-systems-lab/dsse): the signature is over
//     the Pre-Authentication Encoding of payloadType and payload, never over
//     JSON that a re-serialiser could reorder.
//   - in-toto Statement v1 (https://github.com/in-toto/attestation): subject
//     digests plus a typed predicate.
//
// Keys are Ed25519 or ECDSA P-256, in PEM files (PKCS#8 private, PKIX public)
// or behind the Signer interface (a KMS), and everything here is the Go
// standard library: a verifier that links a signing framework to read a
// verdict is a tax this project does not levy on its consumers.
//
// Keyless (Sigstore/Fulcio) signing is not here. The Go client that builds on
// this toolchain (sigstore-go) brings MPL-2.0 modules into the graph, which
// hack/licenses-allowed.txt forbids, and a standard-library client would have
// to verify Fulcio chains against a TUF-distributed root and Rekor inclusion
// proofs before a ten-minute certificate proves anything. It would be one
// more way to produce the same envelope; a KMS key through Signer is the
// supported way to keep the private key off the operator's disk.
//
// The package has no Kubernetes dependency.
package attest

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"sort"
	"strconv"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
)

const (
	// PayloadType is the DSSE payload type of an in-toto Statement.
	PayloadType = "application/vnd.in-toto+json"
	// StatementType is the in-toto Statement version this package writes and
	// the only one it accepts.
	StatementType = "https://in-toto.io/Statement/v1"
	// PredicateType names the burn-in predicate AND its version. A change to
	// the predicate's meaning is a new type (…/v2), never a reinterpretation
	// of v1: a verifier that recognises only v1 must reject v2 rather than
	// read it as v1.
	PredicateType = "https://github.com/baldwinSPC/glimmer-burnin/attestation/burnin/v1"
)

// Subject kinds: what the attestation's single subject is a digest of.
const (
	// KindResultsDirectory: the subject is a results directory's SHA256SUMS,
	// which in turn names every file the run wrote. One digest covers them all.
	KindResultsDirectory = "results-directory"
	// KindEnvelope: the subject is the exact bytes of one delivery envelope.
	KindEnvelope = "envelope"
)

// Statement is an in-toto Statement v1 with the burn-in predicate.
type Statement struct {
	Type          string    `json:"_type"`
	Subject       []Subject `json:"subject"`
	PredicateType string    `json:"predicateType"`
	Predicate     Predicate `json:"predicate"`
}

// Subject is one artefact the statement is about, identified by digest.
type Subject struct {
	Name   string            `json:"name"`
	Digest map[string]string `json:"digest"`
}

// Predicate is the burn-in predicate, version 1.
//
// It is DERIVED from the subject, never typed in by the signer: a verifier
// re-derives it from the bytes it holds and refuses a statement whose
// predicate disagrees, so the signature cannot be made to vouch for a verdict
// the evidence does not contain.
type Predicate struct {
	// Kind is KindResultsDirectory or KindEnvelope.
	Kind string `json:"kind"`
	// Verdict is the terminal verdict the subject carries. Absent when the
	// subject holds none — a rank's record or a link's server end — and absence
	// is the signal: a consumer must not read a missing verdict as a pass.
	Verdict *Verdict `json:"verdict,omitempty"`
}

// Verdict is what the signer vouches for about a run.
type Verdict struct {
	Run    contract.RunRef `json:"run"`
	Reason contract.Reason `json:"reason"`
	Phase  string          `json:"phase"`
	// Baseline: the run measured rather than certified. See contract.Envelope.
	Baseline bool `json:"baseline"`
	// Nodes are the nodes the results name, sorted and de-duplicated.
	Nodes []string `json:"nodes,omitempty"`
	// Fingerprint is the hardware identity the envelope carries.
	Fingerprint map[string]string  `json:"fingerprint,omitempty"`
	Producer    *contract.Producer `json:"producer,omitempty"`
	// RunnerImages are the runner images the results say were executed
	// (contract.TestResult.RunnerImages), sorted and de-duplicated across every
	// result: the code that measured the hardware, as the dispatcher observed
	// it. Absent when no result names one, which a consumer must read as
	// "unknown", never as "the default images".
	RunnerImages []string `json:"runnerImages,omitempty"`
}

// VerdictOf derives the predicate's verdict from a delivery envelope.
func VerdictOf(env *contract.Envelope) *Verdict {
	var nodes, images sortedSet
	for _, r := range env.Results {
		nodes.add(r.Nodes...)
		images.add(r.RunnerImages...)
	}
	if env.Progress != nil {
		nodes.add(env.Progress.Nodes...)
	}
	return &Verdict{
		Run:          env.Run,
		Reason:       env.Reason,
		Phase:        env.Phase,
		Baseline:     env.Baseline,
		Nodes:        nodes.sorted(),
		Fingerprint:  env.Fingerprint,
		Producer:     env.Producer,
		RunnerImages: images.sorted(),
	}
}

// sortedSet collects non-empty strings once each.
type sortedSet struct {
	seen  map[string]bool
	items []string
}

func (s *sortedSet) add(vs ...string) {
	for _, v := range vs {
		if v == "" || s.seen[v] {
			continue
		}
		if s.seen == nil {
			s.seen = map[string]bool{}
		}
		s.seen[v] = true
		s.items = append(s.items, v)
	}
}

func (s *sortedSet) sorted() []string {
	sort.Strings(s.items)
	return s.items
}

// SHA256 is the hex SHA-256 of b, the only digest algorithm this package
// writes or accepts.
func SHA256(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// NewStatement builds a statement over one subject.
func NewStatement(name string, content []byte, p Predicate) Statement {
	return Statement{
		Type:          StatementType,
		Subject:       []Subject{{Name: name, Digest: map[string]string{"sha256": SHA256(content)}}},
		PredicateType: PredicateType,
		Predicate:     p,
	}
}

// Envelope is a DSSE envelope.
type Envelope struct {
	PayloadType string      `json:"payloadType"`
	Payload     string      `json:"payload"`
	Signatures  []Signature `json:"signatures"`
}

// Signature is one DSSE signature. KeyID is a hint for choosing a key, never
// a reason to trust one.
type Signature struct {
	KeyID string `json:"keyid,omitempty"`
	Sig   string `json:"sig"`
}

// PAE is DSSE's Pre-Authentication Encoding — the exact bytes signed:
//
//	"DSSEv1" SP LEN(type) SP type SP LEN(body) SP body
//
// with lengths as ASCII decimal byte counts. Signing PAE rather than the
// payload binds the payload type, so a signature over one kind of document
// cannot be replayed as another.
func PAE(payloadType string, payload []byte) []byte {
	var b bytes.Buffer
	b.WriteString("DSSEv1 ")
	b.WriteString(strconv.Itoa(len(payloadType)))
	b.WriteByte(' ')
	b.WriteString(payloadType)
	b.WriteByte(' ')
	b.WriteString(strconv.Itoa(len(payload)))
	b.WriteByte(' ')
	b.Write(payload)
	return b.Bytes()
}

// KeyID is the hex SHA-256 of the key's PKIX DER encoding.
func KeyID(pub ed25519.PublicKey) string {
	der, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		// Only reachable with a key of the wrong length, which is a caller bug.
		panic(fmt.Sprintf("attest: marshal ed25519 public key: %v", err))
	}
	return SHA256(der)
}

// Sign wraps st in a DSSE envelope signed with an in-memory Ed25519 key. It
// is SignWith over NewSigner(key); a key held elsewhere goes through SignWith.
func Sign(st Statement, key ed25519.PrivateKey) (Envelope, error) {
	if len(key) != ed25519.PrivateKeySize {
		return Envelope{}, errors.New("attest: not an Ed25519 private key")
	}
	s, err := NewSigner(key)
	if err != nil {
		return Envelope{}, err
	}
	return SignWith(st, s)
}

// Verify is VerifyWith for an Ed25519 public key.
func Verify(env Envelope, pub ed25519.PublicKey) (Statement, error) {
	if len(pub) != ed25519.PublicKeySize {
		return Statement{}, errors.New("not an Ed25519 public key")
	}
	v, err := NewVerifier(pub)
	if err != nil {
		return Statement{}, err
	}
	return VerifyWith(env, v)
}

// VerifyWith checks that at least one of env's signatures is v's over env's
// payload, and returns the statement it carries.
//
// It fails closed on everything it does not recognise: another payload type,
// another statement version, another predicate type, a subject without a
// sha256 digest. It does NOT check what the subject digests refer to; the
// caller holds those bytes and must compare them (see Statement.Digest).
func VerifyWith(env Envelope, v Verifier) (Statement, error) {
	if v == nil {
		return Statement{}, errors.New("no verification key")
	}
	if env.PayloadType != PayloadType {
		return Statement{}, fmt.Errorf("payload type %q is not %q", env.PayloadType, PayloadType)
	}
	payload, err := decodeB64(env.Payload)
	if err != nil {
		return Statement{}, fmt.Errorf("payload is not base64: %w", err)
	}
	if len(env.Signatures) == 0 {
		return Statement{}, errors.New("the envelope carries no signature")
	}
	msg := PAE(env.PayloadType, payload)
	ok := false
	for _, s := range env.Signatures {
		sig, err := decodeB64(s.Sig)
		if err != nil {
			continue
		}
		if v.Verify(msg, sig) {
			ok = true
			break
		}
	}
	if !ok {
		return Statement{}, fmt.Errorf("no signature verifies with key %s", v.KeyID())
	}

	// Only now is the payload trusted enough to parse.
	var st Statement
	if err := json.Unmarshal(payload, &st); err != nil {
		return Statement{}, fmt.Errorf("signed payload is not a burn-in statement: %w", err)
	}
	switch {
	case st.Type != StatementType:
		return Statement{}, fmt.Errorf("statement type %q is not %q", st.Type, StatementType)
	case st.PredicateType != PredicateType:
		return Statement{}, fmt.Errorf("predicate type %q is not one this verifier understands (%s)", st.PredicateType, PredicateType)
	case len(st.Subject) != 1:
		return Statement{}, fmt.Errorf("statement has %d subjects, want exactly 1", len(st.Subject))
	case len(st.Subject[0].Digest["sha256"]) != sha256.Size*2:
		return Statement{}, errors.New("subject carries no sha256 digest")
	case st.Predicate.Kind != KindResultsDirectory && st.Predicate.Kind != KindEnvelope:
		return Statement{}, fmt.Errorf("predicate kind %q is unknown", st.Predicate.Kind)
	}
	return st, nil
}

// ParseEnvelope reads and validates a delivery envelope.
func ParseEnvelope(b []byte) (*contract.Envelope, error) {
	var env contract.Envelope
	if err := json.Unmarshal(b, &env); err != nil {
		return nil, fmt.Errorf("not an envelope: %w", err)
	}
	if err := env.Validate(); err != nil {
		return nil, fmt.Errorf("not a valid envelope: %w", err)
	}
	return &env, nil
}

// Digest is the subject's sha256 digest. Valid only on a statement Verify
// returned.
func (st Statement) Digest() string { return st.Subject[0].Digest["sha256"] }

// decodeB64 accepts standard and URL-safe base64, padded or not, as DSSE
// readers are required to.
func decodeB64(s string) ([]byte, error) {
	for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.URLEncoding, base64.RawStdEncoding, base64.RawURLEncoding} {
		if b, err := enc.DecodeString(s); err == nil {
			return b, nil
		}
	}
	return nil, errors.New("illegal base64 data")
}

// GenerateKey returns a new Ed25519 key pair as PEM: PKCS#8 private, PKIX
// public.
func GenerateKey() (privPEM, pubPEM []byte, err error) {
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		return nil, nil, err
	}
	p8, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		return nil, nil, err
	}
	pk, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		return nil, nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: p8}),
		pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pk}), nil
}

// ParsePrivateKey reads a PKCS#8 "PRIVATE KEY" PEM block holding an Ed25519
// key, as `openssl genpkey -algorithm ed25519` writes.
func ParsePrivateKey(b []byte) (ed25519.PrivateKey, error) {
	blk, _ := pem.Decode(b)
	if blk == nil || blk.Type != "PRIVATE KEY" {
		return nil, errors.New("no PKCS#8 \"PRIVATE KEY\" PEM block")
	}
	k, err := x509.ParsePKCS8PrivateKey(blk.Bytes)
	if err != nil {
		return nil, err
	}
	ed, ok := k.(ed25519.PrivateKey)
	if !ok {
		return nil, fmt.Errorf("key is %T, not Ed25519", k)
	}
	return ed, nil
}

// ParsePublicKey reads a PKIX "PUBLIC KEY" PEM block holding an Ed25519 key.
func ParsePublicKey(b []byte) (ed25519.PublicKey, error) {
	blk, _ := pem.Decode(b)
	if blk == nil || blk.Type != "PUBLIC KEY" {
		return nil, errors.New("no PKIX \"PUBLIC KEY\" PEM block")
	}
	k, err := x509.ParsePKIXPublicKey(blk.Bytes)
	if err != nil {
		return nil, err
	}
	ed, ok := k.(ed25519.PublicKey)
	if !ok {
		return nil, fmt.Errorf("key is %T, not Ed25519", k)
	}
	return ed, nil
}

package sink

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"sync/atomic"

	"github.com/baldwinSPC/glimmer-burnin/pkg/attest"
)

// AttestationHeader carries a signed attestation of the request body: a DSSE
// envelope holding an in-toto Statement whose subject is the sha256 of the
// exact body bytes, base64 (standard encoding) of its compact JSON.
//
// A receiver that saves the body as FILE and the decoded header as FILE.dsse.json
// checks both with 'burnin attest verify --key PUB.pem FILE'. The body itself
// is unchanged, so a receiver that ignores the header sees no difference: the
// envelope contract is not widened by signing.
const AttestationHeader = "Burnin-Attestation"

// attestedSubjectName is the statement's subject name for a delivered body.
// It is signed but a verifier compares the digest, never the name.
const attestedSubjectName = "envelope.json"

type signerBox struct{ s attest.Signer }

var envelopeSigner atomic.Pointer[signerBox]

// SetEnvelopeSigner makes every Webhook built by NewWebhook from now on sign
// what it delivers with s. nil turns signing off. It is process-wide, set once
// at startup from the operator's own flags, for the same reason the transport
// policy is: a BurnInSink author must not be able to choose — or remove — the
// key that vouches for the operator's verdicts.
func SetEnvelopeSigner(s attest.Signer) {
	if s == nil {
		envelopeSigner.Store(nil)
		return
	}
	envelopeSigner.Store(&signerBox{s})
}

// LoadEnvelopeSigner reads a PKCS#8 PEM key (Ed25519 or ECDSA P-256) from
// path — typically a mounted Secret — and installs it with SetEnvelopeSigner.
// It returns the key ID so the caller can log which key is in use.
func LoadEnvelopeSigner(path string) (string, error) {
	s, err := attest.LoadSigner(path)
	if err != nil {
		return "", err
	}
	SetEnvelopeSigner(s)
	return s.KeyID(), nil
}

// EnvelopeSigner is the installed signer, or nil.
func EnvelopeSigner() attest.Signer {
	if b := envelopeSigner.Load(); b != nil {
		return b.s
	}
	return nil
}

// AttestBody returns the AttestationHeader value for body, the exact bytes to
// be delivered.
func AttestBody(body []byte, s attest.Signer) (string, error) {
	st, err := attest.EnvelopeStatement(attestedSubjectName, body)
	if err != nil {
		return "", err
	}
	env, err := attest.SignWith(st, s)
	if err != nil {
		return "", err
	}
	b, err := json.Marshal(env)
	if err != nil {
		return "", fmt.Errorf("encode attestation: %w", err)
	}
	return base64.StdEncoding.EncodeToString(b), nil
}

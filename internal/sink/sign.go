package sink

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"strings"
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
	b, err := attestEntry(body, s)
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(b), nil
}

// HMACHeader carries "sha256=" and the hex HMAC-SHA256 of the exact body bytes
// under a key the sender and receiver share (a webhook sink's hmacSecretRef, or
// `burnin run --sink-hmac-key-file`).
//
// It is for a receiver that cannot verify DSSE. It proves less than
// AttestationHeader does: anyone holding the key can produce it, the receiver
// included, so it authenticates the channel and not the verdict's origin.
const HMACHeader = "Burnin-Signature-256"

// MinHMACKeyBytes is the shortest key accepted: SHA-256's output length, the
// RFC 2104 floor below which the key is weaker than the hash.
const MinHMACKeyBytes = 32

// CheckHMACKey refuses a key too short to be worth sending.
func CheckHMACKey(key []byte) error {
	if len(key) < MinHMACKeyBytes {
		return fmt.Errorf("HMAC key is %d bytes; at least %d are required", len(key), MinHMACKeyBytes)
	}
	return nil
}

// HMACBody is the HMACHeader value for body under key.
func HMACBody(key, body []byte) string {
	m := hmac.New(sha256.New, key)
	m.Write(body)
	return "sha256=" + hex.EncodeToString(m.Sum(nil))
}

// VerifyHMAC is the receiver's check: header is a valid HMACHeader for body
// under key. The comparison is constant-time.
func VerifyHMAC(key, body []byte, header string) bool {
	got, ok := strings.CutPrefix(header, "sha256=")
	if !ok {
		return false
	}
	mac, err := hex.DecodeString(got)
	if err != nil {
		return false
	}
	m := hmac.New(sha256.New, key)
	m.Write(body)
	return hmac.Equal(mac, m.Sum(nil))
}

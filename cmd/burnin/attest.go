package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/baldwinSPC/glimmer-burnin/internal/sink"
	"github.com/baldwinSPC/glimmer-burnin/pkg/attest"
	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
)

// attestFile is where `burnin attest sign` puts a results directory's
// attestation: inside the directory, beside SHA256SUMS, and — like SHA256SUMS —
// not listed in it. It cannot be: it signs SHA256SUMS's digest, so it is
// necessarily written after the seal. listRegular skips it so a signed
// directory still verifies, and so `burnin sanitize` does not carry it into a
// copy whose bytes it no longer describes.
const attestFile = "ATTESTATION.dsse.json"

// terminalEnvelopeRel is the verdict a results directory carries, when it
// carries one. A rank's record or a link's server end carries none.
const terminalEnvelopeRel = "envelopes/001-RunPhaseChanged.json"

const attestUsage = `burnin attest — sign and verify burn-in results (DSSE + in-toto)

USAGE
  burnin attest keygen --out PREFIX
  burnin attest sign   --key KEY.pem [--out FILE] TARGET
  burnin attest verify --key PUB.pem [--attestation FILE] TARGET

  TARGET is a sealed results directory or one envelope JSON file.

  A results directory is attested by the digest of its SHA256SUMS, which names
  every file the run wrote, so one signature covers them all. It must be sealed
  and intact to be signed, and verify re-checks every file as 'burnin verify'
  does. The attestation is written to DIR/` + attestFile + ` (not listed in
  SHA256SUMS, which it signs). An envelope file is attested by the digest of its
  exact bytes; the attestation goes to FILE.dsse.json.

  The signed predicate (` + attest.PredicateType + `)
  states the run, reason, phase, baseline flag, nodes, fingerprint, producer
  and executed runner images taken from the terminal envelope. verify re-derives it from TARGET and refuses
  a predicate that disagrees.

  Keys are Ed25519 or ECDSA P-256 PEM: PKCS#8 private, PKIX public. keygen
  writes an Ed25519 PREFIX.key (mode 0600) and PREFIX.pub; 'openssl genpkey'
  also works. A key held in a KMS signs through pkg/attest's Signer interface
  and verifies here with its exported PKIX public key.

EXIT
  0  signed / signature valid and TARGET unchanged
  1  verify: bad signature, wrong key, or TARGET changed since it was signed
  3  could not read or write a file, or bad usage
`

func runAttest(args []string) error {
	if len(args) == 0 {
		fmt.Fprint(os.Stderr, attestUsage)
		return exitWith(exitError, fmt.Errorf("attest: want keygen, sign or verify"))
	}
	switch args[0] {
	case "keygen":
		return runAttestKeygen(args[1:])
	case "sign":
		return runAttestSign(args[1:])
	case "verify":
		return runAttestVerify(args[1:])
	case "-h", "--help", "help":
		fmt.Print(attestUsage)
		return nil
	}
	fmt.Fprint(os.Stderr, attestUsage)
	return exitWith(exitError, fmt.Errorf("attest: unknown subcommand %q", args[0]))
}

func attestFlags(name string) *flag.FlagSet {
	fs := flag.NewFlagSet("attest "+name, flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	fs.Usage = func() { fmt.Fprint(os.Stderr, attestUsage) }
	return fs
}

func parseAttestFlags(fs *flag.FlagSet, args []string) (done bool, err error) {
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return true, nil
		}
		return true, exitWith(exitError, err)
	}
	return false, nil
}

func runAttestKeygen(args []string) error {
	fs := attestFlags("keygen")
	out := fs.String("out", "", "path prefix: writes PREFIX.key and PREFIX.pub")
	if done, err := parseAttestFlags(fs, args); done {
		return err
	}
	if *out == "" || fs.NArg() != 0 {
		return exitWith(exitError, fmt.Errorf("attest keygen takes --out PREFIX and nothing else"))
	}
	priv, pub, err := attest.GenerateKey()
	if err != nil {
		return exitWith(exitError, err)
	}
	// O_EXCL on both: overwriting a signing key loses the ability to say who
	// signed everything before it.
	for _, f := range []struct {
		path string
		body []byte
		mode os.FileMode
	}{{*out + ".key", priv, 0o600}, {*out + ".pub", pub, 0o644}} {
		h, err := os.OpenFile(f.path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, f.mode)
		if err != nil {
			return exitWith(exitError, err)
		}
		if _, err := h.Write(f.body); err != nil {
			_ = h.Close() // the write error being returned is the one that matters
			return exitWith(exitError, err)
		}
		if err := h.Close(); err != nil {
			return exitWith(exitError, err)
		}
	}
	fmt.Printf("wrote %s.key (keep private) and %s.pub\n", *out, *out)
	return nil
}

func runAttestSign(args []string) error {
	fs := attestFlags("sign")
	keyPath := fs.String("key", "", "Ed25519 private key, PKCS#8 PEM")
	out := fs.String("out", "", "where to write the attestation (default: see usage)")
	if done, err := parseAttestFlags(fs, args); done {
		return err
	}
	if *keyPath == "" || fs.NArg() != 1 {
		fs.Usage()
		return exitWith(exitError, fmt.Errorf("attest sign takes --key and exactly one TARGET"))
	}
	signer, err := attest.LoadSigner(*keyPath)
	if err != nil {
		return exitWith(exitError, err)
	}
	target := fs.Arg(0)
	dst, digest, err := signTarget(target, *out, signer)
	if err != nil {
		return exitWith(exitError, err)
	}
	fmt.Printf("signed %s (sha256:%s) with key %s -> %s\n", target, digest, signer.KeyID(), dst)
	return nil
}

// signTarget signs a sealed results directory or an envelope file and writes
// the attestation to out, or to the default place when out is empty. It is
// shared by 'burnin attest sign' and 'burnin run --sign-key'.
func signTarget(target, out string, signer attest.Signer) (dst, digest string, err error) {
	st, err := statementFor(target)
	if err != nil {
		return "", "", err
	}
	env, err := attest.SignWith(st, signer)
	if err != nil {
		return "", "", err
	}
	dst = out
	if dst == "" {
		dst = defaultAttestPath(target)
	}
	if err := writeAttestation(dst, env); err != nil {
		return "", "", err
	}
	return dst, st.Digest(), nil
}

// loadVerifier reads a public key file for verify.
func loadVerifier(path string) (attest.Verifier, error) {
	kb, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	v, err := attest.ParseVerifier(kb)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return v, nil
}

func runAttestVerify(args []string) error {
	fs := attestFlags("verify")
	keyPath := fs.String("key", "", "Ed25519 public key, PKIX PEM")
	attPath := fs.String("attestation", "", "the attestation (default: see usage)")
	if done, err := parseAttestFlags(fs, args); done {
		return err
	}
	if *keyPath == "" || fs.NArg() != 1 {
		fs.Usage()
		return exitWith(exitError, fmt.Errorf("attest verify takes --key and exactly one TARGET"))
	}
	pub, err := loadVerifier(*keyPath)
	if err != nil {
		return exitWith(exitError, err)
	}
	target := fs.Arg(0)
	if *attPath == "" {
		*attPath = defaultAttestPath(target)
	}
	ab, err := os.ReadFile(*attPath)
	if err != nil {
		return exitWith(exitError, err)
	}

	st, problems, err := verifyAttestation(target, ab, pub)
	if err != nil {
		return exitWith(exitError, err)
	}
	if len(problems) > 0 {
		for _, p := range problems {
			fmt.Println("FAIL", p)
		}
		return exitWith(exitFail, fmt.Errorf("%s: %d problem(s)", target, len(problems)))
	}
	fmt.Printf("OK %s is signed by key %s and unchanged\n", target, pub.KeyID())
	printSignedVerdict(st)
	return nil
}

func printSignedVerdict(st attest.Statement) {
	if v := st.Predicate.Verdict; v != nil {
		fmt.Printf("   run %s/%s (uid %s): %s %s, baseline=%t\n", v.Run.Namespace, v.Run.Name, v.Run.UID, v.Reason, v.Phase, v.Baseline)
	} else {
		fmt.Println("   no verdict: the directory holds no terminal envelope")
	}
}

// verifyAttestation returns every problem it finds rather than the first,
// as verifyDir does. err is reserved for a target it cannot read at all.
func verifyAttestation(target string, attBytes []byte, pub attest.Verifier) (attest.Statement, []string, error) {
	var env attest.Envelope
	if err := json.Unmarshal(attBytes, &env); err != nil {
		return attest.Statement{}, []string{fmt.Sprintf("attestation is not a DSSE envelope: %v", err)}, nil
	}
	st, err := attest.VerifyWith(env, pub)
	if err != nil {
		return attest.Statement{}, []string{"signature: " + err.Error()}, nil
	}

	var problems []string
	fi, err := os.Stat(target)
	if err != nil {
		return st, nil, err
	}
	if fi.IsDir() {
		if st.Predicate.Kind != attest.KindResultsDirectory {
			return st, []string{fmt.Sprintf("the attestation is about a %s, not a results directory", st.Predicate.Kind)}, nil
		}
		// The signature covers SHA256SUMS; only verifyDir connects SHA256SUMS
		// to the files. Skipping it would certify a directory whose sums are
		// signed and whose files were edited after.
		p, err := verifyDir(target)
		if err != nil {
			return st, nil, err
		}
		problems = append(problems, p...)
	} else if st.Predicate.Kind != attest.KindEnvelope {
		return st, []string{fmt.Sprintf("the attestation is about a %s, not an envelope file", st.Predicate.Kind)}, nil
	}

	content, err := subjectBytes(target, fi.IsDir())
	if errors.Is(err, fs.ErrNotExist) {
		return st, append(problems, "the signed subject is missing"), nil
	}
	if err != nil {
		return st, nil, err
	}
	if got := attest.SHA256(content); got != st.Digest() {
		problems = append(problems, fmt.Sprintf("%s has changed since it was signed (sha256 %s, signed %s)",
			st.Subject[0].Name, got, st.Digest()))
		return st, problems, nil
	}

	// The digest matches, so the bytes are the signed ones; the predicate must
	// then be exactly what those bytes say. A signer's tool that wrote a
	// different verdict into the predicate than the evidence holds is caught
	// here rather than believed.
	want, err := statementFor(target)
	if err != nil {
		return st, append(problems, "cannot re-derive the predicate: "+err.Error()), nil
	}
	a, _ := json.Marshal(st.Predicate)
	b, _ := json.Marshal(want.Predicate)
	if !bytes.Equal(a, b) {
		problems = append(problems, "the signed predicate does not match what the target holds")
	}
	return st, problems, nil
}

func defaultAttestPath(target string) string {
	if fi, err := os.Stat(target); err == nil && fi.IsDir() {
		return filepath.Join(target, attestFile)
	}
	return target + ".dsse.json"
}

func subjectBytes(target string, isDir bool) ([]byte, error) {
	if isDir {
		return os.ReadFile(filepath.Join(target, sumsFile))
	}
	return os.ReadFile(target)
}

// statementFor builds the unsigned statement for a target. A directory must be
// sealed and intact: signing one that is not would vouch for evidence the
// signer has not checked.
func statementFor(target string) (attest.Statement, error) {
	fi, err := os.Stat(target)
	if err != nil {
		return attest.Statement{}, err
	}
	if !fi.IsDir() {
		b, err := os.ReadFile(target)
		if err != nil {
			return attest.Statement{}, err
		}
		env, err := parseEnvelope(b)
		if err != nil {
			return attest.Statement{}, fmt.Errorf("%s: %w", target, err)
		}
		return attest.NewStatement(filepath.Base(target), b, attest.Predicate{
			Kind: attest.KindEnvelope, Verdict: attest.VerdictOf(env),
		}), nil
	}

	problems, err := verifyDir(target)
	if err != nil {
		return attest.Statement{}, err
	}
	if len(problems) > 0 {
		return attest.Statement{}, fmt.Errorf("%s is not sealed and intact, so it is not signed: %s", target, problems[0])
	}
	sums, err := os.ReadFile(filepath.Join(target, sumsFile))
	if err != nil {
		return attest.Statement{}, err
	}
	p := attest.Predicate{Kind: attest.KindResultsDirectory}
	eb, err := os.ReadFile(filepath.Join(target, filepath.FromSlash(terminalEnvelopeRel)))
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return attest.Statement{}, err
	default:
		env, err := parseEnvelope(eb)
		if err != nil {
			return attest.Statement{}, fmt.Errorf("%s: %w", terminalEnvelopeRel, err)
		}
		p.Verdict = attest.VerdictOf(env)
	}
	return attest.NewStatement(sumsFile, sums, p), nil
}

func parseEnvelope(b []byte) (*contract.Envelope, error) { return attest.ParseEnvelope(b) }

// writeAttestation writes atomically: a half-written attestation must never
// sit where a verifier will read it.
func writeAttestation(dst string, env attest.Envelope) error {
	b, err := json.MarshalIndent(env, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(dst), ".ATTESTATION-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }() // best-effort: gone after the rename, stray only on failure
	if _, err := tmp.Write(append(b, '\n')); err != nil {
		_ = tmp.Close() // the write error being returned is the one that matters
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmp.Name(), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), dst)
}

// verifyEnvelopeAttestation checks that attBytes is a signature by pub over
// exactly body, an envelope, and that its signed verdict is the one body
// holds. It is the bytes-in-hand form of verifyAttestation's envelope-file
// case, for an envelope that is not a file: a ConfigMap sink's entry.
func verifyEnvelopeAttestation(body, attBytes []byte, pub attest.Verifier) (attest.Statement, []string) {
	var env attest.Envelope
	if err := json.Unmarshal(attBytes, &env); err != nil {
		return attest.Statement{}, []string{fmt.Sprintf("attestation is not a DSSE envelope: %v", err)}
	}
	st, err := attest.VerifyWith(env, pub)
	if err != nil {
		return attest.Statement{}, []string{"signature: " + err.Error()}
	}
	if st.Predicate.Kind != attest.KindEnvelope {
		return st, []string{fmt.Sprintf("the attestation is about a %s, not an envelope", st.Predicate.Kind)}
	}
	if got := attest.SHA256(body); got != st.Digest() {
		return st, []string{fmt.Sprintf("the envelope has changed since it was signed (sha256 %s, signed %s)", got, st.Digest())}
	}
	parsed, err := parseEnvelope(body)
	if err != nil {
		return st, []string{"cannot re-derive the predicate: " + err.Error()}
	}
	a, _ := json.Marshal(st.Predicate)
	b, _ := json.Marshal(attest.Predicate{Kind: attest.KindEnvelope, Verdict: attest.VerdictOf(parsed)})
	if !bytes.Equal(a, b) {
		return st, []string{"the signed predicate does not match what the envelope holds"}
	}
	return st, nil
}

// exportedConfigMap is the part of 'kubectl get configmap -o json' this reads.
// encoding/json decodes binaryData's base64 into bytes, as the apiserver
// encodes it.
type exportedConfigMap struct {
	Kind       string            `json:"kind"`
	Data       map[string]string `json:"data"`
	BinaryData map[string][]byte `json:"binaryData"`
}

// verifyConfigMapFile is 'burnin verify --configmap': every envelope a
// ConfigMap sink holds (or only entry) must be signed by keyPath's key.
func verifyConfigMapFile(cmPath, keyPath, entry string) error {
	pub, err := loadVerifier(keyPath)
	if err != nil {
		return exitWith(exitError, err)
	}
	raw, err := os.ReadFile(cmPath)
	if err != nil {
		return exitWith(exitError, err)
	}
	var cm exportedConfigMap
	if err := json.Unmarshal(raw, &cm); err != nil {
		return exitWith(exitError, fmt.Errorf("%s is not a ConfigMap in JSON ('kubectl get configmap NAME -o json'): %w", cmPath, err))
	}
	if cm.Kind != "ConfigMap" {
		return exitWith(exitError, fmt.Errorf("%s is a %q, not a ConfigMap", cmPath, cm.Kind))
	}

	results := verifyConfigMap(cm, pub, entry)
	failed := 0
	for _, r := range results {
		if len(r.problems) == 0 {
			fmt.Printf("OK %s is signed by key %s and unchanged\n", r.key, pub.KeyID())
			printSignedVerdict(r.st)
			continue
		}
		failed++
		for _, p := range r.problems {
			fmt.Printf("FAIL %s: %s\n", r.key, p)
		}
	}
	if failed > 0 {
		return exitWith(exitFail, fmt.Errorf("%s: %d of %d entr(ies) failed", cmPath, failed, len(results)))
	}
	return nil
}

type entryResult struct {
	key      string
	st       attest.Statement
	problems []string
}

// verifyConfigMap checks each envelope entry against its attestation, and —
// when checking the whole ConfigMap — reports an attestation whose envelope is
// gone, because deleting an inconvenient verdict is also tampering.
func verifyConfigMap(cm exportedConfigMap, pub attest.Verifier, entry string) []entryResult {
	var keys []string
	if entry != "" {
		keys = []string{entry}
	} else {
		for k := range cm.Data {
			keys = append(keys, k)
		}
		sort.Strings(keys)
	}
	var out []entryResult
	for _, k := range keys {
		body, ok := cm.Data[k]
		if !ok {
			out = append(out, entryResult{key: k, problems: []string{"no such entry in data"}})
			continue
		}
		att, ok := cm.BinaryData[k+sink.ConfigMapAttestationSuffix]
		if !ok {
			out = append(out, entryResult{key: k, problems: []string{"not signed: binaryData has no " + k + sink.ConfigMapAttestationSuffix}})
			continue
		}
		st, problems := verifyEnvelopeAttestation([]byte(body), att, pub)
		out = append(out, entryResult{key: k, st: st, problems: problems})
	}
	if entry == "" {
		var orphans []string
		for k := range cm.BinaryData {
			id, ok := strings.CutSuffix(k, sink.ConfigMapAttestationSuffix)
			if !ok {
				continue
			}
			if _, present := cm.Data[id]; !present {
				orphans = append(orphans, id)
			}
		}
		sort.Strings(orphans)
		for _, id := range orphans {
			out = append(out, entryResult{key: id, problems: []string{"an attestation is present but its envelope is gone"}})
		}
		if len(out) == 0 {
			out = append(out, entryResult{key: "(configmap)", problems: []string{"holds no envelopes, so nothing was verified"}})
		}
	}
	return out
}

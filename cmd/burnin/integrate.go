package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/baldwinSPC/glimmer-burnin/internal/integrate"
	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
)

const integrateUsage = `burnin integrate — write a burn-in verdict into a provisioning or DCIM system

USAGE
  burnin integrate <target> --url https://HOST [flags] [PATH | -]...

TARGETS
  netbox       device custom fields, optionally device status and a journal entry
  nautobot     device custom fields, optionally device status and a note
  maas         one outcome tag per machine, optionally mark_broken on failure
  ironic       node "extra" fields, optionally maintenance until Passed
  kubernetes   Node labels and annotations, optionally a hold taint
  metal3       BareMetalHost labels and annotations

INPUT
  Terminal envelopes (reason RunPhaseChanged, a terminal phase), from files, from
  directories searched recursively for *.json (a results directory works as it
  is), or from stdin with "-". Checkpoints and per-test deliveries are ignored.
  Per node, the most recently sent envelope wins; duplicate deliveryIds count once.

  Only Passed promotes. A node is Passed only when the run Passed, was not a
  baseline, every result covering the node Passed, and at least one gate was
  applied to it. A Measurement-cause failure is "failed"; an Error, a Cancelled
  run, an Evidence- or Authoring-only failure, or a Passed that gated nothing is
  "inconclusive": recorded, never promoted, never condemned. A baseline run is
  "measured".

DRY RUN IS THE DEFAULT
  Without --apply nothing is written. Lookups (GET) still run, so the plan names
  the real objects it would change; every other call is printed, not sent.

SAFETY
  https only, no redirects, no insecure-TLS switch (--ca-file adds a trust root).
  The credential comes from --credential-file or $BURNIN_INTEGRATE_CREDENTIAL,
  never from argv. A node is written only when exactly one object matches its
  NAME; no match, or several, is an error and nothing is written.
  Credentials: netbox/nautobot API token; maas "consumer:token:secret" API key;
  ironic a Keystone token; kubernetes/metal3 a bearer token.

COMMON FLAGS
  --url               base URL of the service (https://)
  --credential-file   file holding the credential
  --ca-file           extra PEM trust root for a private CA
  --name-map FILE     lines "NODE TARGET": envelope node name -> object name in the
                      target; unlisted nodes keep their own name
  --apply             make the changes
  --timeout           per-request timeout (default 30s)

TARGET FLAGS
  netbox, nautobot   --field-prefix (burnin_)  --status-passed S  --status-failed S
                     --journal (netbox journal entry; nautobot note)
                     Custom fields <prefix>verdict, <prefix>run_uid, <prefix>at must
                     exist on devices (text). Status is netbox's slug (active,
                     staged, failed, ...) or nautobot's Status name (Active).
  maas               --tag-prefix (burnin-)  --mark-broken
  ironic             --extra-prefix (burnin_)  --maintenance  --ironic-version (1.46)
  kubernetes         --key-prefix (burnin.glimmer.ai/)  --taint  --taint-effect
  metal3             --namespace NS  --key-prefix

EXIT  0 all nodes handled, 3 any error or nothing to do.
`

// integrateHTTPClient replaces the transport in tests only.
var integrateHTTPClient *http.Client

func runIntegrate(args []string) error {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" {
		fmt.Print(integrateUsage)
		if len(args) == 0 {
			return exitWith(exitError, errors.New("integrate needs a target"))
		}
		return nil
	}
	target := args[0]
	fs := flag.NewFlagSet("integrate", flag.ContinueOnError)
	fs.Usage = func() { fmt.Fprint(os.Stderr, integrateUsage) }

	var (
		url, credFile, caFile, nameMapFile  string
		apply                               bool
		timeout                             time.Duration
		fieldPrefix, statusPass, statusFail string
		journal                             bool
		tagPrefix                           string
		markBroken                          bool
		extraPrefix, ironicVersion          string
		maintenance                         bool
		keyPrefix, namespace, taintEffect   string
		taint                               bool
	)
	fs.StringVar(&url, "url", "", "base URL (https://)")
	fs.StringVar(&credFile, "credential-file", "", "file holding the credential")
	fs.StringVar(&caFile, "ca-file", "", "extra PEM trust root")
	fs.StringVar(&nameMapFile, "name-map", "", "node name to target object name")
	fs.BoolVar(&apply, "apply", false, "make the changes (default: dry run)")
	fs.DurationVar(&timeout, "timeout", 30*time.Second, "per-request timeout")
	fs.StringVar(&fieldPrefix, "field-prefix", "", "custom field prefix")
	fs.StringVar(&statusPass, "status-passed", "", "status on Passed")
	fs.StringVar(&statusFail, "status-failed", "", "status on failed")
	fs.BoolVar(&journal, "journal", false, "audit entry: netbox journal entry or nautobot note")
	fs.StringVar(&tagPrefix, "tag-prefix", "", "maas tag prefix")
	fs.BoolVar(&markBroken, "mark-broken", false, "maas mark_broken on failure")
	fs.StringVar(&extraPrefix, "extra-prefix", "", "ironic extra key prefix")
	fs.StringVar(&ironicVersion, "ironic-version", "", "ironic API microversion")
	fs.BoolVar(&maintenance, "maintenance", false, "ironic maintenance until Passed")
	fs.StringVar(&keyPrefix, "key-prefix", "", "label/annotation key prefix")
	fs.StringVar(&namespace, "namespace", "", "metal3 namespace")
	fs.BoolVar(&taint, "taint", false, "taint nodes that have not Passed")
	fs.StringVar(&taintEffect, "taint-effect", "", "taint effect")
	if err := fs.Parse(args[1:]); err != nil {
		return exitWith(exitError, err)
	}

	cred, err := integrateCredential(credFile)
	if err != nil {
		return exitWith(exitError, err)
	}
	if url == "" {
		return exitWith(exitError, errors.New("--url is required"))
	}

	var (
		tgt  integrate.Target
		auth func(*http.Request)
	)
	switch target {
	case "netbox", "nautobot":
		d := &integrate.DCIM{Nautobot: target == "nautobot", FieldPrefix: fieldPrefix,
			StatusPassed: statusPass, StatusFailed: statusFail, Journal: journal}
		if err := d.Validate(); err != nil {
			return exitWith(exitError, err)
		}
		tgt, auth = d, integrate.DCIMAuth(d.Nautobot, cred)
	case "maas":
		a, err := integrate.MAASAuth(cred)
		if err != nil {
			return exitWith(exitError, err)
		}
		tgt, auth = &integrate.MAAS{TagPrefix: tagPrefix, MarkBroken: markBroken}, a
	case "ironic":
		tgt = &integrate.Ironic{ExtraPrefix: extraPrefix, Maintenance: maintenance, APIVersion: ironicVersion}
		auth = func(r *http.Request) { r.Header.Set("X-Auth-Token", cred) }
	case "kubernetes", "metal3":
		k := &integrate.Kubernetes{Resource: "node", Namespace: namespace, KeyPrefix: keyPrefix, Taint: taint, TaintEffect: taintEffect}
		if target == "metal3" {
			k.Resource = "baremetalhost"
		}
		if err := k.Validate(); err != nil {
			return exitWith(exitError, err)
		}
		tgt, auth = k, integrate.BearerAuth(cred)
	default:
		return exitWith(exitError, fmt.Errorf("unknown target %q (netbox, nautobot, maas, ironic, kubernetes, metal3)", target))
	}

	envs, err := readIntegrateEnvelopes(fs.Args(), os.Stdin)
	if err != nil {
		return exitWith(exitError, err)
	}
	verdicts, errs := integrate.Latest(envs)
	for _, e := range errs {
		warn("%v", e)
	}
	if len(verdicts) == 0 {
		return exitWith(exitError, errors.New("no terminal envelope gave a verdict; nothing to do"))
	}

	if nameMapFile != "" {
		f, err := os.Open(nameMapFile)
		if err != nil {
			return exitWith(exitError, err)
		}
		nm, err := integrate.ParseNameMap(f)
		_ = f.Close() // read-only; the parse error is the one that matters
		if err != nil {
			return exitWith(exitError, err)
		}
		if verdicts, err = nm.Apply(verdicts); err != nil {
			return exitWith(exitError, err)
		}
	}

	cl, err := integrate.NewClient(integrate.Options{BaseURL: url, CAFile: caFile, Timeout: timeout,
		HTTPClient: integrateHTTPClient, Auth: auth, Apply: apply})
	if err != nil {
		return exitWith(exitError, err)
	}
	return doIntegrate(context.Background(), os.Stdout, tgt, cl, verdicts)
}

// doIntegrate applies every verdict, in node order, and reports each. One
// node's failure does not stop the rest: a fleet's acceptance should not hang on
// one unreachable record.
func doIntegrate(ctx context.Context, w io.Writer, tgt integrate.Target, cl *integrate.Client, verdicts map[string]integrate.NodeVerdict) error {
	if !cl.Apply {
		fmt.Fprintf(w, "burnin: DRY RUN against %s: nothing will be written; pass --apply to write\n", tgt.Name())
	}
	nodes := make([]string, 0, len(verdicts))
	for n := range verdicts {
		nodes = append(nodes, n)
	}
	sort.Strings(nodes)

	failed := 0
	for _, n := range nodes {
		v := verdicts[n]
		before := len(cl.Actions)
		msg, err := tgt.Do(ctx, cl, v)
		if err != nil {
			failed++
			fmt.Fprintf(w, "ERROR  %s [%s]: %v\n", n, v.Outcome, err)
			continue
		}
		fmt.Fprintf(w, "ok     %s [%s]: %s\n", n, v.Outcome, msg)
		for _, a := range cl.Actions[before:] {
			verb := "sent"
			if !cl.Apply {
				verb = "would send"
			}
			fmt.Fprintf(w, "         %s: %s\n", verb, a)
		}
	}
	if failed > 0 {
		return exitWith(exitError, fmt.Errorf("%d of %d nodes not handled", failed, len(nodes)))
	}
	return nil
}

// integrateCredential reads the credential from a file or the environment, and
// refuses to guess when both are set.
func integrateCredential(path string) (string, error) {
	env := strings.TrimSpace(os.Getenv("BURNIN_INTEGRATE_CREDENTIAL"))
	if path != "" && env != "" {
		return "", errors.New("both --credential-file and $BURNIN_INTEGRATE_CREDENTIAL are set; use one")
	}
	if path != "" {
		return readToken(path)
	}
	if env == "" {
		return "", errors.New("no credential: pass --credential-file or set BURNIN_INTEGRATE_CREDENTIAL")
	}
	return env, nil
}

// readIntegrateEnvelopes collects envelopes from files, directories and stdin. A file
// that is not an envelope of this contract version is skipped with a warning
// where it was found by walking a directory, and is an error where it was named.
func readIntegrateEnvelopes(paths []string, stdin io.Reader) ([]*contract.Envelope, error) {
	if len(paths) == 0 {
		return nil, errors.New("no input: name envelope files or directories, or - for stdin")
	}
	var out []*contract.Envelope
	for _, p := range paths {
		if p == "-" {
			es, err := decodeStream(stdin, "stdin", true)
			if err != nil {
				return nil, err
			}
			out = append(out, es...)
			continue
		}
		info, err := os.Stat(p)
		if err != nil {
			return nil, err
		}
		if !info.IsDir() {
			es, err := decodeFile(p, true)
			if err != nil {
				return nil, err
			}
			out = append(out, es...)
			continue
		}
		err = filepath.WalkDir(p, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() || !strings.HasSuffix(path, ".json") {
				return nil
			}
			es, err := decodeFile(path, false)
			if err != nil {
				warn("skipping %s: %v", path, err)
				return nil
			}
			out = append(out, es...)
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

func decodeFile(path string, strict bool) ([]*contract.Envelope, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }() // read-only
	return decodeStream(f, path, strict)
}

// decodeStream reads one or more JSON documents. Unknown envelope versions are
// never guessed at: they are dropped, and said so.
func decodeStream(r io.Reader, name string, strict bool) ([]*contract.Envelope, error) {
	dec := json.NewDecoder(io.LimitReader(r, 64<<20))
	var out []*contract.Envelope
	for {
		var e contract.Envelope
		if err := dec.Decode(&e); err != nil {
			if errors.Is(err, io.EOF) {
				return out, nil
			}
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		if e.Version != contract.Version {
			if strict || e.Version != "" {
				warn("%s: ignoring a document with envelope version %q", name, e.Version)
			}
			continue
		}
		if err := e.Validate(); err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		out = append(out, &e)
	}
}

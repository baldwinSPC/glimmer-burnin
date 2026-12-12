package main

import (
	"context"
	"flag"
	"fmt"

	"github.com/baldwinSPC/glimmer-burnin/pkg/localrun"
)

// policyFlags is what the operator of this machine says about the images and
// host paths a suite may use. A suite file is trusted code, but "trusted" is
// the operator's decision, and these flags are where it is made.
type policyFlags struct {
	pull      string
	hostPaths multiFlag
	images    multiFlag
	key       string
	identity  string
	identRe   string
	issuer    string
}

func (p *policyFlags) register(fs *flag.FlagSet) {
	fs.StringVar(&p.pull, "pull", "missing", "image pull policy: always|missing|never")
	fs.Var(&p.hostPaths, "allow-host-path", "extra host directory a test may mount from (repeatable)")
	fs.Var(&p.images, "allow-image", "tag-pinned image reference to accept as written (repeatable)")
	fs.StringVar(&p.key, "cosign-key", "", "cosign public key to verify image signatures with")
	fs.StringVar(&p.identity, "cosign-identity", "", "keyless: signer identity")
	fs.StringVar(&p.identRe, "cosign-identity-regexp", "", "keyless: signer identity regexp")
	fs.StringVar(&p.issuer, "cosign-issuer", "", "keyless: OIDC issuer")
}

func (p *policyFlags) build() (*localrun.Policy, error) {
	if p.pull == "" {
		p.pull = "missing"
	}
	if err := localrun.ValidatePull(p.pull); err != nil {
		return nil, err
	}
	pol := &localrun.Policy{
		Pull:             p.pull,
		AllowedHostPaths: append([]string(nil), p.hostPaths...),
		AllowedImages:    append([]string(nil), p.images...),
	}
	if p.key != "" || p.identity != "" || p.identRe != "" || p.issuer != "" {
		v := &localrun.Verifier{Key: p.key, Identity: p.identity, IdentityRegexp: p.identRe, Issuer: p.issuer}
		if err := v.Validate(); err != nil {
			return nil, err
		}
		pol.Verify = v
	}
	return pol, nil
}

// checkPolicy applies the static checks to every test, naming the test.
func checkPolicy(p localrun.Plan, pol *localrun.Policy) error {
	for _, t := range p.Tests {
		spec, err := localrun.Translate(p, t)
		if err != nil {
			continue // Translate's own error is reported where the test runs
		}
		if err := pol.Check(spec); err != nil {
			return fmt.Errorf("test %s: %w", t.Name, err)
		}
	}
	return nil
}

// verifyPolicy is checkPolicy plus signature verification of every image.
func verifyPolicy(ctx context.Context, p localrun.Plan, pol *localrun.Policy) error {
	for _, t := range p.Tests {
		spec, err := localrun.Translate(p, t)
		if err != nil {
			continue
		}
		if _, err := pol.Apply(ctx, spec); err != nil {
			return fmt.Errorf("test %s: %w", t.Name, err)
		}
	}
	return nil
}

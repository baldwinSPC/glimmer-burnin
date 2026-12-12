// Package identity builds every label, annotation and taint key this project
// writes or reads on Kubernetes objects, from one install-time setting: the
// label domain.
//
// With the default domain, glimmer.ai, the keys are exactly what they have
// always been:
//
//	Key("cordon-owner")    burnin.glimmer.ai/cordon-owner   this project's own keys
//	NodeLabel("hw-class")  glimmer.ai/hw-class              platform labels it reads
//
// A downstream distribution that installs the platform under its own domain sets
// the domain once (the operator's --label-domain flag, the chart's labelDomain
// value, the CLI's BURNIN_LABEL_DOMAIN) and every key follows it.
//
// WHAT DOES NOT FOLLOW THE DOMAIN. The API group burnin.glimmer.ai is compiled
// into the CRDs, the RBAC rules and every stored object's apiVersion; an
// apiserver cannot serve one CRD under two groups, so it is fixed (APIGroup).
// So is everything named after the group rather than placed on someone else's
// object: finalizers on this project's own kinds, the leader-election Lease,
// field-index names, and the schema identifiers of files it writes.
//
// The domain is set once, at start-up, before any controller runs. Keys are
// built at call time, never cached in a package-level variable, so nothing
// computed before the flag is parsed can carry the default by accident.
package identity

import (
	"fmt"
	"strings"
	"sync/atomic"

	"k8s.io/apimachinery/pkg/util/validation"
)

// DefaultDomain is the label domain of every existing install.
const DefaultDomain = "glimmer.ai"

// APIGroup is the API group of every CRD this project serves. It does not
// follow the label domain: see the package comment.
const APIGroup = "burnin.glimmer.ai"

// ownSubdomain is the label under the domain that this project's own keys sit
// in, so its keys never collide with the platform's.
const ownSubdomain = "burnin"

var domain atomic.Pointer[string]

// Domain is the configured label domain.
func Domain() string {
	if d := domain.Load(); d != nil {
		return *d
	}
	return DefaultDomain
}

// SetDomain sets the label domain. It is called once, at start-up; an empty
// string restores the default. A domain that cannot prefix a Kubernetes label
// key is refused, so a typo fails the process at start rather than at the
// first patch the apiserver rejects.
func SetDomain(d string) error {
	if d == "" {
		d = DefaultDomain
	}
	if err := ValidateDomain(d); err != nil {
		return err
	}
	domain.Store(&d)
	return nil
}

// ValidateDomain reports why d cannot be the label domain, or nil.
func ValidateDomain(d string) error {
	if d != strings.ToLower(d) {
		return fmt.Errorf("label domain %q: must be lower case", d)
	}
	// The longest prefix built from it is the own-key prefix.
	own := OwnDomain(d)
	if errs := validation.IsDNS1123Subdomain(own); len(errs) > 0 {
		return fmt.Errorf("label domain %q: %s is not a valid label-key prefix: %s", d, own, strings.Join(errs, "; "))
	}
	if !strings.Contains(d, ".") {
		return fmt.Errorf("label domain %q: must be a DNS name with at least one dot, like %s", d, DefaultDomain)
	}
	return nil
}

// OwnDomain is the prefix this project's own keys sit under for domain d:
// burnin.<d>.
func OwnDomain(d string) string { return ownSubdomain + "." + d }

// Key is this project's own key called name: burnin.<domain>/<name>. Every
// label, annotation and taint key this project owns is built here.
func Key(name string) string { return qualify(OwnDomain(Domain()), name) }

// NodeLabel is a platform node label this project reads but does not own:
// <domain>/<name>, e.g. glimmer.ai/hw-class.
func NodeLabel(name string) string { return qualify(Domain(), name) }

// IsOwnDomain reports whether a key's domain (the part before "/") is this
// project's own, or a subdomain of it.
func IsOwnDomain(keyDomain string) bool {
	own := OwnDomain(Domain())
	return keyDomain == own || strings.HasSuffix(keyDomain, "."+own)
}

// IsPlatformDomain reports whether a key's domain is the configured label
// domain or any subdomain of it, this project's own included.
func IsPlatformDomain(keyDomain string) bool {
	d := Domain()
	return keyDomain == d || strings.HasSuffix(keyDomain, "."+d)
}

func qualify(prefix, name string) string { return prefix + "/" + name }

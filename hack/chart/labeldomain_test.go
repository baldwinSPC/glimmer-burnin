package chart

import (
	"regexp"
	"strings"
	"testing"
)

// labelDomain reaches the operator as --label-domain and rewrites the keys the
// admission policies read, and its default leaves an existing install's keys
// as they are. A value the deployment did not pass would leave the operator on
// the default domain while the policies read another.
func TestLabelDomainIsWiredThrough(t *testing.T) {
	values := read(t, "deploy/charts/glimmer-burnin/values.yaml")
	if !regexp.MustCompile(`(?m)^labelDomain: glimmer\.ai$`).MatchString(values) {
		t.Error("values.yaml must default labelDomain to glimmer.ai, so an existing install keeps every key")
	}
	dep := read(t, "deploy/charts/glimmer-burnin/templates/deployment.yaml")
	if !strings.Contains(dep, "- --label-domain={{ .Values.labelDomain }}\n") {
		t.Error("templates/deployment.yaml must pass --label-domain={{ .Values.labelDomain }}")
	}
	tmpl := read(t, "deploy/charts/glimmer-burnin/templates/admissionpolicies.yaml")
	if !strings.Contains(tmpl, `.Files.Get "admission/policies.yaml" | replace "burnin.glimmer.ai/" (printf "burnin.%s/" .Values.labelDomain)`) {
		t.Error("templates/admissionpolicies.yaml must rewrite the policies' burnin.glimmer.ai/ keys to labelDomain")
	}
	// The rewrite matches "burnin.glimmer.ai/" only: a policy line that names
	// the API group with a slash after it (an apiVersion) would be rewritten
	// too, and the policy would stop matching the CRDs.
	policies := read(t, "deploy/charts/glimmer-burnin/admission/policies.yaml")
	if regexp.MustCompile(`burnin\.glimmer\.ai/v1`).MatchString(policies) {
		t.Error("admission/policies.yaml names burnin.glimmer.ai/v1...; the labelDomain rewrite would break it")
	}
}

// Package v1beta1 is the beta version of the Glimmer Burn-In Operator API.
//
// v1beta1 has EXACTLY the schema of v1alpha1, and that is a decision, not an
// unfinished copy. docs/api-versioning.md has the whole argument; in short:
//
//   - The operator has no webhooks and the chart promises to stay that way, so
//     the apiserver converts between the two versions with strategy None — it
//     rewrites apiVersion and nothing else, and prunes whatever the target
//     version's schema does not know. Two versions with different fields would
//     therefore lose data on every cross-version write.
//   - Every type below the root kinds is a Go ALIAS of its v1alpha1 type, so the
//     two schemas are the same by construction. api/v1beta1/schema_test.go
//     checks the generated CRDs say so too, and conversion_test.go round-trips
//     fuzzed objects of every kind through both versions.
//
// The first change that makes v1beta1 differ from v1alpha1 must replace these
// aliases with copies AND decide how the two versions convert. The policy says
// what that decision has to cover.
//
// v1alpha1 remains the STORAGE version, so a cluster can still roll back to a
// release that only knows v1alpha1.
//
// +kubebuilder:object:generate=true
// +groupName=burnin.glimmer.ai
package v1beta1

import (
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/scheme"

	"github.com/baldwinSPC/glimmer-burnin/pkg/identity"
)

var (
	// GroupVersion is the group/version used to register these objects.
	GroupVersion = schema.GroupVersion{Group: identity.APIGroup, Version: "v1beta1"}

	// SchemeBuilder registers the API types with a runtime.Scheme.
	SchemeBuilder = &scheme.Builder{GroupVersion: GroupVersion}

	// AddToScheme adds the types in this group-version to the given scheme.
	AddToScheme = SchemeBuilder.AddToScheme
)

func init() {
	SchemeBuilder.Register(
		&BurnInTest{}, &BurnInTestList{},
		&BurnInProfile{}, &BurnInProfileList{},
		&BurnInRun{}, &BurnInRunList{},
		&BurnInSchedule{}, &BurnInScheduleList{},
		&NodeFingerprint{}, &NodeFingerprintList{},
		&BurnInSink{}, &BurnInSinkList{},
		&BurnInResult{}, &BurnInResultList{},
		&BurnInBaseline{}, &BurnInBaselineList{},
		&BurnInFacilityCeiling{}, &BurnInFacilityCeilingList{},
		&BurnInPolicy{}, &BurnInPolicyList{},
	)
}

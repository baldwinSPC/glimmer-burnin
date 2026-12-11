package v1alpha1

import (
	"errors"
	"fmt"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/baldwinSPC/glimmer-burnin/pkg/modelbaseline"
)

// BurnInBaselineSpec holds one revision of one per-model library entry
// (pkg/modelbaseline, #699) exactly as `burnin library build` wrote it.
//
// The entry is carried as its file's BYTES, not re-expressed as CRD fields: a
// CRD carries no float, so a structured copy would hold every number as a
// string and the round trip would be one more place two copies could disagree.
// The digest is over those bytes. Key, Revision and InputDigest repeat what the
// entry says so `kubectl get` can show them; the operator refuses an object
// where they disagree with the entry, or where the digest does not match.
type BurnInBaselineSpec struct {
	// Key is the entry's signature key.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	Key string `json:"key"`
	// Revision is the entry's revision in its library.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Minimum=1
	Revision int32 `json:"revision"`
	// InputDigest is the entry's digest over its source envelopes.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Pattern=`^[0-9a-f]{64}$`
	InputDigest string `json:"inputDigest"`
	// ContentDigest is the SHA-256 of Entry's bytes.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Pattern=`^[0-9a-f]{64}$`
	ContentDigest string `json:"contentDigest"`
	// Entry is the library file, verbatim (JSON).
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=2
	Entry string `json:"entry"`
}

// +kubebuilder:object:root=true
// +kubebuilder:storageversion
// +kubebuilder:resource:shortName=bib,categories=burnin
// +kubebuilder:printcolumn:name="Key",type=string,JSONPath=`.spec.key`
// +kubebuilder:printcolumn:name="Revision",type=integer,JSONPath=`.spec.revision`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// BurnInBaseline is what one hardware model normally measures, built from
// sealed results with provenance (#699). A threshold reads it through
// fromBaseline when a run's plan is pinned; it is never read again by that run.
type BurnInBaseline struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              BurnInBaselineSpec `json:"spec,omitempty"`
}

// +kubebuilder:object:root=true

// BurnInBaselineList contains a list of BurnInBaseline.
type BurnInBaselineList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []BurnInBaseline `json:"items"`
}

// NewBurnInBaseline wraps an entry file's bytes, as `burnin library crd`
// emits it. The object is named by the entry's key.
func NewBurnInBaseline(namespace string, data []byte) (*BurnInBaseline, error) {
	e, err := modelbaseline.DecodeEntry(data)
	if err != nil {
		return nil, err
	}
	return &BurnInBaseline{
		TypeMeta:   metav1.TypeMeta{APIVersion: GroupVersion.String(), Kind: "BurnInBaseline"},
		ObjectMeta: metav1.ObjectMeta{Name: e.Key, Namespace: namespace},
		Spec: BurnInBaselineSpec{
			Key: e.Key, Revision: int32(e.Revision), InputDigest: e.InputDigest,
			ContentDigest: modelbaseline.ContentDigest(data), Entry: string(data),
		},
	}, nil
}

// LibraryEntry decodes and verifies the entry the object holds. It refuses an
// entry whose bytes do not match ContentDigest, or whose key, revision or input
// digest disagree with the spec's own copies: a baseline that cannot show it is
// the one that was built is not evidence.
func (b *BurnInBaseline) LibraryEntry() (*modelbaseline.Entry, error) {
	data := []byte(b.Spec.Entry)
	if got := modelbaseline.ContentDigest(data); got != b.Spec.ContentDigest {
		return nil, errors.New("spec.entry does not match spec.contentDigest; the entry was edited after it was built")
	}
	e, err := modelbaseline.DecodeEntry(data)
	if err != nil {
		return nil, fmt.Errorf("spec.entry: %w", err)
	}
	switch {
	case e.Key != b.Spec.Key:
		return nil, fmt.Errorf("spec.key %q is not the entry's key %q", b.Spec.Key, e.Key)
	case int32(e.Revision) != b.Spec.Revision:
		return nil, fmt.Errorf("spec.revision %d is not the entry's revision %d", b.Spec.Revision, e.Revision)
	case e.InputDigest != b.Spec.InputDigest:
		return nil, errors.New("spec.inputDigest is not the entry's input digest")
	}
	return e, nil
}

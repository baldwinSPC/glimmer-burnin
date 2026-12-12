package main

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

// `burnin release` only REQUESTS the release, on held nodes only: the operator
// is the one implementation of undoing a hold.
func TestReleaseRequestsOnlyOnHeldNodes(t *testing.T) {
	held := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "held", Annotations: map[string]string{
		burninv1alpha1.AnnotationFailureHoldKey(): `{"run":"ns/r/u","action":"KeepCordoned","priorUnschedulable":false}`,
	}}, Spec: corev1.NodeSpec{Unschedulable: true}}
	free := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "free"}}
	c := fake.NewClientBuilder().WithObjects(held, free).Build()

	var out bytes.Buffer
	if err := requestRelease(context.Background(), c, &out, time.Unix(0, 0), []string{"held", "free"}); err != nil {
		t.Fatal(err)
	}
	var n corev1.Node
	_ = c.Get(context.Background(), types.NamespacedName{Name: "held"}, &n)
	if n.Annotations[burninv1alpha1.AnnotationReleaseHoldKey()] == "" || !n.Spec.Unschedulable {
		t.Errorf("held node: annotations=%v unschedulable=%t; want a release request and nothing else changed",
			n.Annotations, n.Spec.Unschedulable)
	}
	_ = c.Get(context.Background(), types.NamespacedName{Name: "free"}, &n)
	if _, ok := n.Annotations[burninv1alpha1.AnnotationReleaseHoldKey()]; ok {
		t.Error("a node with no hold was annotated")
	}
	if !strings.Contains(out.String(), "free: no failure hold") {
		t.Errorf("output = %q", out.String())
	}
}

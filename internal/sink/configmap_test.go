package sink

import (
	"context"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
)

func newFakeClient(objs ...client.Object) client.Client {
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()
}

func TestConfigMapCreatesWhenAbsent(t *testing.T) {
	c := newFakeClient()
	cm := &ConfigMap{Client: c, Namespace: "burnin", Name: "results"}
	env := testEnvelope()

	if err := cm.Deliver(context.Background(), env); err != nil {
		t.Fatalf("Deliver: %v", err)
	}

	var got corev1.ConfigMap
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "burnin", Name: "results"}, &got); err != nil {
		t.Fatalf("Get: %v", err)
	}
	if _, ok := got.Data[env.DeliveryID]; !ok {
		t.Errorf("envelope not stored under its DeliveryID; keys: %v", keysOf(got.Data))
	}
}

// Storing under DeliveryID is what makes this sink idempotent: a redelivery
// must overwrite the same key, not accumulate duplicates.
func TestConfigMapRedeliveryIsIdempotent(t *testing.T) {
	c := newFakeClient()
	cm := &ConfigMap{Client: c, Namespace: "burnin", Name: "results"}
	env := testEnvelope()

	for i := 0; i < 3; i++ {
		if err := cm.Deliver(context.Background(), env); err != nil {
			t.Fatalf("Deliver #%d: %v", i+1, err)
		}
	}

	var got corev1.ConfigMap
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "burnin", Name: "results"}, &got); err != nil {
		t.Fatalf("Get: %v", err)
	}
	if len(got.Data) != 1 {
		t.Errorf("three redeliveries produced %d entries, want 1: %v", len(got.Data), keysOf(got.Data))
	}
}

func TestConfigMapKeepsDistinctDeliveries(t *testing.T) {
	c := newFakeClient()
	cm := &ConfigMap{Client: c, Namespace: "burnin", Name: "results"}

	first := testEnvelope()
	second := testEnvelope()
	second.Reason = contract.ReasonTestCompleted
	second.DeliveryID = contract.NewDeliveryID("uid-1", contract.ReasonTestCompleted, "fp4")

	for _, e := range []*contract.Envelope{first, second} {
		if err := cm.Deliver(context.Background(), e); err != nil {
			t.Fatalf("Deliver: %v", err)
		}
	}

	var got corev1.ConfigMap
	_ = c.Get(context.Background(), types.NamespacedName{Namespace: "burnin", Name: "results"}, &got)
	if len(got.Data) != 2 {
		t.Errorf("two distinct deliveries produced %d entries, want 2: %v", len(got.Data), keysOf(got.Data))
	}
}

// Silently dropping a verdict to stay under the size limit would be worse than
// failing: the run would look delivered when it was not.
func TestConfigMapRefusesToExceedSizeLimit(t *testing.T) {
	big := strings.Repeat("x", maxConfigMapBytes)
	existing := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: "burnin", Name: "results"},
		Data:       map[string]string{"old": big},
	}
	c := newFakeClient(existing)
	cm := &ConfigMap{Client: c, Namespace: "burnin", Name: "results"}

	err := cm.Deliver(context.Background(), testEnvelope())
	if err == nil {
		t.Fatal("Deliver = nil, want an error when the ConfigMap would exceed the limit")
	}
	if !IsPermanent(err) {
		t.Errorf("size overflow should be permanent, not retried forever: %v", err)
	}
}

func keysOf(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

func checkpointEnvelope(uid string, seq int, pad int) *contract.Envelope {
	e := testEnvelope()
	e.Reason = contract.ReasonCheckpoint
	e.Run.UID = uid
	e.CheckpointSequence = seq
	e.DeliveryID = contract.NewDeliveryID(uid, contract.ReasonCheckpoint, CheckpointKey(seq))
	e.Phase = "Running"
	e.Run.Profile = strings.Repeat("p", pad)
	return e
}

func getData(t *testing.T, c client.Client) map[string]string {
	t.Helper()
	var got corev1.ConfigMap
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "burnin", Name: "results"}, &got); err != nil {
		t.Fatalf("Get: %v", err)
	}
	return got.Data
}

func TestConfigMapCheckpointsShareOneKeyPerRun(t *testing.T) {
	c := newFakeClient()
	cm := &ConfigMap{Client: c, Namespace: "burnin", Name: "results"}
	for seq := 1; seq <= 50; seq++ {
		if err := cm.Deliver(context.Background(), checkpointEnvelope("uid-1", seq, 10)); err != nil {
			t.Fatalf("Deliver #%d: %v", seq, err)
		}
	}
	data := getData(t, c)
	if len(data) != 1 {
		t.Fatalf("50 checkpoints produced %d entries, want 1: %v", len(data), keysOf(data))
	}
	if !strings.Contains(data["checkpoint-uid-1"], `"checkpointSequence":50`) {
		t.Errorf("latest checkpoint not stored: %s", data["checkpoint-uid-1"])
	}
}

func TestConfigMapStaleCheckpointDoesNotReplaceNewer(t *testing.T) {
	c := newFakeClient()
	cm := &ConfigMap{Client: c, Namespace: "burnin", Name: "results"}
	for _, seq := range []int{5, 3} {
		if err := cm.Deliver(context.Background(), checkpointEnvelope("uid-1", seq, 10)); err != nil {
			t.Fatalf("Deliver: %v", err)
		}
	}
	if !strings.Contains(getData(t, c)["checkpoint-uid-1"], `"checkpointSequence":5`) {
		t.Error("an older checkpoint replaced a newer one")
	}
}

// The verdict must land even when checkpoints fill the object, and only
// checkpoints may be sacrificed for it.
func TestConfigMapTerminalDeliveryEvictsCheckpoints(t *testing.T) {
	half := maxConfigMapBytes/2 - 1000
	existing := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: "burnin", Name: "results"},
		Data: map[string]string{
			"checkpoint-uid-1": strings.Repeat("x", half),
			"checkpoint-uid-2": strings.Repeat("y", half),
			"keepme":           strings.Repeat("z", 5000),
		},
	}
	c := newFakeClient(existing)
	cm := &ConfigMap{Client: c, Namespace: "burnin", Name: "results"}
	env := testEnvelope()
	env.Run.Profile = strings.Repeat("p", 20000)

	if err := cm.Deliver(context.Background(), env); err != nil {
		t.Fatalf("terminal Deliver: %v", err)
	}
	data := getData(t, c)
	if _, ok := data[env.DeliveryID]; !ok {
		t.Fatalf("terminal envelope missing: %v", keysOf(data))
	}
	if _, ok := data["keepme"]; !ok {
		t.Error("a non-checkpoint entry was evicted")
	}
	if dataSize(data) > maxConfigMapBytes {
		t.Errorf("object is %d bytes, over the limit", dataSize(data))
	}
	if len(data) >= 4 {
		t.Errorf("no checkpoint was evicted: %v", keysOf(data))
	}

	// Idempotent by DeliveryID: redelivery changes nothing.
	if err := cm.Deliver(context.Background(), env); err != nil {
		t.Fatalf("redelivery: %v", err)
	}
	if got := getData(t, c); len(got) != len(data) {
		t.Errorf("redelivery changed entry count %d -> %d", len(data), len(got))
	}
}

func TestConfigMapCheckpointNeverEvictsVerdicts(t *testing.T) {
	existing := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: "burnin", Name: "results"},
		Data:       map[string]string{"verdict": strings.Repeat("v", maxConfigMapBytes-100)},
	}
	c := newFakeClient(existing)
	cm := &ConfigMap{Client: c, Namespace: "burnin", Name: "results"}
	err := cm.Deliver(context.Background(), checkpointEnvelope("uid-1", 1, 10))
	if err == nil || !IsPermanent(err) {
		t.Fatalf("want permanent error, got %v", err)
	}
	if _, ok := getData(t, c)["verdict"]; !ok {
		t.Error("verdict entry was evicted for a checkpoint")
	}
}

// A verdict too big for an empty object must fail permanently on create too,
// rather than being handed to an apiserver that rejects it forever.
func TestConfigMapOversizedFirstWriteIsPermanent(t *testing.T) {
	cm := &ConfigMap{Client: newFakeClient(), Namespace: "burnin", Name: "results"}
	env := testEnvelope()
	env.Run.Profile = strings.Repeat("p", maxConfigMapBytes)
	if err := cm.Deliver(context.Background(), env); err == nil || !IsPermanent(err) {
		t.Fatalf("want permanent error, got %v", err)
	}
}

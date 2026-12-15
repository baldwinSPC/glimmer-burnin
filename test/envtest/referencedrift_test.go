package envtest

import (
	"fmt"
	"strconv"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

// Per-device reference drift (#763) against a real apiserver, through the
// operator's shipped service account: a four-segment soak on a four-GPU node
// alternating two seeds, in which device 2 starts computing a different answer
// from segment 2 on. Each pod prints what a soak runner would, from the env the
// operator gave it: its seed, the node digest it was carried, and each
// device's own digest. The node-level gate fails the soak, and the persisted
// result names device 2.
func TestPerDeviceReferenceDriftNamesTheDevice(t *testing.T) {
	ns := newNamespace(t)
	node := nodeName(t, "refdrift")
	newNode(t, node)
	// The apiserver taints a new Node not-ready, and a soak pauses between
	// segments on a node that carries it; envtest has no lifecycle
	// controller to lift it.
	clearLifecycleTaints(t, node)
	create(t,
		customTest(ns, "soak", func(bt *burninv1alpha1.BurnInTest) {
			bt.Spec.DurationSeconds = 1200
			bt.Spec.Soak = &burninv1alpha1.SoakSpec{SegmentSeconds: 300}
			bt.Spec.Thresholds = []burninv1alpha1.Threshold{
				{Metric: "referenceDrift", Comparison: burninv1alpha1.EQ, Value: "0"},
				{Metric: "referenceChecked", Comparison: burninv1alpha1.GTE, Value: "2"},
			}
		}),
		profile(ns, "soak", nil, burninv1alpha1.ProfileTest{TestRef: "soak"}),
		runFor(ns, "run", "soak", []string{node}, nil),
	)

	envOf := func(pod *corev1.Pod) map[string]string {
		m := map[string]string{}
		for _, c := range pod.Spec.Containers {
			for _, e := range c.Env {
				m[e.Name] = e.Value
			}
		}
		return m
	}
	carried := 0
	segment := func(pod *corev1.Pod) string {
		env := envOf(pod)
		seed, err := strconv.ParseUint(env["BURNIN_SOAK_SEGMENT_SEED"], 10, 32)
		if err != nil {
			// Every segment's pod gets a seed, the first one included: a
			// segment without one runs operands no later segment repeats.
			t.Errorf("pod %s has no BURNIN_SOAK_SEGMENT_SEED", pod.Name)
			return "elapsedS=300\n"
		}
		prior, hasPrior := env["BURNIN_SOAK_REFERENCE_DIGEST"]
		var devs []string
		node := uint64(0)
		for idx := uint64(0); idx < 4; idx++ {
			d := seed*10 + idx
			// Device 2 goes bad once there is an earlier segment to compare
			// with: segments 2 and 3.
			if idx == 2 && hasPrior {
				d += 5
			}
			devs = append(devs, fmt.Sprintf("%d:%d", idx, d))
			node = node*31 + d
		}
		node &= 1<<52 - 1
		out := fmt.Sprintf("elapsedS=300\nreferenceSeed=%d\nreferenceDigest=%d\nreferenceDeviceDigests=%s\n",
			seed, node, strings.Join(devs, ","))
		if hasPrior {
			carried++
			drift := 0
			if prior != strconv.FormatUint(node, 10) {
				drift = 1
			}
			out += fmt.Sprintf("referenceChecked=1\nreferenceDrift=%d\n", drift)
		}
		return out
	}

	d := newDriver(t, ns)
	d.reconcilerOver(asShippedServiceAccount(t))
	d.script("soak", script{stdoutFor: segment})
	run := d.run("run", 80)

	if run.Status.Phase != burninv1alpha1.RunFailed {
		t.Fatalf("phase = %s, want Failed on referenceDrift: %s", run.Status.Phase, summarise(run))
	}
	res := resultFor(run, "soak", node)
	if res == nil {
		t.Fatalf("no result for the soak: %s", summarise(run))
	}
	if carried == 0 {
		t.Fatal("no segment's pod was carried a node digest: the per-device comparison had nothing beside it")
	}
	agg := res.AggregatedMetrics
	for k, want := range map[string]string{
		"referenceDrift":                 "2",
		"referenceChecked":               "2",
		"referenceDriftDevices":          "0:0,1:0,2:2,3:0",
		"referenceDriftWorstDeviceIndex": "2",
	} {
		if agg[k] != want {
			t.Errorf("persisted aggregate %s = %q, want %q (aggregate %v)", k, agg[k], want, agg)
		}
	}
	if res.SegmentsCompleted != 4 {
		t.Errorf("segments completed = %d, want 4", res.SegmentsCompleted)
	}
}

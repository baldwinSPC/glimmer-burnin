package controller

import (
	"strings"
	"testing"

	"github.com/baldwinSPC/glimmer-burnin/pkg/identity"
)

// The controller's own keys, by their default value. With no domain
// configured they must be byte-identical to the constants they replaced, or an
// upgrade orphans every pod, annotation and cordon an older operator wrote.
func controllerKeys() map[string]func() string {
	return map[string]func() string{
		"burnin.glimmer.ai/run":                         labelRun,
		"burnin.glimmer.ai/test":                        labelTest,
		"burnin.glimmer.ai/node":                        labelNode,
		"burnin.glimmer.ai/attempt":                     labelAttempt,
		"burnin.glimmer.ai/pair-role":                   labelPairRole,
		"burnin.glimmer.ai/rank":                        labelRank,
		"burnin.glimmer.ai/pod-name-scheme":             podNameSchemeAnnotation,
		"burnin.glimmer.ai/plan":                        planAnnotation,
		"burnin.glimmer.ai/pending-terminal-delivery":   pendingDeliveryAnnotation,
		"burnin.glimmer.ai/pending-checkpoint-delivery": pendingCheckpointAnnotation,
		"burnin.glimmer.ai/cancelling":                  cancellingAnnotation,
		"burnin.glimmer.ai/terminating":                 terminatingAnnotation,
		"burnin.glimmer.ai/node-power-watts":            nodePowerAnnotation,
		"burnin.glimmer.ai/cycle-step":                  labelCycleStep,
		"burnin.glimmer.ai/out-of-band":                 labelOutOfBand,
		"burnin.glimmer.ai/schedule":                    labelSchedule,
		"burnin.glimmer.ai/scheduled-at":                annotationScheduledAt,
		"burnin.glimmer.ai/power-sync":                  powerSyncAnnotation,
		"burnin.glimmer.ai/power-sync-pinned":           powerSyncPinnedAnnotation,
		"burnin.glimmer.ai/load-shaping":                loadShapingAnnotation,
		"burnin.glimmer.ai/load-shaping-pinned":         loadShapingPinnedAnnotation,
		"burnin.glimmer.ai/rack-power-budget-watts":     rackPulseBudgetAnnotation,
		"burnin.glimmer.ai/power-watts":                 rackPulseNodeWattsAnnotation,
		OwnedObjectLabel():                              labelRun,
	}
}

func TestControllerKeysDefaultUnchanged(t *testing.T) {
	for want, f := range controllerKeys() {
		if got := f(); got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}
	if powerWattsAnnotation() != "burnin.glimmer.ai/power-watts" {
		t.Errorf("powerWattsAnnotation %q", powerWattsAnnotation())
	}
}

// Under a configured domain a run's pods and the node it holds carry keys
// under that domain and none under the default one, so a downstream install
// does not leak the project's name onto its nodes, and the operator finds its
// own pods again by the label it wrote.
func TestRunWritesKeysUnderTheConfiguredDomain(t *testing.T) {
	if err := identity.SetDomain("acme.example"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = identity.SetDomain("") })

	run := newRun("run1", "acceptance", "spark-a")
	n := gb10Node("spark-a")
	// The platform writes its node labels under the same domain; the dual
	// write under glimmer.ai that a renamed platform does today is left on to
	// show which one the operator reads.
	n.Labels["acme.example/hw-class"] = "gb10-devkit"
	n.Labels["glimmer.ai/hw-class"] = "stale"
	h := newHarness(t, n, smokeTest("t"), profile("acceptance", nil, false, testRef("t")), run)
	h.reconcile("run1")
	h.reconcile("run1")

	pod := h.pods("run1")["spark-a"]
	if pod == nil {
		t.Fatal("no pod was created for spark-a: the operator cannot find its own pods under the configured domain")
	}
	if pod.Labels["burnin.acme.example/run"] != "run1" {
		t.Errorf("pod labels %v: want burnin.acme.example/run=run1", pod.Labels)
	}
	node := h.node("spark-a")
	if node.Annotations["burnin.acme.example/cordon-owner"] == "" {
		t.Errorf("node annotations %v: want a burnin.acme.example/cordon-owner stamp", node.Annotations)
	}
	fp := h.run("run1").Status.Fingerprint["spark-a"]
	if !strings.Contains(fp, "acme.example/hw-class=gb10-devkit") || strings.Contains(fp, "stale") {
		t.Errorf("fingerprint %q: want the platform label under the configured domain only", fp)
	}
	for _, m := range []map[string]string{pod.Labels, pod.Annotations, node.Labels, node.Annotations, h.run("run1").Annotations} {
		for k := range m {
			if strings.HasPrefix(k, "burnin.glimmer.ai/") {
				t.Errorf("key %q written under the default domain", k)
			}
		}
	}
}

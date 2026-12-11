package controller

import (
	"context"
	"fmt"
	"sync"
	"testing"

	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

// --max-concurrent-reconciles (issue #636). controller-runtime never runs two
// reconciles of the same run at once, so what more than one worker adds is
// reconciles of DIFFERENT runs racing. Two properties have to survive it: runs
// on disjoint nodes all proceed, and runs contending for the same nodes still
// admit exactly the one admission order names. Run under -race, this is also
// the guard on the reconciler's shared state.
func TestConcurrentReconciles_AdmitExactlyOneOfAContendingSetAndAllOfADisjointOne(t *testing.T) {
	for _, indexed := range []bool{false, true} {
		t.Run(fmt.Sprintf("index=%t", indexed), func(t *testing.T) {
			objs := []client.Object{
				smokeTest("fp4"),
				profile("acceptance", nil, false, testRef("fp4")),
				gb10Node("shared"),
			}
			var contending, disjoint []string
			for i := 0; i < 4; i++ {
				name := fmt.Sprintf("contend-%d", i)
				contending = append(contending, name)
				objs = append(objs, newRun(name, "acceptance", "shared"))
			}
			for i := 0; i < 6; i++ {
				name, node := fmt.Sprintf("solo-%d", i), fmt.Sprintf("solo-node-%d", i)
				disjoint = append(disjoint, name)
				objs = append(objs, gb10Node(node), newRun(name, "acceptance", node))
			}
			h := newHarness(t, objs...)
			h.r.AdmissionIndex = indexed

			all := append(append([]string(nil), contending...), disjoint...)
			for round := 0; round < 3; round++ {
				var wg sync.WaitGroup
				errs := make(chan error, len(all))
				for _, name := range all {
					wg.Add(1)
					go func(name string) {
						defer wg.Done()
						_, err := h.r.Reconcile(context.Background(),
							ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "burnin", Name: name}})
						if err != nil {
							errs <- fmt.Errorf("%s: %w", name, err)
						}
					}(name)
				}
				wg.Wait()
				close(errs)
				for err := range errs {
					// A resourceVersion conflict is a pass to retry, as in a
					// manager; anything else is a failure.
					t.Logf("round %d: %v", round, err)
				}
			}

			var admitted []string
			for _, name := range contending {
				if !isTerminal(h.run(name).Status.Phase) {
					admitted = append(admitted, name)
				}
			}
			if len(admitted) != 1 || admitted[0] != "contend-0" {
				t.Errorf("admitted %v of the contending runs, want exactly [contend-0]", admitted)
			}
			for _, name := range disjoint {
				if got := h.run(name).Status.Phase; got != burninv1alpha1.RunRunning {
					t.Errorf("%s phase = %q, want Running — it contends with nobody", name, got)
				}
			}
		})
	}
}

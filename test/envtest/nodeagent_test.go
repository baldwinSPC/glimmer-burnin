package envtest

import (
	"context"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/types"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/pkg/nodeagent"
	"github.com/baldwinSPC/glimmer-burnin/pkg/nodetelemetry"
)

// edacNode is a fake node for the agent's sampler: its corrected-error
// counter rises by step per sample, and it has no NVMe controller.
type edacNode struct{ n, step float64 }

func (*edacNode) Name() string { return "edac" }
func (e *edacNode) Collect(_ context.Context, _ nodetelemetry.Env, s *nodetelemetry.Sample) {
	e.n += e.step
	s.Set("edac.correctedErrors", "0", e.n)
	s.Unread("nvme.compositeTempC", "", "no NVMe controller on this node")
}

// fakeAgentWindow is what the window sidecar leaves after the node agent's
// sampler took three samples of a node whose counter rose by step each time:
// the same sampler and fold the agent runs.
func fakeAgentWindow(t *testing.T, opened time.Time, step float64) string {
	t.Helper()
	s := nodetelemetry.New(nodetelemetry.Options{Collectors: []nodetelemetry.Collector{&edacNode{step: step}}})
	w := s.Open("soak", 1, nil)
	for i := 0; i < 3; i++ {
		s.Sample(context.Background())
	}
	agg := s.Close(w)
	return string(nodeagent.EncodeTermination(nodeagent.Termination{Opened: opened, Samples: agg.Samples, Metrics: agg.Metrics}))
}

// spec.nodeAgent against a real apiserver, through the operator's own service
// account (#647).
//
// What only this tier can see: that the CRD carries spec.nodeAgent and
// defaults its socket directory; that a runner pod with a native sidecar and a
// read-only hostPath is one the apiserver accepts and the shipped ClusterRole
// lets the operator create; and that the node* metrics the sidecar leaves
// reach the verdict, so a gate on one fails a node whose window saw a fault,
// passes a clean one, and fails closed (never passes) when the agent was
// unreachable.
func TestNodeAgentWindowsReachTheVerdict(t *testing.T) {
	cases := []struct {
		name      string
		window    func(opened time.Time) string
		want      burninv1alpha1.RunPhase
		wantValue string
	}{
		{"a corrected error in the window", func(o time.Time) string { return fakeAgentWindow(t, o, 1) }, burninv1alpha1.RunFailed, "2"},
		{"a clean window", func(o time.Time) string { return fakeAgentWindow(t, o, 0) }, burninv1alpha1.RunPassed, "0"},
		{"the agent unreachable", func(time.Time) string {
			return string(nodeagent.EncodeTermination(nodeagent.Termination{
				Unavailable: "dial unix /run/glimmer-burnin/agent.sock: connect: no such file or directory"}))
		}, "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ns := newNamespace(t)
			node := nodeName(t, "agent")
			newNode(t, node)
			prof := profile(ns, "acceptance", nil, burninv1alpha1.ProfileTest{TestRef: "soak"})
			prof.Spec.NodeAgent = &burninv1alpha1.NodeAgentSpec{Image: "registry.invalid/operator:v1", SocketGroup: 2001}
			soak := customTest(ns, "soak", func(bt *burninv1alpha1.BurnInTest) {
				bt.Spec.Thresholds = []burninv1alpha1.Threshold{{Metric: "nodeEdacCorrectedErrors", Comparison: burninv1alpha1.EQ, Value: "0"}}
			})
			create(t, soak, prof, runFor(ns, "run", "acceptance", []string{node}, nil))

			var stored burninv1alpha1.BurnInProfile
			if err := admin.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: "acceptance"}, &stored); err != nil {
				t.Fatal(err)
			}
			if stored.Spec.NodeAgent == nil || stored.Spec.NodeAgent.SocketDir != "/run/glimmer-burnin" {
				t.Fatalf("spec.nodeAgent did not survive the apiserver with socketDir defaulted: %+v", stored.Spec.NodeAgent)
			}

			d := newDriver(t, ns)
			d.script("", script{stdout: "nonfiniteCount=0\nDONE\n", nodeTelemetry: tc.window(d.now)})
			d.reconcilerOver(asShippedServiceAccount(t))
			sawSidecar := false
			final := func() *burninv1alpha1.BurnInRun {
				for i := 0; i < 40; i++ {
					if _, err := d.reconcile("run"); err != nil {
						t.Fatalf("reconcile %d: %v%s", i, err, forbiddenHint(err))
					}
					for _, p := range d.pods("run") {
						for _, ic := range p.Spec.InitContainers {
							if ic.Name == "node-telemetry" {
								sawSidecar = true
							}
						}
					}
					if run := getRun(t, ns, "run"); isTerminalPhase(run.Status.Phase) {
						return run
					}
					d.playKubelet("run")
				}
				t.Fatalf("run did not finish: %s", summarise(getRun(t, ns, "run")))
				return nil
			}()
			if !sawSidecar {
				t.Fatal("no runner pod carried the window sidecar")
			}
			res := resultFor(final, "soak", node)
			if res == nil {
				t.Fatalf("no result: %s", summarise(final))
			}
			if tc.want != "" {
				if final.Status.Phase != tc.want {
					t.Fatalf("phase = %s, want %s: %s", final.Status.Phase, tc.want, summarise(final))
				}
				if got := res.Metrics["nodeEdacCorrectedErrors"]; got != tc.wantValue {
					t.Errorf("nodeEdacCorrectedErrors = %q, want %q", got, tc.wantValue)
				}
				if _, ok := res.Metrics["nodeNvmeTempC"]; ok {
					t.Error("a field the node could not read reached the result as a value")
				}
				return
			}
			// Unreachable: omitted, never zero, and the gate does not pass.
			if final.Status.Phase == burninv1alpha1.RunPassed {
				t.Fatalf("a run passed a node* gate with the agent unreachable: %s", summarise(final))
			}
			if v, ok := res.Metrics["nodeEdacCorrectedErrors"]; ok {
				t.Errorf("nodeEdacCorrectedErrors = %q with no agent; want it omitted", v)
			}
		})
	}
}

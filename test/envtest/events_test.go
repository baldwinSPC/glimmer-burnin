package envtest

import (
	"context"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/kubernetes"
	typedcorev1 "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

// The run's Events, written through a real recorder to a real apiserver.
//
// The unit suite asserts WHICH Events a pass emits against a fake recorder. What
// only the apiserver can say is that the Events it receives are valid objects
// (involvedObject, namespace, reason and message all pass validation) and are
// readable the way an operator reads them: `kubectl get events` for the run.
func TestARunNarratesItselfAsEvents(t *testing.T) {
	ns := newNamespace(t)
	a := nodeName(t, "events-a")
	newNode(t, a)

	create(t,
		customTest(ns, "smoke", nil),
		profile(ns, "acceptance", nil, burninv1alpha1.ProfileTest{TestRef: "smoke"}),
		runFor(ns, "run", "acceptance", []string{a}, nil),
	)

	clientset, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	broadcaster := record.NewBroadcaster()
	broadcaster.StartRecordingToSink(&typedcorev1.EventSinkImpl{Interface: clientset.CoreV1().Events("")})
	defer broadcaster.Shutdown()

	d := newDriver(t, ns)
	d.script("", script{stdout: "miscompares=0\n"})
	d.reconcilerOver(admin)
	d.r.Events = broadcaster.NewRecorder(scheme, corev1.EventSource{Component: "burnin-operator"})

	run := d.run("run", 40)
	if run.Status.Phase != burninv1alpha1.RunPassed {
		t.Fatalf("phase = %q, want Passed: %s", run.Status.Phase, summarise(run))
	}

	want := []string{"RunStarted", "NodeCordoned", "TestPassed", "NodeReleased", "RunPassed"}
	deadline := time.Now().Add(15 * time.Second)
	var got []string
	for {
		got = eventReasonsFor(t, ns, "run")
		missing := ""
		for _, w := range want {
			if !contains(got, w) {
				missing = w
				break
			}
		}
		if missing == "" {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("Events for the run never included %s; got %s", missing, strings.Join(got, ", "))
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func eventReasonsFor(t *testing.T, ns, runName string) []string {
	t.Helper()
	var list corev1.EventList
	if err := admin.List(context.Background(), &list, client.InNamespace(ns)); err != nil {
		t.Fatalf("list events: %v", err)
	}
	var out []string
	for _, e := range list.Items {
		if e.InvolvedObject.Kind == "BurnInRun" && e.InvolvedObject.Name == runName {
			out = append(out, e.Reason)
		}
	}
	return out
}

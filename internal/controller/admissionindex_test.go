package controller

import (
	"context"
	"slices"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

// Admission through the cache index (--admission-index, issue #636).
//
// The rules are admission.go's and the tests in contention_test.go state them;
// these drive the same scenarios down the indexed path, plus the two things
// only that path can get wrong: deciding on a cached copy, and listing what it
// was meant to stop listing.

// indexed turns the index path on for a harness's reconciler.
func (h *harness) indexed() *harness {
	h.r.AdmissionIndex = true
	return h
}

func TestAdmissionIndex_ASecondRunIsRefusedWhileTheFirstHoldsTheNodes(t *testing.T) {
	h := newHarness(t,
		gb10Node("spark-85a9"),
		smokeTest("fp4"),
		profile("acceptance", nil, false, testRef("fp4")),
		newRun("run1", "acceptance", "spark-85a9"),
		newRun("run2", "acceptance", "spark-85a9"),
	).indexed()

	h.reconcile("run1")
	h.reconcile("run1")
	h.reconcile("run2")
	h.assertRefusedForBusyTargets("run2", "run1")
}

func TestAdmissionIndex_ConcurrentRunsAdmitExactlyOneAndAlwaysTheSameOne(t *testing.T) {
	h := newHarness(t,
		gb10Node("spark-85a9"), gb10Node("spark-043a"),
		smokeTest("fp4"),
		profile("acceptance", nil, false, testRef("fp4")),
		newRun("burnin-a", "acceptance", "spark-85a9", "spark-043a"),
		newRun("burnin-b", "acceptance", "spark-85a9", "spark-043a"),
		newRun("burnin-c", "acceptance", "spark-85a9", "spark-043a"),
	).indexed()

	// None has pinned, so every one of them is found under unpinnedRunKey.
	for _, name := range []string{"burnin-c", "burnin-b", "burnin-a"} {
		h.reconcile(name)
	}
	var admitted []string
	for _, name := range []string{"burnin-a", "burnin-b", "burnin-c"} {
		if !isTerminal(h.run(name).Status.Phase) {
			admitted = append(admitted, name)
		}
	}
	if len(admitted) != 1 || admitted[0] != "burnin-a" {
		t.Fatalf("admitted %v, want exactly [burnin-a]", admitted)
	}
	h.assertRefusedForBusyTargets("burnin-b", "burnin-a")
	h.assertRefusedForBusyTargets("burnin-c", "burnin-a")
}

func TestAdmissionIndex_RunsOnDisjointNodesBothAdmit(t *testing.T) {
	h := newHarness(t,
		gb10Node("spark-85a9"), gb10Node("spark-043a"),
		smokeTest("fp4"),
		profile("acceptance", nil, false, testRef("fp4")),
		newRun("run1", "acceptance", "spark-85a9"),
		newRun("run2", "acceptance", "spark-043a"),
	).indexed()

	for i := 0; i < 2; i++ {
		h.reconcile("run1")
		h.reconcile("run2")
	}
	for _, name := range []string{"run1", "run2"} {
		if got := h.run(name).Status.Phase; got != burninv1alpha1.RunRunning {
			t.Fatalf("%s phase = %q, want Running", name, got)
		}
	}
}

// The index is read from a cache, and a cache can still list a run that has
// since let its nodes go. Admission must decide on the apiserver's copy, so a
// finished run seen through a stale cache never blocks the next one.
func TestAdmissionIndex_AStaleCachedHolderIsReReadBeforeItRefusesAnything(t *testing.T) {
	h := newHarness(t,
		gb10Node("spark-85a9"),
		smokeTest("fp4"),
		profile("acceptance", nil, false, testRef("fp4")),
		newRun("run1", "acceptance", "spark-85a9"),
		withCreation(newRun("run2", "acceptance", "spark-85a9"), time.Unix(1750000000, 0).UTC()),
	).indexed()

	h.reconcile("run1")
	h.reconcile("run1")
	holding := h.run("run1") // what an informer that stops here keeps listing

	h.finishPod(h.pods("run1")["spark-85a9"], 0, fp4Stdout, "Completed")
	h.reconcileUntilSettled("run1")
	if got := h.run("run1"); got.Status.Phase != burninv1alpha1.RunPassed ||
		controllerutil.ContainsFinalizer(got, burninv1alpha1.FinalizerCordonCleanup) {
		t.Fatalf("setup: run1 is %q and still finalized, want Passed and released", got.Status.Phase)
	}

	stale := &staleRunIndex{Client: h.c, snapshot: holding}
	h.r.Client, h.r.APIReader = stale, h.c
	h.reconcile("run2")
	h.reconcile("run2")
	if !stale.served {
		t.Fatal("setup: the stale cache never offered run1 as a candidate, so nothing was tested")
	}
	if got := h.run("run2").Status.Phase; got != burninv1alpha1.RunRunning {
		t.Fatalf("run2 phase = %q, want Running — admission refused on a cached copy of a run that "+
			"had already released the node", got)
	}
}

// An informer delivers runs in the order they were created, so the one run a
// cache can be missing at admission is a NEWER one that has not started — and
// it loses to this run anyway. When it is reconciled in turn, it finds this
// run in the index and is refused.
func TestAdmissionIndex_ANewerRunTheCacheHasNotSeenIsRefusedWhenItsTurnComes(t *testing.T) {
	h := newHarness(t,
		gb10Node("spark-85a9"),
		smokeTest("fp4"),
		profile("acceptance", nil, false, testRef("fp4")),
		withCreation(newRun("run1", "acceptance", "spark-85a9"), time.Unix(1749999000, 0).UTC()),
		withCreation(newRun("run2", "acceptance", "spark-85a9"), time.Unix(1750000000, 0).UTC()),
	).indexed()

	lag := h.hideRuns("run2")
	h.reconcile("run1")
	h.reconcile("run1")
	if got := h.run("run1").Status.Phase; got != burninv1alpha1.RunRunning {
		t.Fatalf("run1 phase = %q, want Running", got)
	}

	lag.hidden = nil
	h.reconcile("run2")
	h.assertRefusedForBusyTargets("run2", "run1")
}

// The point of the index: admission no longer lists every run uncached. It
// reads exactly the candidates the index names.
func TestAdmissionIndex_ReadsOnlyTheCandidatesFromTheAPIServer(t *testing.T) {
	objs := []client.Object{
		gb10Node("spark-a"), gb10Node("spark-b"), gb10Node("spark-c"),
		smokeTest("fp4"),
		profile("acceptance", nil, false, testRef("fp4")),
		newRun("holder", "acceptance", "spark-a"),
		newRun("elsewhere", "acceptance", "spark-b"),
		newRun("late", "acceptance", "spark-a"),
	}
	h := newHarness(t, objs...).indexed()
	for _, name := range []string{"holder", "elsewhere"} {
		h.reconcile(name)
		h.reconcile(name)
	}

	counted := &countingReader{Reader: h.c}
	h.r.APIReader = counted
	h.reconcile("late")
	h.assertRefusedForBusyTargets("late", "holder")

	if counted.runLists != 0 {
		t.Errorf("admission listed runs uncached %d time(s) with the index on", counted.runLists)
	}
	if !slices.Equal(counted.runGets, []string{"holder"}) {
		t.Errorf("admission re-read %v from the apiserver, want exactly [holder] — the run on another "+
			"node is not a candidate", counted.runGets)
	}

	// And with the index off, the uncached list is exactly what it was.
	h2 := newHarness(t, objs...)
	counted2 := &countingReader{Reader: h2.c}
	h2.r.APIReader = counted2
	h2.reconcile("holder")
	if counted2.runLists != 1 {
		t.Errorf("index off: %d uncached run list(s), want 1", counted2.runLists)
	}
}

func TestAdmissionIndex_KeysAreThePinnedTargetsOrUnpinned(t *testing.T) {
	pending := newRun("pending", "acceptance", "spark-a")
	if got := runHeldNodeKeys(pending); !slices.Equal(got, []string{unpinnedRunKey}) {
		t.Errorf("unpinned run keys = %v, want [%s]", got, unpinnedRunKey)
	}

	pinned := withPinnedPlan(t, newRun("pinned", "acceptance", "spark-a", "spark-b", "spark-a"), smokeTest("fp4"))
	controllerutil.AddFinalizer(pinned, burninv1alpha1.FinalizerCordonCleanup)
	if got := runHeldNodeKeys(pinned); !slices.Equal(got, []string{"spark-a", "spark-b"}) {
		t.Errorf("pinned run keys = %v, want each target once", got)
	}

	// Terminal with the finalizer still on: still holding.
	pinned.Status.Phase = burninv1alpha1.RunPassed
	if got := runHeldNodeKeys(pinned); len(got) != 2 {
		t.Errorf("a terminal run still releasing its nodes has keys %v, want its targets", got)
	}
	// Released: holds nothing, so it is in no bucket at all.
	controllerutil.RemoveFinalizer(pinned, burninv1alpha1.FinalizerCordonCleanup)
	if got := runHeldNodeKeys(pinned); got != nil {
		t.Errorf("a released run has keys %v, want none", got)
	}

	// A plan that does not decode is read by admission itself.
	broken := newRun("broken", "acceptance", "spark-a")
	broken.Annotations = map[string]string{planAnnotation(): "not a plan"}
	if got := runHeldNodeKeys(broken); !slices.Equal(got, []string{unpinnedRunKey}) {
		t.Errorf("undecodable plan keys = %v, want [%s]", got, unpinnedRunKey)
	}
}

// staleRunIndex is a cache that still holds `snapshot` as it was, and lists it
// under every index key that copy had.
type staleRunIndex struct {
	client.Client
	snapshot *burninv1alpha1.BurnInRun
	served   bool
}

func (s *staleRunIndex) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if err := s.Client.List(ctx, list, opts...); err != nil {
		return err
	}
	runs, ok := list.(*burninv1alpha1.BurnInRunList)
	if !ok {
		return nil
	}
	lo := (&client.ListOptions{}).ApplyOptions(opts)
	if lo.FieldSelector == nil {
		return nil
	}
	key, found := lo.FieldSelector.RequiresExactMatch(indexRunHeldNode)
	if !found || !slices.Contains(runHeldNodeKeys(s.snapshot), key) {
		return nil
	}
	for _, r := range runs.Items {
		if r.Name == s.snapshot.Name {
			return nil
		}
	}
	runs.Items = append(runs.Items, *s.snapshot.DeepCopy())
	s.served = true
	return nil
}

// countingReader counts the BurnInRun reads that reach the apiserver.
type countingReader struct {
	client.Reader
	runLists int
	runGets  []string
}

func (c *countingReader) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if _, ok := obj.(*burninv1alpha1.BurnInRun); ok {
		c.runGets = append(c.runGets, key.Name)
	}
	return c.Reader.Get(ctx, key, obj, opts...)
}

func (c *countingReader) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if _, ok := list.(*burninv1alpha1.BurnInRunList); ok {
		c.runLists++
	}
	return c.Reader.List(ctx, list, opts...)
}

// The index is read one key at a time, and between two of those reads another
// run can move from one key to another: an older run pins its plan, leaving
// unpinnedRunKey for its node keys. Read the node keys first and that run is
// in neither answer — not yet under its node when the node was read, no longer
// unpinned when unpinned was — so the younger run admits beside it. This was
// the intermittent double admission in TestConcurrentReconciles (#983); here
// the older run pins at exactly that moment, every time.
func TestAdmissionIndex_ARunPinningBetweenIndexReadsIsStillFound(t *testing.T) {
	h := newHarness(t,
		gb10Node("spark-85a9"),
		smokeTest("fp4"),
		profile("acceptance", nil, false, testRef("fp4")),
		withCreation(newRun("older", "acceptance", "spark-85a9"), time.Unix(1749999000, 0).UTC()),
		withCreation(newRun("younger", "acceptance", "spark-85a9"), time.Unix(1750000000, 0).UTC()),
	).indexed()

	// A second worker, reconciling the older run against the same store.
	other := h.newReconciler()
	other.AdmissionIndex = true
	mid := &pinsBetweenIndexReads{Client: h.c, advance: func() {
		for i := 0; i < 5; i++ {
			if _, pinned, _ := loadPlan(h.run("older")); pinned {
				return
			}
			if _, err := other.Reconcile(context.Background(), ctrl.Request{
				NamespacedName: types.NamespacedName{Namespace: "burnin", Name: "older"}}); err != nil {
				t.Fatalf("reconcile older: %v", err)
			}
		}
		t.Fatal("setup: the older run never pinned its plan")
	}}
	h.r.Client, h.r.APIReader = mid, h.c

	h.reconcile("younger")
	if !mid.fired {
		t.Fatal("setup: admission never read the index, so nothing was tested")
	}
	h.assertRefusedForBusyTargets("younger", "older")
}

// pinsBetweenIndexReads runs advance once, straight after the first indexed
// run list has been answered and before the next one is asked.
type pinsBetweenIndexReads struct {
	client.Client
	advance func()
	fired   bool
}

func (p *pinsBetweenIndexReads) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if err := p.Client.List(ctx, list, opts...); err != nil {
		return err
	}
	if _, ok := list.(*burninv1alpha1.BurnInRunList); !ok || p.fired {
		return nil
	}
	lo := (&client.ListOptions{}).ApplyOptions(opts)
	if lo.FieldSelector == nil {
		return nil
	}
	if _, found := lo.FieldSelector.RequiresExactMatch(indexRunHeldNode); found {
		p.fired = true
		p.advance()
	}
	return nil
}

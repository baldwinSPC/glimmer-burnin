package envtest

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/internal/controller"
)

// Fleet scale (issue #636), against a real apiserver and a real informer.
//
// The unit suite proves the indexed admission path decides what the uncached
// one decides. What only a real cache can show is that the index the manager
// registers is the one admission queries, that it is populated from a real
// watch, and what each path costs at a thousand nodes.

const (
	fleetNodes   = 1000
	nodesPerRun  = 10
	fleetHolders = fleetNodes / nodesPerRun
)

// createFleet creates n schedulable nodes in parallel and removes them when
// the test ends.
func createFleet(t *testing.T, prefix string, n int) []string {
	t.Helper()
	names := make([]string, n)
	for i := range names {
		names[i] = fmt.Sprintf("%s-%04d", prefix, i)
	}
	var wg sync.WaitGroup
	errs := make(chan error, n)
	sem := make(chan struct{}, 32)
	for _, name := range names {
		wg.Add(1)
		go func(name string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
				Name:   name,
				Labels: map[string]string{corev1.LabelHostname: name},
			}}
			if err := admin.Create(context.Background(), node); err != nil {
				errs <- fmt.Errorf("create node %s: %w", name, err)
			}
		}(name)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		var wg sync.WaitGroup
		for _, name := range names {
			wg.Add(1)
			go func(name string) {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()
				_ = admin.Delete(context.Background(), &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}})
			}(name)
		}
		wg.Wait()
	})
	return names
}

// startIndexedCache starts an informer cache with the operator's indexes
// registered — what the manager does with --admission-index — and returns a
// client that reads through it.
func startIndexedCache(t *testing.T) client.Client {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	c, err := cache.New(cfg, cache.Options{Scheme: scheme})
	if err != nil {
		t.Fatalf("cache: %v", err)
	}
	if err := controller.SetupIndexes(ctx, c); err != nil {
		t.Fatalf("SetupIndexes: %v", err)
	}
	go func() { _ = c.Start(ctx) }()
	if !c.WaitForCacheSync(ctx) {
		t.Fatal("cache never synced")
	}
	cl, err := client.New(cfg, client.Options{Scheme: scheme, Cache: &client.CacheOptions{Reader: c}})
	if err != nil {
		t.Fatalf("client: %v", err)
	}
	return cl
}

// apiReads counts the BurnInRun reads that reach the apiserver, and how many
// runs they carried back.
type apiReads struct {
	client.Reader
	mu                    sync.Mutex
	lists, gets, runsRead int
}

func (a *apiReads) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if _, ok := obj.(*burninv1alpha1.BurnInRun); ok {
		a.mu.Lock()
		a.gets++
		a.runsRead++
		a.mu.Unlock()
	}
	return a.Reader.Get(ctx, key, obj, opts...)
}

func (a *apiReads) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	err := a.Reader.List(ctx, list, opts...)
	if runs, ok := list.(*burninv1alpha1.BurnInRunList); ok {
		a.mu.Lock()
		a.lists++
		a.runsRead += len(runs.Items)
		a.mu.Unlock()
	}
	return err
}

// TestAdmissionIndex_AtAThousandNodes: a hundred runs hold every node of a
// 1,000-node fleet. A new run on a held node must be refused and one on a free
// node admitted — by both paths — and the indexed path must reach that answer
// reading one run from the apiserver where the uncached path reads them all.
func TestAdmissionIndex_AtAThousandNodes(t *testing.T) {
	if testing.Short() {
		t.Skip("creates 1,000 nodes")
	}
	ctx := context.Background()
	ns := newNamespace(t)
	prefix := fmt.Sprintf("fleet-%d", uniq.Add(1))
	nodes := createFleet(t, prefix, fleetNodes+2)
	free := nodes[fleetNodes:]

	create(t,
		customTest(ns, "smoke", nil),
		profile(ns, "acceptance", nil, burninv1alpha1.ProfileTest{TestRef: "smoke"}),
	)

	// Every node of the fleet held, ten to a run. Driven through the ordinary
	// uncached path: one reconcile admits, pins and marks each run Running.
	setup := newDriver(t, ns)
	setup.reconcilerOver(admin)
	for i := 0; i < fleetHolders; i++ {
		name := fmt.Sprintf("holder-%03d", i)
		create(t, runFor(ns, name, "acceptance", nodes[i*nodesPerRun:(i+1)*nodesPerRun], nil))
		if _, err := setup.reconcile(name); err != nil {
			t.Fatalf("setup reconcile %s: %v", name, err)
		}
		if got := getRun(t, ns, name).Status.Phase; got != burninv1alpha1.RunRunning {
			t.Fatalf("setup: %s phase = %q, want Running", name, got)
		}
	}

	cached := startIndexedCache(t)
	// The informer has to have seen every holder before the index can name it.
	waitFor(t, "the cache to index every holder", func() bool {
		var runs burninv1alpha1.BurnInRunList
		if err := cached.List(ctx, &runs, client.InNamespace(ns)); err != nil {
			return false
		}
		return len(runs.Items) >= fleetHolders
	})

	// Start every informer a reconcile reads through before anything is timed:
	// the first read of a kind otherwise starts its informer and waits for the
	// sync, and that would be the number reported.
	for _, l := range []client.ObjectList{
		&burninv1alpha1.BurnInProfileList{}, &burninv1alpha1.BurnInTestList{}, &burninv1alpha1.BurnInSinkList{},
		&burninv1alpha1.NodeFingerprintList{}, &corev1.NodeList{}, &corev1.PodList{},
	} {
		if err := cached.List(ctx, l); err != nil {
			t.Fatalf("warm the cache: %v", err)
		}
	}

	type outcome struct {
		refused  bool
		reads    *apiReads
		duration time.Duration
	}
	admitOne := func(name, node string, indexed bool) outcome {
		t.Helper()
		create(t, runFor(ns, name, "acceptance", []string{node}, nil))
		reads := &apiReads{Reader: admin}
		d := newDriver(t, ns)
		r := d.reconcilerOver(admin)
		r.APIReader = reads
		if indexed {
			r.Client = cached
			r.AdmissionIndex = true
			waitFor(t, "the cache to observe "+name, func() bool {
				var run burninv1alpha1.BurnInRun
				return cached.Get(ctx, types.NamespacedName{Namespace: ns, Name: name}, &run) == nil
			})
		}
		start := time.Now()
		if _, err := d.reconcile(name); err != nil {
			t.Fatalf("reconcile %s: %v", name, err)
		}
		took := time.Since(start)
		return outcome{refused: getRun(t, ns, name).Status.Phase == burninv1alpha1.RunError, reads: reads, duration: took}
	}

	held := nodes[fleetNodes/2]
	for _, tc := range []struct {
		indexed bool
		label   string
	}{{false, "uncached list"}, {true, "index"}} {
		busy := admitOne(fmt.Sprintf("busy-%t", tc.indexed), held, tc.indexed)
		if !busy.refused {
			t.Errorf("%s: a run on %s, which holder-%03d holds, was admitted", tc.label, held, fleetHolders/2)
		}
		idle := admitOne(fmt.Sprintf("idle-%t", tc.indexed), free[map[bool]int{false: 0, true: 1}[tc.indexed]], tc.indexed)
		if idle.refused {
			t.Errorf("%s: a run on a free node was refused: %s", tc.label, summarise(getRun(t, ns, fmt.Sprintf("idle-%t", tc.indexed))))
		}
		t.Logf("%s at %d nodes / %d holding runs: refusal read %d run(s) in %d list(s) + %d get(s), %v; "+
			"admission read %d run(s), %v",
			tc.label, fleetNodes, fleetHolders, busy.reads.runsRead, busy.reads.lists, busy.reads.gets, busy.duration,
			idle.reads.runsRead, idle.duration)

		if tc.indexed {
			// Runs other tests in this package created and never reconciled
			// sit in the index's unpinned bucket, and admission reads each of
			// them itself — correctly, since an unpinned run's targets are a
			// selector only a live read can resolve.
			var unpinned burninv1alpha1.BurnInRunList
			if err := cached.List(ctx, &unpinned, client.MatchingFields{"burnin.glimmer.ai/held-node": "*unpinned"}); err != nil {
				t.Fatalf("list unpinned runs: %v", err)
			}
			// Both runs above have left the bucket since (one refused, one
			// pinned), so what is left is the other tests' runs.
			others := len(unpinned.Items)
			if busy.reads.lists != 0 || idle.reads.lists != 0 {
				t.Errorf("index: admission still listed runs uncached (%d, %d list(s))", busy.reads.lists, idle.reads.lists)
			}
			if busy.reads.runsRead > 1+others {
				t.Errorf("index: the refusal re-read %d run(s) from the apiserver, want the 1 holder plus %d unpinned",
					busy.reads.runsRead, others)
			}
			if idle.reads.runsRead > others {
				t.Errorf("index: admitting a run on a free node read %d run(s) from the apiserver, want at most the %d unpinned",
					idle.reads.runsRead, others)
			}
		} else if busy.reads.runsRead < fleetHolders {
			t.Errorf("uncached list read %d run(s); the comparison above is not measuring what it says", busy.reads.runsRead)
		}
	}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// TestReapRendezvous_APassingPairLeavesNothingBehind drives a Pair run with
// --reap-rendezvous through the operator's own service account: the deletes
// need RBAC the shipped role must grant, and the Service and both pods must be
// gone once the passing result is durable (issue #645).
func TestReapRendezvous_APassingPairLeavesNothingBehind(t *testing.T) {
	ns := newNamespace(t)
	server := nodeName(t, "gc-server")
	peer := nodeName(t, "gc-client")
	newNode(t, server)
	newNode(t, peer)
	create(t,
		customTest(ns, "fabric", func(bt *burninv1alpha1.BurnInTest) {
			bt.Spec.Scope = burninv1alpha1.ScopePair
		}),
		profile(ns, "fabric-suite", nil, burninv1alpha1.ProfileTest{TestRef: "fabric"}),
		runFor(ns, "pair-run", "fabric-suite", []string{server, peer}, func(r *burninv1alpha1.BurnInRun) {
			r.Spec.MaxConcurrentNodes = int32p(2)
		}),
	)

	sa := asShippedServiceAccount(t)
	d := newDriver(t, ns)
	d.script("", script{stdout: "bandwidthGbps=99.61\n", exitCode: 0})
	d.reconcilerOver(sa).ReapRendezvous = true

	run := d.run("pair-run", 60)
	if run.Status.Phase != burninv1alpha1.RunPassed {
		t.Fatalf("pair run phase = %q, want Passed: %s", run.Status.Phase, summarise(run))
	}
	var services corev1.ServiceList
	if err := admin.List(context.Background(), &services, client.InNamespace(ns)); err != nil {
		t.Fatal(err)
	}
	if len(services.Items) != 0 {
		t.Errorf("%d rendezvous Service(s) left after the pair passed", len(services.Items))
	}
	if pods := d.pods("pair-run"); len(pods) != 0 {
		t.Errorf("%d pod(s) left after the pair passed", len(pods))
	}
}

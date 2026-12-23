package envtest

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/internal/controller"
	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
)

// TestFaultWatchThroughTheOwnedOnlyPodCache drives a fault-watched run with
// its pod reads served the way the manager serves them under the default
// --cache-owned-only: from an informer scoped to controller.OwnedObjectSelector.
//
// A watcher deliberately lacks the run label (it is not load), so that cache
// can never hold it. Reading watchers through it made the operator blind to
// the pods it created: the run recorded "no watcher pod ran" for a node a
// watcher had watched cleanly, and the watcher was never deleted (#1232).
// TestFaultWatchOverARealApiserver could not see this: its reconciler reads
// straight from the apiserver.
func TestFaultWatchThroughTheOwnedOnlyPodCache(t *testing.T) {
	ns := newNamespace(t)
	node := nodeName(t, "watched-cached")
	newNode(t, node)

	prof := profile(ns, "acceptance", nil, burninv1alpha1.ProfileTest{TestRef: "probe"})
	prof.Spec.FaultWatch = &burninv1alpha1.FaultWatchSpec{TestRef: "watch"}
	watch := customTest(ns, "watch", func(bt *burninv1alpha1.BurnInTest) {
		bt.Spec = burninv1alpha1.BurnInTestSpec{
			Kind:       burninv1alpha1.KindHostHealth,
			Scope:      burninv1alpha1.ScopeNode,
			Runner:     &burninv1alpha1.RunnerSpec{Image: watchImage},
			Thresholds: []burninv1alpha1.Threshold{{Metric: "xidEvents", Comparison: burninv1alpha1.EQ, Value: "0"}},
		}
	})
	create(t, customTest(ns, "probe", nil), watch, prof, runFor(ns, "run", "acceptance", []string{node}, nil))

	// The manager's pod cache: the same selector, built by the same function.
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	podCache, err := cache.New(cfg, cache.Options{
		Scheme:            scheme,
		DefaultNamespaces: map[string]cache.Config{ns: {}},
		ByObject:          map[client.Object]cache.ByObject{&corev1.Pod{}: {Label: controller.OwnedObjectSelector()}},
	})
	if err != nil {
		t.Fatalf("cache: %v", err)
	}
	go func() { _ = podCache.Start(ctx) }()
	if !podCache.WaitForCacheSync(ctx) {
		t.Fatal("pod cache never synced")
	}
	impersonated := rest.CopyConfig(cfg)
	impersonated.Impersonate = rest.ImpersonationConfig{UserName: installShippedRBAC(t)}
	live, err := client.NewWithWatch(impersonated, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatalf("build impersonated client: %v", err)
	}
	cached := interceptor.NewClient(live, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*corev1.Pod); ok {
				return podCache.Get(ctx, key, obj, opts...)
			}
			return c.Get(ctx, key, obj, opts...)
		},
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if _, ok := list.(*corev1.PodList); ok {
				return podCache.List(ctx, list, opts...)
			}
			return c.List(ctx, list, opts...)
		},
	})

	d := newDriver(t, ns)
	d.script("", script{stdout: "nonfiniteCount=0\nDONE\n"})
	d.reconcilerOver(cached)
	d.r.APIReader = live // as the manager wires mgr.GetAPIReader()
	watcherName := ""
	d.r.PodLogs = func(ctx context.Context, namespace, name string) (string, error) {
		if name == watcherName {
			return cleanWatcherLog(d.now.Add(time.Hour)), nil
		}
		return d.podLogs(ctx, namespace, name)
	}

	// Each pass waits for the cache to hold what the apiserver holds, so the
	// test is deterministic: the only thing the cache hides is what its
	// selector excludes.
	caughtUp := func() {
		waitFor(t, "the pod cache to catch up", func() bool {
			return podVersions(t, admin, ns) == podVersions(t, podCache, ns)
		})
	}
	var final *burninv1alpha1.BurnInRun
	for i := 0; i < 40 && final == nil; i++ {
		caughtUp()
		if _, err := d.reconcile("run"); err != nil {
			t.Fatalf("reconcile %d: %v%s", i, err, forbiddenHint(err))
		}
		if w := watcher(t, ns, "run"); w != nil && watcherName == "" {
			watcherName = w.Name
			startWatcher(t, w, d.now)
		}
		if run := getRun(t, ns, "run"); isTerminalPhase(run.Status.Phase) {
			caughtUp()
			if _, err := d.reconcile("run"); err != nil {
				t.Fatalf("terminal reconcile: %v%s", err, forbiddenHint(err))
			}
			final = getRun(t, ns, "run")
			break
		}
		d.playKubelet("run")
	}
	if final == nil {
		t.Fatalf("run did not finish: %s", summarise(getRun(t, ns, "run")))
	}
	if watcherName == "" {
		t.Fatal("no watcher pod was ever created")
	}
	fw := resultFor(final, "fault-watch", node)
	if fw == nil {
		t.Fatalf("no fault-watch result: %s", summarise(final))
	}
	if strings.Contains(fw.Message, "no watcher pod ran") || fw.Phase != burninv1alpha1.RunPassed {
		t.Errorf("fault-watch result = %s %q, want Passed from the clean watcher it created", fw.Phase, fw.Message)
	}
	if final.Status.Phase != burninv1alpha1.RunPassed {
		t.Errorf("run phase = %s, want Passed: %s", final.Status.Phase, summarise(final))
	}
	if w := watcher(t, ns, "run"); w != nil && w.DeletionTimestamp == nil {
		t.Errorf("watcher %s leaked: still exists after the run ended", w.Name)
	}
}

// podVersions is a namespace's run-labelled pods as name@resourceVersion: the
// part of it the owned-only cache is supposed to mirror.
func podVersions(t *testing.T, r client.Reader, ns string) string {
	t.Helper()
	var list corev1.PodList
	if err := r.List(context.Background(), &list, client.InNamespace(ns),
		client.MatchingLabelsSelector{Selector: controller.OwnedObjectSelector()}); err != nil {
		t.Fatalf("list pods: %v", err)
	}
	out := make([]string, 0, len(list.Items))
	for i := range list.Items {
		out = append(out, fmt.Sprintf("%s@%s", list.Items[i].Name, list.Items[i].ResourceVersion))
	}
	sort.Strings(out)
	return strings.Join(out, ",")
}

// cleanWatcherLog is one block of a watcher that saw nothing.
func cleanWatcherLog(through time.Time) string {
	return fmt.Sprintf("%s\nxid_count=0\nfault_watch_events=0\nfault_watch_exit=0\nHOST_HEALTH_OK\n%s=%d\n",
		runner.FaultWatchBlockMarker, runner.FaultWatchThroughKey, through.Unix())
}

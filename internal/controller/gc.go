package controller

import (
	"context"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/log"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

// Garbage collection during a run — issue #645, behind ReapRendezvous.
//
// Without it, every Pair and Group attempt leaves a headless Service and its
// pods behind until the run's TTL, and a run created without a TTL keeps them
// for ever. A Service is only useful while its attempt's pods are looking each
// other up, and a passing attempt's pods have nothing left to say that status
// does not already hold: their metrics are parsed into the result, their
// artifacts copied to the run's ConfigMap, and their verdict recorded.
//
// WHAT IS KEPT is what a post-mortem needs. A failing or errored attempt keeps
// every pod, so `kubectl logs` still works on the attempt somebody will be
// asked about, until the run's TTL collects it with the run. So does a passing
// attempt whose logs could not all be read: its pods are the only copy of
// what was not harvested.
//
// Everything here is deleted only from afterDurableWrite, once the status
// recording the attempt is readable from the apiserver — the same rule as
// every other pod this controller destroys.

// reapRendezvous adds one closed Pair or Group attempt's Service, and its pods
// if it passed with its logs read, to the pass's deletions.
func (r *BurnInRunReconciler) reapRendezvous(
	run *burninv1alpha1.BurnInRun,
	index int,
	attempt int32,
	testName, firstNode string,
	effect advanceEffect,
	podsOf func(attempt int32) []string,
) advanceEffect {
	if !r.ReapRendezvous {
		return effect
	}
	effect.reapServices = append(effect.reapServices, &corev1.Service{ObjectMeta: metav1.ObjectMeta{
		Namespace: run.Namespace,
		Name:      rendezvousServiceName(run, index, attempt),
	}})
	if !effect.logsRead || !attemptPassed(resultFor(run, testName, firstNode), attempt) {
		return effect
	}
	for _, name := range podsOf(attempt) {
		effect.reap = append(effect.reap, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: run.Namespace, Name: name}})
	}
	return effect
}

// attemptPassed reports whether a result lists the attempt as Passed.
func attemptPassed(res *burninv1alpha1.TestResult, attempt int32) bool {
	if res == nil {
		return false
	}
	for _, a := range res.Attempts {
		if a.Attempt == attempt {
			return a.Phase == burninv1alpha1.RunPassed
		}
	}
	return false
}

// reapServices deletes rendezvous Services whose attempt is durably closed.
// Best effort, like reapPods: a Service left behind costs an object, never
// evidence, and the owner reference still collects it with the run.
func (r *BurnInRunReconciler) reapServices(ctx context.Context, services []*corev1.Service) {
	for _, svc := range services {
		if svc == nil {
			continue
		}
		if err := r.Delete(ctx, svc); err != nil && !apierrors.IsNotFound(err) {
			log.FromContext(ctx).Error(err, "could not delete a rendezvous Service", "service", svc.Name)
		}
	}
}

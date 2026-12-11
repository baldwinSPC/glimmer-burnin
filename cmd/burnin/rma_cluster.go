package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/controller-runtime/pkg/client"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/internal/sink"
	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/report"
)

const (
	// rmaLogTailLines and rmaLogMaxBytes bound one pod's log. A failing runner's
	// last lines are the ones that matter, and a bundle is carried by hand.
	rmaLogTailLines = 5000
	rmaLogMaxBytes  = 4 << 20
)

// collectFromCluster reads a finished BurnInRun through the kubeconfig.
func collectFromCluster(namespace, name, kubeconfig string) (*rmaSource, error) {
	ctx, cancel := context.WithTimeout(context.Background(), clusterReadTimeout)
	defer cancel()

	c, err := newClient(kubeconfig)
	if err != nil {
		return nil, err
	}
	cfg, err := restConfig(kubeconfig)
	if err != nil {
		return nil, err
	}
	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("connecting to the cluster: %w", err)
	}
	logs := func(ctx context.Context, ns, pod string) ([]byte, error) {
		tail := int64(rmaLogTailLines)
		limit := int64(rmaLogMaxBytes)
		rc, err := cs.CoreV1().Pods(ns).GetLogs(pod, &corev1.PodLogOptions{TailLines: &tail, LimitBytes: &limit}).Stream(ctx)
		if err != nil {
			return nil, err
		}
		defer func() { _ = rc.Close() }() // a log stream; the read error is the one that matters
		return io.ReadAll(io.LimitReader(rc, rmaLogMaxBytes+1))
	}
	return collectRun(ctx, c, logs, namespace, name, time.Now().UTC())
}

// collectRun is collectFromCluster with its two cluster handles injected.
//
// The verdict is the operator's own envelope builder applied to the run's
// status, the same function that produced the deliveries, so this is not a
// second opinion about the run. It does not depend on a sink: a run with no
// ConfigMap sink can still be returned.
func collectRun(
	ctx context.Context,
	c client.Client,
	podLog func(ctx context.Context, ns, pod string) ([]byte, error),
	namespace, name string,
	now time.Time,
) (*rmaSource, error) {
	var run burninv1alpha1.BurnInRun
	if err := c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, &run); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, fmt.Errorf("no BurnInRun %s/%s", namespace, name)
		}
		return nil, fmt.Errorf("reading BurnInRun %s/%s: %w", namespace, name, err)
	}

	env := sink.EnvelopeFor(&run, run.Spec.ProfileRef, contract.ReasonPhaseChanged,
		sink.PhaseKey(run.Status.Phase), now, nil, false, nil)

	src := &rmaSource{
		Kind: "cluster", Ref: namespace + "/" + name,
		Env: env, Final: report.IsTerminalPhase(env.Phase),
		Nodes:     map[string]report.NodeInfo{},
		RunFiles:  map[string][]byte{},
		NodeFiles: map[string]map[string][]byte{},
	}
	src.Notes = append(src.Notes,
		"the verdict was rendered from the BurnInRun status by the operator's own envelope builder, not read back from a delivered envelope")

	status, err := json.MarshalIndent(map[string]any{
		"namespace": run.Namespace, "name": run.Name, "uid": string(run.UID),
		"profileRef": run.Spec.ProfileRef, "status": run.Status,
	}, "", "  ")
	if err != nil {
		return nil, err
	}
	src.RunFiles["run/status.json"] = append(status, '\n')

	pods := map[string]bool{}
	for _, r := range run.Status.Results {
		for _, a := range r.Attempts {
			at := rmaAttempt{
				Test: r.Name, Attempt: a.Attempt, Trigger: string(a.Trigger), Node: a.Node,
				Pod: a.PodName, Phase: string(a.Phase), ExitCode: a.ExitCode,
				Metrics: a.Metrics, Message: a.Message,
			}
			if a.StartedAt != nil {
				t := a.StartedAt.Time.UTC()
				at.StartedAt = &t
			}
			if a.FinishedAt != nil {
				t := a.FinishedAt.Time.UTC()
				at.FinishedAt = &t
			}
			src.Attempts = append(src.Attempts, at)
			if a.PodName != "" {
				pods[a.PodName] = true
			}
		}
	}

	for _, ni := range fingerprintsFor(ctx, c, &run) {
		src.Nodes[ni.Name] = ni
	}

	// Events: the run's own and its pods'. Listed without a field selector and
	// filtered here, so it behaves the same against every apiserver.
	var evs corev1.EventList
	if err := c.List(ctx, &evs, client.InNamespace(namespace)); err != nil {
		src.Notes = append(src.Notes, fmt.Sprintf("events could not be read: %v", err))
	} else {
		for _, e := range evs.Items {
			o := e.InvolvedObject
			if !(o.Kind == "BurnInRun" && o.Name == run.Name) && !(o.Kind == "Pod" && pods[o.Name]) {
				continue
			}
			last := e.LastTimestamp.Time
			if last.IsZero() {
				last = e.EventTime.Time
			}
			src.Events = append(src.Events, rmaEvent{
				Object: o.Name, Kind: o.Kind, Type: e.Type, Reason: e.Reason,
				Message: e.Message, Count: e.Count, Last: last.UTC(),
			})
		}
		sort.SliceStable(src.Events, func(i, j int) bool { return src.Events[i].Last.Before(src.Events[j].Last) })
	}

	// Artifacts and logs are fetched on demand, so a bundle for one node does not
	// read the evidence of every other.
	cms := map[string]*corev1.ConfigMap{}
	src.Artifact = func(cmName, key string) ([]byte, error) {
		cm, ok := cms[cmName]
		if !ok {
			cm = &corev1.ConfigMap{}
			if err := c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: cmName}, cm); err != nil {
				return nil, fmt.Errorf("ConfigMap %s: %v", cmName, err)
			}
			cms[cmName] = cm
		}
		if v, ok := cm.Data[key]; ok {
			return []byte(v), nil
		}
		if v, ok := cm.BinaryData[key]; ok {
			return v, nil
		}
		return nil, fmt.Errorf("ConfigMap %s has no key %s", cmName, key)
	}
	if podLog != nil {
		src.Log = func(pod string) ([]byte, error) {
			b, err := podLog(ctx, namespace, pod)
			if err != nil {
				if apierrors.IsNotFound(err) {
					return nil, fmt.Errorf("the pod no longer exists, so its log is gone")
				}
				return nil, err
			}
			if len(b) > rmaLogMaxBytes {
				b = b[len(b)-rmaLogMaxBytes:]
			}
			return b, nil
		}
	}
	return src, nil
}

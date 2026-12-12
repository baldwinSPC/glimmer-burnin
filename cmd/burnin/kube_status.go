package main

import (
	"context"
	"time"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/internal/sink"
	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/report"
)

// envelopeFromStatus builds the run's current document from its status, for a
// run that delivered nothing to a ConfigMap sink.
//
// It uses the operator's own envelope builder rather than a second mapping, so
// the document says what the operator would have delivered right now. It is
// ONE delivery, not a history: there are no checkpoints to chart, and the
// caller says so on stderr so a thin report is not mistaken for a thin run.
func envelopeFromStatus(run *burninv1alpha1.BurnInRun, now time.Time) *contract.Envelope {
	return sink.EnvelopeFor(run, run.Spec.ProfileRef, contract.ReasonPhaseChanged,
		sink.PhaseKey(run.Status.Phase), now, nil, false, nil)
}

// artifactsFor reads the per-device tables the assembled envelopes reference.
//
// Best effort, like the inventory: an unreadable ConfigMap leaves the table
// out (the report says it was not supplied). A payload that does not match its
// recorded digest is dropped with a warning, never rendered.
func artifactsFor(ctx context.Context, c client.Client, ns string, envs []*contract.Envelope) []report.Artifact {
	var out []report.Artifact
	cms := map[string]*corev1.ConfigMap{}
	seen := map[string]bool{}
	for _, e := range envs {
		for _, r := range e.Results {
			if len(r.Nodes) != 1 {
				continue
			}
			for _, ref := range r.Artifacts {
				if ref.Name != report.PerDeviceArtifact || ref.Dropped != "" || ref.ConfigMap == "" || ref.Key == "" {
					continue
				}
				id := ref.ConfigMap + "/" + ref.Key
				if seen[id] {
					continue
				}
				seen[id] = true
				cm, ok := cms[ref.ConfigMap]
				if !ok {
					cm = &corev1.ConfigMap{}
					if err := c.Get(ctx, client.ObjectKey{Namespace: ns, Name: ref.ConfigMap}, cm); err != nil {
						warn("artifact ConfigMap %s: %v", ref.ConfigMap, err)
						cm = nil
					}
					cms[ref.ConfigMap] = cm
				}
				if cm == nil {
					continue
				}
				payload, found := []byte(cm.Data[ref.Key]), false
				if _, ok := cm.Data[ref.Key]; ok {
					found = true
				} else if b, ok := cm.BinaryData[ref.Key]; ok {
					payload, found = b, true
				}
				if !found {
					warn("artifact %s has no key %s", ref.ConfigMap, ref.Key)
					continue
				}
				if err := report.VerifyDigest(payload, ref.Digest); err != nil {
					warn("%s: %v; not rendered", id, err)
					continue
				}
				out = append(out, report.Artifact{Node: r.Nodes[0], Test: r.Name, Name: ref.Name,
					MediaType: ref.MediaType, Payload: payload, Digest: ref.Digest})
			}
		}
	}
	return out
}

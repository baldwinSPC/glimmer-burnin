// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
)

// segmentedRun is a soak with six segments already stored, each holding one
// devlog payload of size bytes, segment 4 failed.
func segmentedRun(h *harness, size int) *burninv1alpha1.BurnInRun {
	h.t.Helper()
	run := newRun("run1", "acceptance", "spark-a")
	res := burninv1alpha1.TestResult{Name: "soak", Nodes: []string{"spark-a"}, SegmentsRequired: 10}
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: "burnin", Name: "run1" + artifactConfigMapSuffix},
		Data:       map[string]string{},
	}
	for i := 1; i <= 6; i++ {
		pod := fmt.Sprintf("run1-soak-spark-a-seg%d", i)
		key := "soak." + pod + ".devlog.ndjson"
		cm.Data[key] = strings.Repeat("x", size)
		phase := burninv1alpha1.RunPassed
		if i == 4 {
			phase = burninv1alpha1.RunFailed
		}
		res.Attempts = append(res.Attempts, burninv1alpha1.TestAttempt{
			Attempt: int32(i), Trigger: burninv1alpha1.AttemptSegment, PodName: pod, Phase: phase})
		res.Artifacts = append(res.Artifacts, burninv1alpha1.ArtifactRef{
			Name: "devlog.ndjson", SizeBytes: int64(size), Digest: "sha256:x",
			ConfigMap: cm.Name, Key: key})
	}
	run.Status.Results = []burninv1alpha1.TestResult{res}
	if err := h.c.Create(context.Background(), cm); err != nil {
		h.t.Fatal(err)
	}
	return run
}

func stored(run *burninv1alpha1.BurnInRun) map[string]bool {
	out := map[string]bool{}
	res := &run.Status.Results[0]
	for _, ref := range res.Artifacts {
		if ref.Dropped == "" {
			out[podOfKey(res, ref)[len("run1-soak-spark-a-"):]] = true
		}
	}
	return out
}

// THE BUG THIS PINS (#755): the budget was first come, first kept, so once a
// soak's early segments filled the ConfigMap the segment that FAILED — the one
// anybody opens — had its evidence refused. Now the middle goes first.
func TestArtifactBudget_EvictsTheMiddleAndKeepsFirstLastAndFailureWindow(t *testing.T) {
	h := newHarness(t)
	size := maxRunArtifactBytes / 7
	run := segmentedRun(h, size)

	payload := strings.Repeat("y", size)
	art := runner.Artifact{Name: "devlog.ndjson", MediaType: "application/x-ndjson", Payload: payload,
		SizeBytes: len(payload), Digest: "sha256:y"}
	refs := h.r.storeArtifacts(context.Background(), run, "soak", "run1-soak-spark-a-seg7", []runner.Artifact{art})
	recordArtifacts(&run.Status.Results[0], refs)

	if refs[0].Dropped != "" {
		t.Fatalf("the newest segment's evidence was refused: %s", refs[0].Dropped)
	}
	got := stored(run)
	// seg1 first, seg3 leads into the failure, seg4 failed, seg6 was the
	// latest, seg7 is new. seg2 is the oldest middle segment, so it goes.
	for _, keep := range []string{"seg1", "seg3", "seg4", "seg6", "seg7"} {
		if !got[keep] {
			t.Errorf("%s was evicted; stored now: %v", keep, got)
		}
	}
	if got["seg2"] {
		t.Errorf("nothing was evicted from the middle: %v", got)
	}
	if !got["seg5"] {
		t.Errorf("seg5 was evicted although evicting seg2 alone made room: %v", got)
	}

	cm := h.artifactConfigMap("run1")
	if configMapBytes(cm) > maxRunArtifactBytes {
		t.Fatalf("ConfigMap is %d bytes, over budget", configMapBytes(cm))
	}
	for _, ref := range run.Status.Results[0].Artifacts {
		if ref.Dropped == "" {
			if _, ok := cm.Data[ref.Key]; !ok {
				t.Errorf("ref %s points at a key that is gone", ref.Key)
			}
			continue
		}
		if !strings.Contains(ref.Dropped, "evicted") || ref.Digest == "" || ref.SizeBytes != int64(size) {
			t.Errorf("an eviction must say so and keep what was lost: %+v", ref)
		}
		if ref.Key != "" || ref.ConfigMap != "" {
			t.Errorf("an evicted ref still points into the ConfigMap: %+v", ref)
		}
	}
}

// When everything left is protected, the newcomer is refused rather than a
// protected segment being given up.
func TestArtifactBudget_NeverEvictsAProtectedSegment(t *testing.T) {
	h := newHarness(t)
	size := maxRunArtifactBytes / 7
	run := segmentedRun(h, size)
	// Make seg2 and seg5 fail too: now every stored segment is protected.
	for i := range run.Status.Results[0].Attempts {
		if a := &run.Status.Results[0].Attempts[i]; a.Attempt == 2 || a.Attempt == 5 {
			a.Phase = burninv1alpha1.RunError
		}
	}
	payload := strings.Repeat("y", size)
	refs := h.r.storeArtifacts(context.Background(), run, "soak", "run1-soak-spark-a-seg7",
		[]runner.Artifact{{Name: "devlog.ndjson", Payload: payload, SizeBytes: len(payload)}})
	if !strings.Contains(refs[0].Dropped, "budget") {
		t.Fatalf("want the newcomer refused for budget, got %+v", refs[0])
	}
	if got := stored(run); len(got) != 6 {
		t.Errorf("a protected segment was evicted: %v", got)
	}
}

// The seam for object storage: an evicted payload is offered to the archive
// first, and the ref says where it went.
func TestArtifactBudget_OffersEvictedPayloadsToTheArchive(t *testing.T) {
	h := newHarness(t)
	size := maxRunArtifactBytes / 7
	run := segmentedRun(h, size)
	arch := &recordingArchive{}
	h.r.ArtifactArchive = arch

	payload := strings.Repeat("y", size)
	refs := h.r.storeArtifacts(context.Background(), run, "soak", "run1-soak-spark-a-seg7",
		[]runner.Artifact{{Name: "devlog.ndjson", Payload: payload, SizeBytes: len(payload)}})
	recordArtifacts(&run.Status.Results[0], refs)

	if len(arch.keys) != 1 || !strings.Contains(arch.keys[0], "seg2") {
		t.Fatalf("archived %v, want seg2's payload", arch.keys)
	}
	for _, ref := range run.Status.Results[0].Artifacts {
		if ref.Dropped != "" && !strings.Contains(ref.Dropped, "archived at mem://") {
			t.Errorf("the ref does not say where the payload went: %s", ref.Dropped)
		}
	}
}

// If the ConfigMap write fails, no ref may claim an eviction that did not
// happen: the payloads are all still there.
func TestArtifactBudget_AFailedWriteEvictsNothing(t *testing.T) {
	h := newHarness(t)
	size := maxRunArtifactBytes / 7
	run := segmentedRun(h, size)
	h.r.Client = refusingArtifactWrites{h.c}

	payload := strings.Repeat("y", size)
	h.r.storeArtifacts(context.Background(), run, "soak", "run1-soak-spark-a-seg7",
		[]runner.Artifact{{Name: "devlog.ndjson", Payload: payload, SizeBytes: len(payload)}})
	if got := stored(run); len(got) != 6 {
		t.Errorf("refs were rewritten as evicted although the write failed: %v", got)
	}
}

type recordingArchive struct{ keys []string }

func (a *recordingArchive) Archive(_ context.Context, _ *burninv1alpha1.BurnInRun, key string, _ []byte) (string, error) {
	if key == "" {
		return "", errors.New("no key")
	}
	a.keys = append(a.keys, key)
	return "mem://" + key, nil
}

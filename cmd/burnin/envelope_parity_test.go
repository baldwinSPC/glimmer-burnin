// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	api "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/internal/sink"
	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/localrun"
)

// TWO ASSEMBLERS, ONE LEDGER.
//
// TestBothDispatchersDeriveTheSameDeliveryID above proves the two envelope
// assemblers agree about IDENTITY. This proves they agree about CONTENT — or
// rather, that where they disagree, the disagreement is written down and
// exact.
//
// The history that makes this worth a guard: every widening of the envelope
// must be mirrored by hand in internal/sink/envelope.go and here, and nothing
// compared them. Segmented soaks shipped with status the envelope silently
// lacked (#229), #228 was its sibling — and writing this very test found a
// third: pkg/localrun EXECUTED Pair scope while delivering Scope:"", because
// TestResult had no Scope field for toContractResult to copy. A consumer
// switching on scope read a bare-metal link verdict as two single-node claims.
//
// Two rules, both directions exact:
//
//  1. The OPERATOR must be able to populate EVERY field of the contract.
//     There is no operator exception list, on purpose: a field of the
//     envelope that no dispatcher can fill is a promise nobody keeps, and the
//     moment someone widens contract.Envelope without teaching the operator's
//     assembler to fill it, this fails.
//  2. The CLI must populate exactly ALL-minus-the-ledger. When the CLI gains
//     segments, variants or artifacts, the ledger entry must be REMOVED —
//     this fails until it is, so support arriving is as visible as support
//     missing.
var cliDoesNotDeliver = map[string][]string{
	"Envelope": {
		// No apiserver, no cluster: the CLI mints a synthetic run identity in
		// namespace "local", and inventing a cluster ref would claim an
		// apiserver that never existed.
		"Cluster",
		// Baseline mode and cancellation are run-lifecycle features the local
		// engine does not have: a local run is one shot, driven by a person,
		// cancelled by ^C.
		"Baseline",
		"CancelReason",
		// Progress is the operator's pinned plan and the nodes it has in flight.
		// A local run is one invocation on one host with no plan to pin, so there
		// is no denominator to deliver; the console prints its own.
		"Progress",
		// A pair matrix is a SCHEDULE over many machines, and a local run is one
		// machine measuring at most one link; there is nothing to fold.
		"PairMatrix",
		// Delta is the operator's diff against the previous checkpoint it built.
		// The CLI emits one single-result checkpoint at a time and keeps no
		// per-run history; the full metrics are on every checkpoint, so a local
		// consumer diffs for itself. Delta is additive and optional.
		"Delta",
		// Sequence orders the operator's envelopes, which its outbox delivers
		// in parallel and out of order. The CLI sends synchronously, each
		// envelope after the previous Send returned, and its checkpoints carry
		// checkpointSequence. It also has nowhere durable to keep a counter: a
		// resumed session is a new process under the same run UID, and a
		// sequence it restarted from 1 would collide with the first session's
		// — worse than none, which a receiver reads as "not ordered".
		"Sequence",
	},
	"TestResult": {
		// The artifact channel rides in a run-owned ConfigMap.
		"Artifacts",
		// Devices allocated through Dynamic Resource Allocation. A claim is a
		// cluster object a scheduler allocates; `burnin run` has neither and
		// refuses a test that names resourceClaims, so there is nothing to
		// record.
		"ClaimAllocations",
	},
}

// environmentDependent are fields the CLI fills from a live probe of the host
// it runs on, so a test cannot assert them either way without inheriting the
// CI machine's hardware. The operator side still proves they are deliverable.
var environmentDependent = map[string]bool{"Fingerprint": true}

func TestTheTwoAssemblersAgreeAboutEveryContractField(t *testing.T) {
	// ── The operator's side: three deliveries whose union must be total. ──
	// One envelope cannot carry everything: CancelReason requires a cancelled
	// run, CheckpointSequence requires a checkpoint delivery. Three legal
	// deliveries together must leave nothing unpopulated.
	opRun := maximalRun()
	cluster := &contract.ClusterRef{Name: "spark-fleet", UID: "cl-uid"}
	opEnvs := []*contract.Envelope{
		sink.EnvelopeFor(opRun, "acceptance", contract.ReasonPhaseChanged,
			sink.PhaseKey(opRun.Status.Phase), time.Now(), cluster, true, &contract.Progress{PlannedExecutions: 2, Nodes: []string{"a", "b"}, CurrentNodes: []string{"a"}}),
		sink.EnvelopeFor(opRun, "acceptance", contract.ReasonCheckpoint,
			sink.CheckpointKey(3), time.Now(), cluster, false, nil),
	}
	// A second checkpoint with a moved metric, so the operator's Delta is built.
	for k := range opRun.Status.Results[0].Metrics {
		opRun.Status.Results[0].Metrics[k] += "1"
	}
	opEnvs = append(opEnvs, sink.EnvelopeFor(opRun, "acceptance", contract.ReasonCheckpoint,
		sink.CheckpointKey(4), time.Now(), cluster, false, nil))

	// Sequence is not EnvelopeFor's to fill: the controller's deliver sets
	// it from the sequence persisted with the record of what the run owes
	// (internal/controller/delivery_sequence.go), and its tests pin that
	// every operator envelope carries one. Set it here the same way.
	for i, e := range opEnvs {
		e.Sequence = int64(i + 1)
	}

	opEnvelope := map[string]bool{}
	opResult := map[string]bool{}
	for _, e := range opEnvs {
		union(opEnvelope, populated(*e))
		if len(e.Results) > 0 {
			union(opResult, populated(e.Results[0]))
		}
	}

	if missing := unpopulated(contract.Envelope{}, opEnvelope, nil); len(missing) > 0 {
		t.Errorf("the operator's assembler cannot populate Envelope fields %v; a contract field no "+
			"dispatcher fills is a promise nobody keeps — teach internal/sink/envelope.go to fill "+
			"them or remove them from the contract", missing)
	}
	if missing := unpopulated(contract.TestResult{}, opResult, nil); len(missing) > 0 {
		t.Errorf("the operator's assembler cannot populate TestResult fields %v (see above)", missing)
	}

	// ── The CLI's side: the union of ITS legal deliveries. ──
	//
	// Two, for the same reason the operator's side needs three: one envelope
	// cannot carry everything. CheckpointSequence is present only on a
	// checkpoint, so judging a final envelope alone would have said the CLI
	// cannot deliver a field it now delivers on every long soak.
	id, err := NewRunIdentity("spark-a")
	if err != nil {
		t.Fatalf("NewRunIdentity: %v", err)
	}
	final, err := id.Final(maximalReport())
	if err != nil {
		t.Fatalf("Final: %v", err)
	}
	cp, err := id.Checkpoint(maximalCheckpoint(), "ib-write-bw", api.ScopePair, []string{"spark-a", "spark-b"})
	if err != nil {
		t.Fatalf("Checkpoint: %v", err)
	}

	cliEnvelope := map[string]bool{}
	union(cliEnvelope, populated(final))
	union(cliEnvelope, populated(cp))
	cliResult := populated(final.Results[0])

	checkLedger(t, "Envelope", contract.Envelope{}, cliEnvelope, cliDoesNotDeliver["Envelope"])
	checkLedger(t, "TestResult", contract.TestResult{}, cliResult, cliDoesNotDeliver["TestResult"])
}

// checkLedger asserts populated == all-fields − ledger, in BOTH directions.
func checkLedger(t *testing.T, kind string, zero any, got map[string]bool, ledger []string) {
	t.Helper()
	excused := map[string]bool{}
	for _, f := range ledger {
		excused[f] = true
	}
	typ := reflect.TypeOf(zero)
	for i := 0; i < typ.NumField(); i++ {
		name := typ.Field(i).Name
		switch {
		case environmentDependent[name]:
			// Asserted on the operator side only.
		case excused[name] && got[name]:
			t.Errorf("%s.%s is in the cliDoesNotDeliver ledger but the CLI now populates it — "+
				"support arrived; remove the ledger entry so the ledger stays exact", kind, name)
		case !excused[name] && !got[name]:
			t.Errorf("%s.%s is populated by the operator but not by the CLI, and is not in the "+
				"cliDoesNotDeliver ledger. Either copy it in toContractResult/EnvelopeFor or add it "+
				"to the ledger WITH the reason it cannot be delivered locally — an undocumented gap "+
				"is how a bare-metal pair verdict shipped without its scope", kind, name)
		}
	}
}

func populated(v any) map[string]bool {
	out := map[string]bool{}
	val := reflect.ValueOf(v)
	for i := 0; i < val.NumField(); i++ {
		if !val.Field(i).IsZero() {
			out[val.Type().Field(i).Name] = true
		}
	}
	return out
}

func union(dst, src map[string]bool) {
	for k := range src {
		dst[k] = true
	}
}

func unpopulated(zero any, got map[string]bool, skip map[string]bool) []string {
	var out []string
	typ := reflect.TypeOf(zero)
	for i := 0; i < typ.NumField(); i++ {
		if name := typ.Field(i).Name; !got[name] && !skip[name] {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

// maximalRun is a BurnInRun whose status exercises every field the operator's
// assembler can copy. Values are arbitrary; PRESENCE is what is under test.
func maximalRun() *api.BurnInRun {
	started := metav1.NewTime(time.Now().Add(-time.Hour))
	finished := metav1.NewTime(time.Now())
	return &api.BurnInRun{
		ObjectMeta: metav1.ObjectMeta{Namespace: "burnin", Name: "max", UID: types.UID("op-uid")},
		Spec:       api.BurnInRunSpec{CancelReason: "operator asked"},
		Status: api.BurnInRunStatus{
			Phase:       api.RunCancelled,
			Fingerprint: map[string]string{"node-a": "kernel=6.8 arch=arm64"},
			Passed:      1, Failed: 1, Errored: 1, Skipped: 1,
			Stages: []api.StageResult{{
				Name: "mix", Node: "node-a", Phase: api.RunPassed, Tests: []string{"ib-write-bw"},
				WindowSeconds: 600, OverlapSeconds: 600, OverlapStartedAt: &started, OverlapEndedAt: &finished,
				FinishedAt: &finished, Message: "every member passed together",
			}},
			PairMatrix: []api.PairMatrixSummary{{
				Test: "ib-write-bw", Pattern: api.PairAllPairs, Pairs: 1, Waves: 1, Settled: 1,
				Links: []api.PairMatrixLink{{Server: "node-a", Client: "node-b", Phase: api.RunFailed, Value: "97.2"}},
			}},
			Results: []api.TestResult{{
				Name: "ib-write-bw", Kind: api.KindIBWriteBW, Scope: api.ScopePair,
				Phase: api.RunFailed, Nodes: []string{"node-a", "node-b"},
				Metrics:      map[string]string{"bandwidthGbps": "97.2"},
				Message:      "bandwidthGbps below floor",
				Unmeasurable: []string{"eccErrors"},
				VariantAxes:  map[string]string{"measurand": "bandwidth"},
				RunnerImages: []string{"ghcr.io/example/runner@sha256:" + strings.Repeat("a", 64)},
				ClaimAllocations: []api.ClaimAllocation{{
					Node: "node-a", Claim: "gpus", Request: "gpus", Driver: "gpu.nvidia.com", Pool: "node-a", Device: "gpu-0",
				}},
				SegmentsRequired: 4, SegmentsCompleted: 4, SegmentSeconds: 900,
				TruncatedAttempts: 1,
				Violations: []api.Violation{{
					Index: 0, Metric: "bandwidthGbps", Cause: "BelowFloor",
					Kind: "ib-write-bw", Reason: "97.2 < 99",
				}},
				Applied: []api.AppliedGate{{
					Index: 1, Metric: "tcpRetransmits", Comparison: "Equal", Value: "0",
				}, {
					Index: 2, Metric: "bandwidthGbps", Comparison: "GreaterThanOrEqual", Value: "90",
					Provenance: "predicted",
				}},
				Artifacts: []api.ArtifactRef{{
					Name: "raw", MediaType: "application/json", SizeBytes: 512,
					Digest: "sha256:abc", ConfigMap: "run-artifacts", Key: "raw.json",
				}},
				NotEvaluated: []api.NotEvaluated{{Metric: "eccErrors", Reason: "unmeasurable"}},
				StartedAt:    &started, FinishedAt: &finished,
			}},
		},
	}
}

// maximalReport is the CLI's equivalent: every field pkg/localrun can carry.
func maximalReport() localrun.Report {
	start := time.Now().Add(-time.Minute)
	mstart, mend := metav1.NewTime(start), metav1.NewTime(time.Now())
	return localrun.Report{
		Node:      "spark-a",
		Phase:     api.RunFailed,
		StartedAt: start, FinishedAt: time.Now(),
		Summary: localrun.Summary{Passed: 1, Failed: 1, Errored: 1, Skipped: 1},
		Results: []localrun.TestResult{{
			Name: "ib-write-bw", Kind: "ib-write-bw", Scope: api.ScopePair,
			Phase: api.RunFailed, Nodes: []string{"spark-a", "spark-b"},
			StartedAt: start, FinishedAt: time.Now(),
			Metrics:     map[string]string{"bandwidthGbps": "97.2"},
			Message:     "bandwidthGbps below floor",
			VariantAxes: map[string]string{"measurand": "bandwidth"},
			Violations: []api.Violation{{
				Index: 0, Metric: "bandwidthGbps", Cause: "BelowFloor",
				Kind: "ib-write-bw", Reason: "97.2 < 99",
			}},
			Applied: []api.AppliedGate{{
				Index: 1, Metric: "tcpRetransmits", Comparison: "Equal", Value: "0",
			}, {
				Index: 2, Metric: "bandwidthGbps", Comparison: "GreaterThanOrEqual", Value: "90",
				Provenance: "predicted",
			}},
			NotEvaluated: []api.NotEvaluated{{Metric: "eccErrors", Reason: "unmeasurable"}},
			Unmeasurable: []string{"eccErrors"},
			Segments:     &localrun.Segments{Required: 4, Completed: 2, SegmentSeconds: 900},
			RunnerImages: []string{"ghcr.io/example/runner:v1"},
		}},
		Stages: []api.StageResult{{
			Name: "mix", Node: "spark-a", Phase: api.RunPassed, Tests: []string{"ib-write-bw"},
			WindowSeconds: 600, OverlapSeconds: 600, OverlapStartedAt: &mstart, OverlapEndedAt: &mend,
			FinishedAt: &mend, Message: "every member passed together",
		}},
	}
}

// maximalCheckpoint is a checkpoint carrying everything one can.
func maximalCheckpoint() localrun.Checkpoint {
	return localrun.Checkpoint{
		Test:     "ib-write-bw",
		Sequence: 3,
		Attempt:  1,
		Metrics:  map[string]string{"bandwidthGbps": "97.2"},
		At:       time.Now(),
	}
}

// The guard would be satisfied by a ledger that lists everything, so pin its
// size: the ledger may only shrink. Growing it is a decision about the
// CONTRACT — a new field the CLI will never deliver — and should hurt a
// little: update this count in the same commit, with the reason in the ledger.
func TestTheLedgerOnlyShrinks(t *testing.T) {
	// 7 at the start; 6 once variant expansion moved to pkg/plan and both
	// dispatchers began calling it; 5 once the CLI streamed its runners' stdout
	// and could publish checkpoints; 6 again for Progress, the operator's pinned
	// plan, which a local run has none of (#573); 7 for Delta, the operator's
	// checkpoint diff, which needs per-run history the CLI does not keep; 6 once
	// a journalled run segmented its soaks so a reboot costs one segment (#759);
	// 7 for PairMatrix, a schedule over many machines that one local run cannot
	// be (#682); 8 for Stages, whose overlap only the operator's concurrent
	// launch could produce (#760); 7 again once `burnin run` ran a stage's
	// members concurrently too (#966); 8 for Sequence, the operator's per-run
	// envelope order, which a resumed local session has nowhere durable to
	// count from (#1161); 9 for ClaimAllocations, the devices a DRA driver
	// allocated, which `burnin run` has no scheduler to allocate and refuses
	// a test that asks for (#675). Lower this in the same commit as each
	// entry that goes.
	if n := len(cliDoesNotDeliver["Envelope"]) + len(cliDoesNotDeliver["TestResult"]); n > 9 {
		t.Errorf("the cliDoesNotDeliver ledger grew to %d entries; it started at 7 and is meant to "+
			"shrink as the CLI gains features. If a new contract field genuinely cannot be delivered "+
			"locally, raise this bound in the same commit as the ledger entry and its reason", n)
	}
}

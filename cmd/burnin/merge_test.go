package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	api "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/pkg/localrun"
)

func rankRec(rank, nranks int, node string, results ...localrun.TestResult) rankRecord {
	return rankRecord{
		Rank: rank, NRanks: nranks, Node: node,
		StartedAt: time.Now().Add(-time.Minute), FinishedAt: time.Now(),
		Results: results,
	}
}

func passed(name string, metrics map[string]string) localrun.TestResult {
	return localrun.TestResult{
		Name: name, Kind: "nccl", Scope: api.ScopeGroup, Phase: api.RunPassed,
		Metrics:  metrics,
		Attempts: []localrun.Attempt{{Attempt: 1, Phase: api.RunPassed, ExitCode: 0}},
	}
}

// THE REFUSAL, and the reason this command exists at all: a collective is only
// MEASURED if every rank took part. Rendering a verdict from the ranks that
// happened to report would certify machines nobody looked at.
func TestMergeRefusesAPartialCollective(t *testing.T) {
	records := []rankRecord{
		rankRec(0, 4, "spark-a", passed("nccl", map[string]string{"busBandwidthGBs": "97.2"})),
		rankRec(1, 4, "spark-b", passed("nccl", nil)),
	}

	_, _, err := mergeRanks(records, 4)
	if err == nil {
		t.Fatal("two of four ranks produced a verdict; a partial collective has none")
	}
	// The refusal owes the person a list. "The collective was not measured" is
	// not something anyone can act on.
	for _, want := range []string{"rank 2", "rank 3", "2 of 4"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the refusal does not name %q: %v", want, err)
		}
	}
}

// A full turnout folds into ONE result naming EVERY node — the verdict is about
// the collective, and attributing it to one endpoint sends an engineer to the
// wrong rack.
func TestMergeProducesOneResultNamingEveryNode(t *testing.T) {
	records := []rankRecord{
		rankRec(0, 3, "spark-a", passed("nccl", map[string]string{"busBandwidthGBs": "97.2"})),
		rankRec(1, 3, "spark-b", passed("nccl", map[string]string{"busBandwidthGBs": "40.1"})),
		rankRec(2, 3, "spark-c", passed("nccl", map[string]string{"busBandwidthGBs": "41.0"})),
	}

	rep, _, err := mergeRanks(records, 3)
	if err != nil {
		t.Fatalf("mergeRanks: %v", err)
	}
	if len(rep.Results) != 1 {
		t.Fatalf("got %d results, want exactly 1 — a collective has one verdict", len(rep.Results))
	}
	got := rep.Results[0]
	if len(got.Nodes) != 3 {
		t.Errorf("Nodes = %v, want all three", got.Nodes)
	}
	if got.Phase != api.RunPassed {
		t.Errorf("phase = %v (%s), want Passed", got.Phase, got.Message)
	}
	// busBandwidthGBs is Collective: rank 0 is its reporting rank, and the
	// other ranks' lower figures are not competing measurements of the group.
	if got.Metrics["busBandwidthGBs"] != "97.2" {
		t.Errorf("busBandwidthGBs = %q, want rank 0's 97.2", got.Metrics["busBandwidthGBs"])
	}
	if !strings.Contains(got.Message, "COLLECTIVE") {
		t.Errorf("the message must state the verdict's subject before its evidence: %q", got.Message)
	}
}

// A rank that ran but has no result for this test contributes a NIL result, not
// an absent entry — the difference the turnout check turns into a refusal.
func TestMergeARankMissingThisTestIsNotAPass(t *testing.T) {
	records := []rankRecord{
		rankRec(0, 2, "spark-a", passed("nccl", map[string]string{"busBandwidthGBs": "97.2"})),
		rankRec(1, 2, "spark-b"), // ran, but produced no result for "nccl"
	}

	rep, _, err := mergeRanks(records, 2)
	if err != nil {
		t.Fatalf("mergeRanks: %v", err)
	}
	if rep.Results[0].Phase != api.RunError {
		t.Errorf("phase = %v, want Error — rank 1 never measured this collective, and a Pass would "+
			"certify it on rank 0's evidence", rep.Results[0].Phase)
	}
}

// Two files claiming one rank are two machines that both believed they were it,
// or one record copied twice. Either way the collective did not run the way the
// merge would describe it.
func TestMergeRefusesADuplicateRank(t *testing.T) {
	dir := t.TempDir()
	rec := rankRec(0, 2, "spark-a", passed("nccl", nil))
	if err := writeJSON(dir+"/ranks/rank-00.json", rec); err != nil {
		t.Fatal(err)
	}
	rec.Node = "spark-b"
	if err := writeJSON(dir+"/rank-00.json", rec); err != nil {
		t.Fatal(err)
	}

	if _, err := loadRankRecords([]string{dir}); err == nil {
		t.Fatal("two records claiming rank 0 were accepted")
	} else if !strings.Contains(err.Error(), "rank 0 appears twice") {
		t.Errorf("the refusal must say which rank: %v", err)
	}
}

// Records that disagree about the size of their own collective did not run the
// same collective, and one verdict over them would describe a group that never
// existed.
func TestExpectedRanksRefusesDisagreement(t *testing.T) {
	records := []rankRecord{rankRec(0, 4, "a"), rankRec(1, 8, "b")}
	if _, err := expectedRanks(0, records); err == nil {
		t.Fatal("records claiming 4 and 8 ranks were merged")
	}

	// --nranks wins when given: if rank 7's machine never ran, nothing in the
	// directory knows rank 7 was expected.
	if n, err := expectedRanks(8, []rankRecord{rankRec(0, 4, "a")}); err != nil || n != 8 {
		t.Errorf("expectedRanks(8, ...) = %d, %v; the flag must win over the records' claim", n, err)
	}
}

// A rank record's own claim is used when the flag is absent and the records
// agree.
func TestExpectedRanksFallsBackToTheRecords(t *testing.T) {
	n, err := expectedRanks(0, []rankRecord{rankRec(0, 2, "a"), rankRec(1, 2, "b")})
	if err != nil || n != 2 {
		t.Errorf("got %d, %v; want 2", n, err)
	}
}

// A failing rank fails the collective however many ranks reported: a rank that
// positively failed established something, and a silent peer does not erase it.
func TestMergeAFailingRankFailsTheCollective(t *testing.T) {
	failing := localrun.TestResult{
		Name: "nccl", Kind: "nccl", Scope: api.ScopeGroup, Phase: api.RunFailed,
		Attempts: []localrun.Attempt{{Attempt: 1, Phase: api.RunFailed, ExitCode: 1}},
	}
	records := []rankRecord{
		rankRec(0, 2, "spark-a", passed("nccl", map[string]string{"busBandwidthGBs": "97.2"})),
		rankRec(1, 2, "spark-b", failing),
	}

	rep, _, err := mergeRanks(records, 2)
	if err != nil {
		t.Fatalf("mergeRanks: %v", err)
	}
	if rep.Results[0].Phase != api.RunFailed {
		t.Errorf("phase = %v, want Failed", rep.Results[0].Phase)
	}
	if rep.Phase != api.RunFailed {
		t.Errorf("run phase = %v, want Failed", rep.Phase)
	}
}

// A rank record round-trips through the file the runner actually writes.
func TestRankRecordRoundTrips(t *testing.T) {
	dir := t.TempDir()
	want := rankRec(1, 2, "spark-b", passed("nccl", map[string]string{"busBandwidthGBs": "40.1"}))
	want.MinimumEvidence = 2
	if err := writeJSON(dir+"/ranks/"+rankRecordName(1), want); err != nil {
		t.Fatal(err)
	}

	got, err := loadRankRecords([]string{dir})
	if err != nil {
		t.Fatalf("loadRankRecords: %v", err)
	}
	if len(got) != 1 || got[0].Rank != 1 || got[0].Node != "spark-b" || got[0].NRanks != 2 {
		t.Fatalf("round-trip lost something: %+v", got)
	}
	if got[0].MinimumEvidence != 2 {
		t.Errorf("minimumEvidence did not survive: %d", got[0].MinimumEvidence)
	}
	if got[0].Results[0].Metrics["busBandwidthGBs"] != "40.1" {
		t.Errorf("metrics did not survive: %+v", got[0].Results)
	}
}

// A PASSING COLLECTIVE MUST EXIT 0, and this is the bug that says why the rank
// record carries `required` at all.
//
// codeFor reads which tests decide the run from the PLAN, and a merge has no
// plan — it has records written on other machines. Handing it an empty plan
// made every result optional, so a collective that passed exited 2, "nothing
// was judged". A CI job reads that as hardware nobody measured, which is the
// one thing a green run must never look like.
//
// Found by running the binary, not by a test, which is why there is one now.
func TestMergeAPassingCollectiveExitsZero(t *testing.T) {
	records := []rankRecord{
		rankRec(0, 2, "spark-a", passed("nccl", map[string]string{"busBandwidthGBs": "97.2"})),
		rankRec(1, 2, "spark-b", passed("nccl", map[string]string{"busBandwidthGBs": "40.1"})),
	}
	for i := range records {
		records[i].Required = map[string]bool{"nccl": true}
	}

	rep, _, err := mergeRanks(records, 2)
	if err != nil {
		t.Fatalf("mergeRanks: %v", err)
	}
	if got := codeFor(rep, requiredPlan(records)); got != exitPass {
		t.Errorf("exit = %d, want %d — a passing collective that exits 'nothing was judged' reads as "+
			"hardware nobody measured", got, exitPass)
	}
}

// An OPTIONAL collective that fails is recorded and does not condemn the run,
// which is the other half of carrying `required`: assuming every merged test is
// required would produce a hardware verdict the profile did not ask for.
func TestMergeAnOptionalCollectiveDoesNotDecideTheRun(t *testing.T) {
	failing := localrun.TestResult{
		Name: "nccl", Kind: "nccl", Scope: api.ScopeGroup, Phase: api.RunFailed,
		Attempts: []localrun.Attempt{{Attempt: 1, Phase: api.RunFailed, ExitCode: 1}},
	}
	records := []rankRecord{
		rankRec(0, 2, "spark-a", failing),
		rankRec(1, 2, "spark-b", failing),
	}
	for i := range records {
		records[i].Required = map[string]bool{"nccl": false}
	}

	rep, _, err := mergeRanks(records, 2)
	if err != nil {
		t.Fatalf("mergeRanks: %v", err)
	}
	if rep.Results[0].Phase != api.RunFailed {
		t.Errorf("the result is still Failed and recorded: %v", rep.Results[0].Phase)
	}
	if got := codeFor(rep, requiredPlan(records)); got == exitFail {
		t.Error("an optional collective's failure reached the exit code as a hardware verdict")
	}
}

// The merged envelope's fingerprint describes THE RANKS, never the machine that
// ran the merge.
//
// A fingerprint is "the hardware this verdict applies to". The merge usually
// runs on a laptop; probing it would put that laptop's kernel and PCI devices
// in the envelope as the hardware a collective of accelerator nodes was
// measured on — a confident claim about machines that took no part in the test.
func TestMergeTakesTheFingerprintFromTheRanksNotTheMergingHost(t *testing.T) {
	records := []rankRecord{
		rankRec(0, 2, "spark-a", passed("nccl", nil)),
		rankRec(1, 2, "spark-b", passed("nccl", nil)),
	}
	records[0].Fingerprint = map[string]string{"spark-a": "kernel=6.11 accelerator=nvidia:2941"}
	records[1].Fingerprint = map[string]string{"spark-b": "kernel=6.11 accelerator=nvidia:2941"}

	_, fp, err := mergeRanks(records, 2)
	if err != nil {
		t.Fatalf("mergeRanks: %v", err)
	}
	if len(fp) != 2 || fp["spark-a"] == "" || fp["spark-b"] == "" {
		t.Fatalf("fingerprint = %v, want one entry per rank's node", fp)
	}

	id, err := NewRunIdentityFor("spark-a,spark-b", fp)
	if err != nil {
		t.Fatalf("NewRunIdentityFor: %v", err)
	}
	env, err := id.Final(localrun.Report{Node: "spark-a,spark-b", Phase: api.RunPassed})
	if err != nil {
		t.Fatalf("Final: %v", err)
	}
	if len(env.Fingerprint) != 2 {
		t.Errorf("the envelope's fingerprint = %v, want both ranks'", env.Fingerprint)
	}
	if h, _ := os.Hostname(); env.Fingerprint[h] != "" {
		t.Errorf("the merging host (%s) leaked into the fingerprint: %v", h, env.Fingerprint)
	}
}

// Records with no fingerprint produce an ABSENT one, not an empty object: a
// fingerprint nobody established must not look like one that was taken and
// found nothing.
func TestMergeWithNoRecordedFingerprintCarriesNone(t *testing.T) {
	id, err := NewRunIdentityFor("spark-a", nil)
	if err != nil {
		t.Fatalf("NewRunIdentityFor: %v", err)
	}
	env, err := id.Final(localrun.Report{Node: "spark-a", Phase: api.RunPassed})
	if err != nil {
		t.Fatalf("Final: %v", err)
	}
	if env.Fingerprint != nil {
		t.Errorf("Fingerprint = %v, want nil", env.Fingerprint)
	}
}

// The merged result's attempt describes THE COLLECTIVE, not rank 0.
//
// `out` starts as rank 0's result, so every field describing a measurement or a
// judgement has to be replaced or dropped. Left alone, a merged result could
// say Failed — because rank 1 failed — while its only attempt showed rank 0's
// exit 0. A reader checking the exit code against the phase would find them
// contradicting each other, and would believe the exit code.
func TestMergeTheAttemptDescribesTheCollectiveNotRankZero(t *testing.T) {
	failing := localrun.TestResult{
		Name: "nccl", Kind: "nccl", Scope: api.ScopeGroup, Phase: api.RunFailed,
		Attempts: []localrun.Attempt{{Attempt: 1, Phase: api.RunFailed, ExitCode: 1}},
	}
	records := []rankRecord{
		rankRec(0, 2, "spark-a", passed("nccl", map[string]string{"busBandwidthGBs": "97.2"})),
		rankRec(1, 2, "spark-b", failing),
	}

	rep, _, err := mergeRanks(records, 2)
	if err != nil {
		t.Fatalf("mergeRanks: %v", err)
	}
	got := rep.Results[0]
	if len(got.Attempts) != 1 {
		t.Fatalf("attempts = %d, want exactly 1 describing the collective", len(got.Attempts))
	}
	if got.Attempts[0].Phase != got.Phase {
		t.Errorf("attempt phase %v disagrees with the result's %v", got.Attempts[0].Phase, got.Phase)
	}
	if got.Attempts[0].ExitCode != 1 {
		t.Errorf("attempt exit = %d, want 1 (the failing rank's) — rank 0's 0 next to a Failed phase "+
			"is a contradiction a reader resolves the wrong way", got.Attempts[0].ExitCode)
	}
}

// Violations and NotEvaluated are one rank's evaluation of its OWN metrics. They
// do not describe the collective, and they cannot be merged without the
// thresholds — which a rank record does not carry.
func TestMergeDropsOneRanksOwnJudgement(t *testing.T) {
	judged := passed("nccl", map[string]string{"busBandwidthGBs": "97.2"})
	judged.Violations = []api.Violation{{Metric: "busBandwidthGBs", Cause: "BelowFloor"}}
	judged.NotEvaluated = []api.NotEvaluated{{Metric: "eccErrors", Reason: "unmeasurable"}}

	records := []rankRecord{
		rankRec(0, 2, "spark-a", judged),
		rankRec(1, 2, "spark-b", passed("nccl", map[string]string{"busBandwidthGBs": "40.1"})),
	}

	rep, _, err := mergeRanks(records, 2)
	if err != nil {
		t.Fatalf("mergeRanks: %v", err)
	}
	if len(rep.Results[0].Violations) != 0 {
		t.Errorf("rank 0's violations survived onto a result naming both nodes: %+v", rep.Results[0].Violations)
	}
	if len(rep.Results[0].NotEvaluated) != 0 {
		t.Errorf("rank 0's notEvaluated survived: %+v", rep.Results[0].NotEvaluated)
	}
}

// A bare-metal Group run must be able to fail on bandwidth. Every rank exits 0
// and the merged metric is below the floor, so only the gate can fail it.
func TestMergeAppliesTheRecordedThresholdsToTheMergedMetrics(t *testing.T) {
	gate := map[string][]api.Threshold{"nccl": {{
		Metric: "busBandwidthGBs", Comparison: api.GTE, Value: "90",
	}}}
	for _, tc := range []struct {
		name  string
		bw    string
		phase api.RunPhase
	}{
		{"below the floor fails", "40.1", api.RunFailed},
		{"above the floor passes", "97.2", api.RunPassed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r0 := rankRec(0, 2, "a", passed("nccl", map[string]string{"busBandwidthGBs": tc.bw}))
			r1 := rankRec(1, 2, "b", passed("nccl", map[string]string{"busBandwidthGBs": tc.bw}))
			r0.Thresholds, r1.Thresholds = gate, gate
			rep, _, err := mergeRanks([]rankRecord{r0, r1}, 2)
			if err != nil {
				t.Fatalf("mergeRanks: %v", err)
			}
			res := rep.Results[0]
			if res.Phase != tc.phase {
				t.Fatalf("phase = %s, want %s (message %q)", res.Phase, tc.phase, res.Message)
			}
			if tc.phase == api.RunFailed && (len(res.Violations) != 1 || res.Violations[0].Metric != "busBandwidthGBs") {
				t.Errorf("violations = %+v", res.Violations)
			}
			if tc.phase == api.RunPassed && len(res.Applied) != 1 {
				t.Errorf("applied = %+v", res.Applied)
			}
			if rep.Phase != tc.phase {
				t.Errorf("report phase = %s, want %s", rep.Phase, tc.phase)
			}
		})
	}
}

// A gated metric no rank reported fails closed, same as in a single-node run.
func TestMergeFailsClosedOnAGatedMetricNoRankReported(t *testing.T) {
	gate := map[string][]api.Threshold{"nccl": {{
		Metric: "busBandwidthGBs", Comparison: api.GTE, Value: "90",
	}}}
	r0 := rankRec(0, 2, "a", passed("nccl", map[string]string{"other": "1"}))
	r1 := rankRec(1, 2, "b", passed("nccl", map[string]string{"other": "1"}))
	r0.Thresholds = gate
	rep, _, err := mergeRanks([]rankRecord{r0, r1}, 2)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Results[0].Phase != api.RunFailed {
		t.Errorf("phase = %s, want Failed", rep.Results[0].Phase)
	}
}

func TestCollectiveIDOfRefusesMixedIDs(t *testing.T) {
	a, b := rankRec(0, 2, "a"), rankRec(1, 2, "b")
	a.CollectiveID, b.CollectiveID = "c1", "c2"
	if _, err := collectiveIDOf([]rankRecord{a, b}); err == nil {
		t.Fatal("records from different collectives merged")
	}
	b.CollectiveID = ""
	if _, err := collectiveIDOf([]rankRecord{a, b}); err == nil {
		t.Fatal("a record with no id merged with one that has an id")
	}
	b.CollectiveID = "c1"
	if id, err := collectiveIDOf([]rankRecord{a, b}); err != nil || id != "c1" {
		t.Fatalf("id = %q, err = %v", id, err)
	}
	a.CollectiveID, b.CollectiveID = "", ""
	if _, err := collectiveIDOf([]rankRecord{a, b}); err == nil || !strings.Contains(err.Error(), "no collective id") {
		t.Fatalf("records with no collective id merged: err = %v", err)
	}
}

func TestCollectiveIdentityIsDerivedFromTheID(t *testing.T) {
	one, _ := NewCollectiveIdentity("n", nil, "c1")
	again, _ := NewCollectiveIdentity("n", nil, "c1")
	other, _ := NewCollectiveIdentity("n", nil, "c2")
	if one.run.UID != again.run.UID {
		t.Errorf("same collective, different run UIDs: %s vs %s", one.run.UID, again.run.UID)
	}
	if one.run.UID == other.run.UID {
		t.Error("different collectives share a run UID")
	}
}

func writeSealedRank(t *testing.T, rank int, tamper bool) string {
	t.Helper()
	dir := t.TempDir()
	rec := rankRec(rank, 2, "n")
	rec.CollectiveID = "collective-1"
	if err := writeJSON(filepath.Join(dir, "ranks", rankRecordName(rank)), rec); err != nil {
		t.Fatal(err)
	}
	if err := sealDir(dir); err != nil {
		t.Fatal(err)
	}
	if tamper {
		p := filepath.Join(dir, "ranks", rankRecordName(rank))
		b, _ := os.ReadFile(p)
		if err := os.WriteFile(p, append(b, ' '), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestMergeVerifiesEachRanksSeal(t *testing.T) {
	good := writeSealedRank(t, 0, false)
	if _, err := checkSeals([]string{good}, false); err != nil {
		t.Fatalf("a sealed directory was refused: %v", err)
	}
	if _, err := checkSeals([]string{good, writeSealedRank(t, 1, true)}, false); err == nil {
		t.Error("a directory edited after sealing was accepted")
	}
	unsealed := t.TempDir()
	if err := writeJSON(filepath.Join(unsealed, "ranks", "rank-01.json"), rankRec(1, 2, "n")); err != nil {
		t.Fatal(err)
	}
	if _, err := checkSeals([]string{unsealed}, false); err == nil {
		t.Error("an unsealed directory was accepted")
	}
}

func TestRunMergeRefusesATamperedRankUnlessUnsealedIsAllowed(t *testing.T) {
	d0, d1 := writeSealedRank(t, 0, false), writeSealedRank(t, 1, true)
	err := runMerge([]string{"--results-dir", d0, "--results-dir", d1, "--out", t.TempDir()})
	if err == nil || !strings.Contains(err.Error(), "seal") {
		t.Fatalf("err = %v, want a seal refusal", err)
	}

	// The opt-out merges, and the merged directory says so under its own seal.
	out := t.TempDir()
	err = runMerge([]string{"--results-dir", d0, "--results-dir", d1, "--out", out, "--allow-unsealed"})
	var in mergeInputs
	b, rerr := os.ReadFile(filepath.Join(out, mergeInputsFile))
	if rerr != nil {
		t.Fatalf("no %s after --allow-unsealed (merge err %v): %v", mergeInputsFile, err, rerr)
	}
	if jerr := json.Unmarshal(b, &in); jerr != nil {
		t.Fatal(jerr)
	}
	if !in.AllowUnsealed || len(in.Unsealed) != 1 || in.Unsealed[0].Dir != d1 {
		t.Errorf("%s = %+v, want d1 recorded as unsealed", mergeInputsFile, in)
	}
	if problems, verr := verifyDir(out); verr != nil || len(problems) > 0 {
		t.Errorf("merged directory is not sealed over its input record: %v %v", problems, verr)
	}
}

func TestRunMergeRefusesRecordsWithoutACollectiveID(t *testing.T) {
	var dirs []string
	for rank := 0; rank < 2; rank++ {
		dir := t.TempDir()
		if err := writeJSON(filepath.Join(dir, "ranks", rankRecordName(rank)), rankRec(rank, 2, "n")); err != nil {
			t.Fatal(err)
		}
		if err := sealDir(dir); err != nil {
			t.Fatal(err)
		}
		dirs = append(dirs, "--results-dir", dir)
	}
	err := runMerge(append(dirs, "--out", t.TempDir()))
	if err == nil || !strings.Contains(err.Error(), "no collective id") {
		t.Fatalf("err = %v, want a refusal naming the missing collective id", err)
	}
}

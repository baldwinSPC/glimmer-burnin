package contract

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"
)

// The retry design rests entirely on this: a redelivery must carry the same key
// so the receiver can discard it, while a genuinely different delivery must
// not collide with it.
func TestDeliveryIDIsStableAndDistinct(t *testing.T) {
	const uid = "9f1c2f4e-0000-4000-8000-000000000001"

	a := NewDeliveryID(uid, ReasonPhaseChanged, "Passed")
	b := NewDeliveryID(uid, ReasonPhaseChanged, "Passed")
	if a != b {
		t.Fatalf("same delivery produced different IDs (%q vs %q); retries would be applied twice", a, b)
	}

	distinct := map[string]string{
		"other phase":  NewDeliveryID(uid, ReasonPhaseChanged, "Failed"),
		"other reason": NewDeliveryID(uid, ReasonTestCompleted, "Passed"),
		"other run":    NewDeliveryID("9f1c2f4e-0000-4000-8000-000000000002", ReasonPhaseChanged, "Passed"),
		"checkpoint":   NewDeliveryID(uid, ReasonCheckpoint, "1"),
	}
	for what, id := range distinct {
		if id == a {
			t.Errorf("%s collided with the original delivery ID; a distinct delivery would be silently dropped", what)
		}
	}
}

// Field separation matters: without it, (reason="a", key="bc") and
// (reason="ab", key="c") would hash identically.
func TestDeliveryIDFieldsCannotRunTogether(t *testing.T) {
	x := NewDeliveryID("uid", Reason("a"), "bc")
	y := NewDeliveryID("uid", Reason("ab"), "c")
	if x == y {
		t.Error("delivery ID fields are concatenated without separation; distinct deliveries collide")
	}
}

func validEnvelope() *Envelope {
	return &Envelope{
		Version:    Version,
		DeliveryID: NewDeliveryID("uid-1", ReasonPhaseChanged, "Passed"),
		Reason:     ReasonPhaseChanged,
		SentAt:     time.Unix(1750000000, 0).UTC(),
		Run:        RunRef{Namespace: "burnin", Name: "run-1", UID: "uid-1", Profile: "spark-acceptance"},
		Phase:      "Passed",
		Summary:    Summary{Passed: 2},
	}
}

func TestValidateAcceptsWellFormed(t *testing.T) {
	if err := validEnvelope().Validate(); err != nil {
		t.Fatalf("Validate() on a well-formed envelope = %v, want nil", err)
	}
}

func TestValidateRejects(t *testing.T) {
	cases := map[string]func(*Envelope){
		"missing version":    func(e *Envelope) { e.Version = "" },
		"unknown version":    func(e *Envelope) { e.Version = "burnin.glimmer.ai/v9" },
		"missing deliveryID": func(e *Envelope) { e.DeliveryID = "" },
		"missing reason":     func(e *Envelope) { e.Reason = "" },
		"missing run UID":    func(e *Envelope) { e.Run.UID = "" },
		"zero sentAt":        func(e *Envelope) { e.SentAt = time.Time{} },
		"progress planning nothing": func(e *Envelope) {
			e.Progress = &Progress{PlannedExecutions: 0}
		},
	}
	for what, mutate := range cases {
		e := validEnvelope()
		mutate(e)
		if err := e.Validate(); err == nil {
			t.Errorf("Validate() with %s = nil, want an error", what)
		}
	}
}

// A malformed metric name must be caught before delivery, not stored by the
// consumer and discovered later when nothing can chart it.
func TestValidateRejectsMalformedMetricNames(t *testing.T) {
	e := validEnvelope()
	e.Results = []TestResult{{
		Name:    "nccl-allreduce-pair",
		Kind:    "nccl",
		Phase:   "Passed",
		Metrics: map[string]string{"bus_bandwidth": "23.4"},
	}}
	err := e.Validate()
	if err == nil {
		t.Fatal("Validate() accepted a snake_case metric name")
	}
	if !strings.Contains(err.Error(), "results[0].metrics") {
		t.Errorf("error %q does not locate the offending field", err)
	}
}

// The envelope crosses a repo boundary, so its wire form is the contract.
// This pins the field names a consumer will key off.
func TestJSONWireFormat(t *testing.T) {
	b, err := json.Marshal(validEnvelope())
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	for _, want := range []string{
		`"version":"burnin.glimmer.ai/v1alpha1"`,
		`"deliveryId":`,
		`"reason":"RunPhaseChanged"`,
		`"sentAt":`,
		`"run":{"namespace":"burnin","name":"run-1","uid":"uid-1","profile":"spark-acceptance"}`,
		`"phase":"Passed"`,
		`"summary":{"passed":2,"failed":0,"errored":0,"skipped":0}`,
	} {
		if !strings.Contains(string(b), want) {
			t.Errorf("wire format missing %s\ngot: %s", want, b)
		}
	}
}

// A certifying run must say baseline=false on the wire. A consumer cannot tell
// an absent key from an operator that predates the field, so it reads absence as
// unknown gating, and a run that applied every gate would never certify
// (glimmer#5206).
func TestBaselineIsAlwaysOnTheWire(t *testing.T) {
	for _, baseline := range []bool{false, true} {
		e := validEnvelope()
		e.Baseline = baseline
		b, err := json.Marshal(e)
		if err != nil {
			t.Fatalf("Marshal: %v", err)
		}
		var keys map[string]json.RawMessage
		if err := json.Unmarshal(b, &keys); err != nil {
			t.Fatalf("Unmarshal: %v", err)
		}
		got, ok := keys["baseline"]
		if !ok {
			t.Errorf("baseline=%v: the envelope carries no baseline key, so a consumer cannot tell this run from one an older operator sent\ngot: %s", baseline, b)
			continue
		}
		if want := strconv.FormatBool(baseline); string(got) != want {
			t.Errorf("baseline=%v: wire value %s, want %s", baseline, got, want)
		}
	}
}

// A consumer must be able to decode what we encode.
func TestRoundTrip(t *testing.T) {
	in := validEnvelope()
	in.Fingerprint = map[string]string{"gpuModel": "NVIDIA GB10"}
	in.Results = []TestResult{{
		Name: "fp4", Kind: "compute-smoke", Phase: "Passed",
		Metrics: map[string]string{"throughputTflops": "108.77"},
	}}
	b, err := json.Marshal(in)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	var out Envelope
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if out.DeliveryID != in.DeliveryID || out.Phase != in.Phase {
		t.Errorf("round trip changed identity: %+v", out)
	}
	if out.Results[0].Metrics["throughputTflops"] != "108.77" {
		t.Errorf("round trip lost metrics: %+v", out.Results)
	}
	if err := out.Validate(); err != nil {
		t.Errorf("decoded envelope failed validation: %v", err)
	}
}

// A consumer built against the PREVIOUS envelope must decode a current one —
// issue #140's acceptance criterion, and the whole reason this schema is
// additive rather than versioned per change.
//
// The struct below is the shape of Envelope before cluster, cancelReason,
// checkpointSequence and the two summary counters existed. It is written out
// literally rather than derived, because the point is to be a consumer that has
// not been recompiled.
func TestAPreChangeConsumerDecodesACurrentEnvelope(t *testing.T) {
	type oldSummary struct {
		Passed int32 `json:"passed"`
		Failed int32 `json:"failed"`
	}
	type oldRunRef struct {
		Namespace string `json:"namespace"`
		Name      string `json:"name"`
		UID       string `json:"uid"`
		Profile   string `json:"profile,omitempty"`
	}
	type oldEnvelope struct {
		Version     string            `json:"version"`
		DeliveryID  string            `json:"deliveryId"`
		Reason      Reason            `json:"reason"`
		SentAt      time.Time         `json:"sentAt"`
		Run         oldRunRef         `json:"run"`
		Phase       string            `json:"phase"`
		Fingerprint map[string]string `json:"fingerprint,omitempty"`
		Summary     oldSummary        `json:"summary"`
	}

	current := Envelope{
		Version:    Version,
		DeliveryID: "abc123",
		Reason:     ReasonCheckpoint,
		SentAt:     time.Unix(1750000000, 0).UTC(),
		Run:        RunRef{Namespace: "burnin", Name: "run1", UID: "uid-1", Profile: "acceptance"},
		Cluster:    &ClusterRef{Name: "spark-lab", UID: "kube-system-uid"},
		Phase:      "Running",
		// Everything the old consumer has never heard of.
		CancelReason:       "",
		CheckpointSequence: 7,
		Summary:            Summary{Passed: 2, Failed: 1, Errored: 3, Skipped: 4},
	}
	raw, err := json.Marshal(current)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}

	var old oldEnvelope
	if err := json.Unmarshal(raw, &old); err != nil {
		t.Fatalf("a pre-change consumer could not decode a current envelope: %v", err)
	}
	// Everything it knew about is intact and unmoved.
	if old.Version != Version || old.DeliveryID != "abc123" || old.Phase != "Running" {
		t.Errorf("the fields an old consumer reads changed: %+v", old)
	}
	if old.Run.UID != "uid-1" || old.Run.Profile != "acceptance" {
		t.Errorf("RunRef moved: %+v", old.Run)
	}
	if old.Summary.Passed != 2 || old.Summary.Failed != 1 {
		t.Errorf("the summary counters an old consumer reads changed: %+v", old.Summary)
	}
}

// The summary must account for every execution, which is the one thing a
// summary is for. Before errored and skipped existed it counted two of the four
// phases and told the consumer to walk Results instead.
func TestSummaryAccountsForEveryExecution(t *testing.T) {
	env := Envelope{
		Summary: Summary{Passed: 2, Failed: 1, Errored: 3, Skipped: 4},
		Results: make([]TestResult, 10),
	}
	total := env.Summary.Passed + env.Summary.Failed + env.Summary.Errored + env.Summary.Skipped
	if int(total) != len(env.Results) {
		t.Errorf("summary totals %d across %d results — a consumer asking 'how many did not "+
			"pass' cannot answer it from the summary", total, len(env.Results))
	}
}

// Progress is additive: an envelope without it decodes and validates, one with
// it round-trips, and an absent progress is not written as a zero.
func TestProgressIsOptionalAndRoundTrips(t *testing.T) {
	bare := validEnvelope()
	raw, err := json.Marshal(bare)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "progress") {
		t.Errorf("an envelope with no progress wrote it anyway: %s", raw)
	}
	var back Envelope
	if err := json.Unmarshal(raw, &back); err != nil || back.Progress != nil {
		t.Fatalf("decoding an envelope without progress: %v, progress %+v", err, back.Progress)
	}

	with := validEnvelope()
	with.Progress = &Progress{PlannedExecutions: 6, Nodes: []string{"spark-a", "spark-b"}, CurrentNodes: []string{"spark-b"}}
	if err := with.Validate(); err != nil {
		t.Fatalf("a well-formed progress fails validation: %v", err)
	}
	raw, err = json.Marshal(with)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"plannedExecutions":6`, `"nodes":["spark-a","spark-b"]`, `"currentNodes":["spark-b"]`} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("envelope %s lacks %s", raw, want)
		}
	}
	back = Envelope{}
	if err := json.Unmarshal(raw, &back); err != nil || back.Progress == nil || back.Progress.PlannedExecutions != 6 {
		t.Fatalf("round trip: %v, progress %+v", err, back.Progress)
	}
}

// A stage's verdict is on the wire, with its overlap sent even when zero — the
// zero is what makes a stage Error, and an absent key would read as "not
// reported". A run without stages sends no stages key at all.
func TestStagesAreOnTheWire(t *testing.T) {
	keysOf := func(e *Envelope) map[string]json.RawMessage {
		t.Helper()
		b, err := json.Marshal(e)
		if err != nil {
			t.Fatalf("Marshal: %v", err)
		}
		var keys map[string]json.RawMessage
		if err := json.Unmarshal(b, &keys); err != nil {
			t.Fatalf("Unmarshal: %v", err)
		}
		return keys
	}

	if _, present := keysOf(validEnvelope())["stages"]; present {
		t.Error("a run without stages sent a stages key; absence is the signal")
	}

	e := validEnvelope()
	e.Phase = "Error"
	e.Stages = []StageResult{{
		Name: "mix", Node: "spark-a", Phase: "Error", Tests: []string{"soak", "health"},
		WindowSeconds: 600, OverlapSeconds: 0, Message: "never ran at the same time",
	}}
	raw, ok := keysOf(e)["stages"]
	if !ok {
		t.Fatal("the envelope carries no stages key")
	}
	var stages []map[string]json.RawMessage
	if err := json.Unmarshal(raw, &stages); err != nil || len(stages) != 1 {
		t.Fatalf("stages = %s (%v)", raw, err)
	}
	for key, want := range map[string]string{
		"name": `"mix"`, "node": `"spark-a"`, "phase": `"Error"`, "tests": `["soak","health"]`,
		"windowSeconds": "600", "overlapSeconds": "0",
	} {
		if got := string(stages[0][key]); got != want {
			t.Errorf("stages[0].%s = %s, want %s", key, got, want)
		}
	}
}

// A reader of v1 must ignore fields it does not know. The envelope only grows
// within a version, so a decoder that rejected an extra property would break on
// the first additive change. This pins that the contract types themselves are
// tolerant: no custom UnmarshalJSON may start refusing unknowns.
func TestEnvelopeDecodeIgnoresUnknownFields(t *testing.T) {
	doc := `{
	  "version": "` + Version + `",
	  "baseline": false,
	  "deliveryId": "d1",
	  "reason": "Checkpoint",
	  "sentAt": "2026-01-02T03:04:05Z",
	  "run": {"namespace": "ns", "name": "r", "uid": "u1", "futureRunField": 1},
	  "phase": "Running",
	  "futureTopLevel": {"a": [1, 2]},
	  "results": [{"name": "t", "kind": "k", "phase": "Passed", "futureResultField": "x",
	    "violations": [{"index": 0, "metric": "m", "cause": "Measurement", "kind": "k", "futureViolationField": true}]}],
	  "summary": {"passed": 1, "failed": 0, "errored": 0, "skipped": 0, "futureCounter": 9}
	}`
	var env Envelope
	if err := json.Unmarshal([]byte(doc), &env); err != nil {
		t.Fatalf("a v1 envelope with extra fields must decode: %v", err)
	}
	if err := env.Validate(); err != nil {
		t.Fatalf("extra fields must not affect validation: %v", err)
	}
	if env.Run.UID != "u1" || env.Summary.Passed != 1 || env.Results[0].Violations[0].Metric != "m" {
		t.Fatalf("known fields were not decoded alongside unknown ones: %+v", env)
	}
}

// Tolerant on fields, closed on the major version.
func TestValidateRefusesNewerSchemaMajor(t *testing.T) {
	base := Envelope{
		Version: Version, DeliveryID: "d", Reason: ReasonCheckpoint,
		SentAt: time.Unix(1, 0), Run: RunRef{UID: "u"},
	}
	if err := base.Validate(); err != nil {
		t.Fatalf("absent schemaVersion (older release) must be readable: %v", err)
	}
	base.SchemaVersion = SchemaVersion
	if err := base.Validate(); err != nil {
		t.Fatalf("current schemaVersion must be readable: %v", err)
	}
	for _, v := range []string{"v" + strconv.Itoa(SchemaMajor+1), "v10", "2", "v", "v0", "v01", "v1.1", "V1", "v-1", "v99999999999999999999"} {
		base.SchemaVersion = v
		if err := base.Validate(); err == nil || !strings.Contains(err.Error(), "schemaVersion") {
			t.Errorf("schemaVersion %q must be refused, got %v", v, err)
		}
	}
}

func TestParseSchemaMajor(t *testing.T) {
	for in, want := range map[string]int{"": 1, "v1": 1, "v2": 2, "v12": 12} {
		got, err := ParseSchemaMajor(in)
		if err != nil || got != want {
			t.Errorf("ParseSchemaMajor(%q) = %d, %v; want %d", in, got, err, want)
		}
	}
	if SchemaVersion != "v"+strconv.Itoa(SchemaMajor) {
		t.Fatalf("SchemaVersion %q and SchemaMajor %d disagree", SchemaVersion, SchemaMajor)
	}
}

// DecodeEnvelope is the reader every consumer should use: it ignores unknown
// fields and refuses a newer major instead of half-reading it.
func TestDecodeEnvelopeRejectsUnknownMajor(t *testing.T) {
	doc := func(v string) []byte {
		return []byte(`{"version":"` + Version + `","schemaVersion":"` + v + `","deliveryId":"d","reason":"Checkpoint",` +
			`"sentAt":"2026-01-02T03:04:05Z","run":{"namespace":"n","name":"r","uid":"u"},"phase":"Running",` +
			`"summary":{"passed":0,"failed":0,"errored":0,"skipped":0},"futureField":1}`)
	}
	if _, err := DecodeEnvelope(doc(SchemaVersion)); err != nil {
		t.Fatalf("a current envelope with an unknown field must decode: %v", err)
	}
	if _, err := DecodeEnvelope(doc("v2")); err == nil {
		t.Fatal("a v2 envelope decoded; a reader of v1 must refuse it")
	}
}

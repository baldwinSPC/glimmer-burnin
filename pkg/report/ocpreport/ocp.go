// Package ocpreport renders a burn-in run as OCP Test and Validation
// diagnostic output (ocp-diag, output specification v2.0): JSON Lines, one
// artifact per line, starting with the schema version.
//
// # Mapping
//
//	run                     -> testRunStart ... testRunEnd
//	each test result        -> one test step (testStepStart ... testStepEnd)
//	numeric/other metric    -> measurement (+ validators for satisfied gates)
//	Passed                  -> step COMPLETE, diagnosis PASS
//	Failed                  -> step COMPLETE, diagnosis FAIL (one per violation)
//	Error / unrecognised    -> step ERROR with an error artifact, NO diagnosis
//	Skipped                 -> step SKIP
//
// # Error is never a Fail, and nothing unjudged is a Pass
//
// The run-level pair follows the same rule. COMPLETE+PASS is emitted only when
// the run is final, gated something (not a baseline sweep), and every result
// passed or was skipped. A run that was not final, or in which a test errored
// and nothing failed outright, is ERROR+NOT_APPLICABLE: the hardware was not
// fully judged. A baseline sweep that would otherwise pass is SKIP+
// NOT_APPLICABLE with a warning log, because it gated nothing.
//
// Nothing is fabricated: hardwareInfo fields not captured are omitted, and a
// measurement whose runner gave no value is not emitted.
package ocpreport

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strconv"
	"time"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/report"
)

// Renderer renders ocp-diag JSONL.
type Renderer struct{}

func (Renderer) Name() string        { return "ocp" }
func (Renderer) ContentType() string { return "application/x-ndjson" }

// Spec version this renderer targets.
const (
	specMajor = 2
	specMinor = 0
)

type line map[string]any

type emitter struct {
	buf bytes.Buffer
	seq int
	ts  time.Time
}

func (e *emitter) emit(at time.Time, artifact line) error {
	if at.IsZero() {
		at = e.ts
	}
	artifact["sequenceNumber"] = e.seq
	artifact["timestamp"] = at.UTC().Format("2006-01-02T15:04:05.000000Z")
	e.seq++
	b, err := json.Marshal(artifact)
	if err != nil {
		return err
	}
	e.buf.Write(b)
	e.buf.WriteByte('\n')
	return nil
}

// Render produces one ocp-diag document for the whole run.
func (Renderer) Render(in report.Input) ([]report.Output, error) {
	verdict, final := in.Verdict()
	if verdict == nil || verdict.Run.UID == "" {
		return nil, fmt.Errorf("no run to render")
	}
	e := &emitter{ts: verdict.SentAt}
	var firstErr error
	emit := func(at time.Time, a line) {
		if err := e.emit(at, a); err != nil && firstErr == nil {
			firstErr = err
		}
	}

	emit(time.Time{}, line{"schemaVersion": line{"major": specMajor, "minor": specMinor}})

	params := line{
		"runNamespace": verdict.Run.Namespace,
		"runName":      verdict.Run.Name,
		"runUid":       verdict.Run.UID,
		"phase":        verdict.Phase,
		"final":        final,
		"baseline":     verdict.Baseline,
	}
	if verdict.Run.Profile != "" {
		params["profile"] = verdict.Run.Profile
	}
	start := line{
		"name":        "glimmer-burnin",
		"version":     in.Meta.Version,
		"commandLine": "burnin report --format ocp",
		"parameters":  params,
	}
	if dut := dutInfo(verdict, in.Nodes); dut != nil {
		start["dutInfo"] = dut
	}
	emit(time.Time{}, line{"testRunArtifact": line{"testRunStart": start}})

	if verdict.Baseline {
		emit(time.Time{}, runLog("WARNING", "baseline sweep: measurement only, no thresholds were applied; this is not a certification"))
	}
	if !final {
		emit(time.Time{}, runLog("WARNING", "the run had not finished ("+verdict.Phase+"); the verdict is not final"))
	}

	var anyFail, anyErr, anyPass bool
	for i, r := range verdict.Results {
		id := strconv.Itoa(i)
		step := func(at time.Time, a line) {
			a["testStepId"] = id
			emit(at, line{"testStepArtifact": a})
		}
		startedAt, finishedAt := ts(r.StartedAt), ts(r.FinishedAt)
		step(startedAt, line{"testStepStart": line{"name": stepName(r)}})

		for _, k := range sortedKeys(r.Metrics) {
			if m := measurement(r, k); m != nil {
				step(finishedAt, line{"measurement": m})
			}
		}
		for _, a := range r.Artifacts {
			if a.Dropped != "" || a.ConfigMap == "" {
				continue
			}
			f := line{
				"displayName": a.Name,
				"uri":         "configmap://" + a.ConfigMap + "/" + a.Key,
				"isSnapshot":  true,
			}
			if a.MediaType != "" {
				f["contentType"] = a.MediaType
			}
			step(finishedAt, line{"file": f})
		}

		status := "COMPLETE"
		switch r.Phase {
		case "Passed":
			anyPass = true
			step(finishedAt, line{"diagnosis": line{"verdict": "pass", "type": "PASS"}})
		case "Failed":
			anyFail = true
			if len(r.Violations) == 0 {
				d := line{"verdict": "threshold-violation", "type": "FAIL"}
				if r.Message != "" {
					d["message"] = r.Message
				}
				step(finishedAt, line{"diagnosis": d})
			}
			for _, v := range r.Violations {
				d := line{"verdict": "violation-" + v.Metric, "type": "FAIL"}
				msg := v.Reason
				if v.Cause != "" {
					msg = "[" + v.Cause + "] " + msg
				}
				if msg != "" {
					d["message"] = msg
				}
				step(finishedAt, line{"diagnosis": d})
			}
		case "Skipped":
			status = "SKIP"
		default:
			// Error, and any phase this build does not recognise: the
			// hardware was not judged, so no diagnosis is emitted at all.
			anyErr = true
			status = "ERROR"
			sym, msg := "test-error", r.Message
			if r.Phase != "Error" {
				sym = "unrecognised-phase"
				msg = fmt.Sprintf("unrecognised phase %q: reported as an error, not a pass. %s", r.Phase, r.Message)
			}
			er := line{"symptom": sym}
			if msg != "" {
				er["message"] = msg
			}
			step(finishedAt, line{"error": er})
		}
		for _, ne := range r.NotEvaluated {
			step(finishedAt, line{"log": line{
				"severity": "WARNING",
				"message":  "threshold on " + ne.Metric + " was NOT evaluated: " + ne.Reason,
			}})
		}
		step(finishedAt, line{"testStepEnd": line{"status": status}})
	}

	runStatus, runResult := "COMPLETE", "PASS"
	switch {
	case !final:
		runStatus, runResult = "ERROR", "NOT_APPLICABLE"
	case anyFail:
		runResult = "FAIL"
	case anyErr:
		runStatus, runResult = "ERROR", "NOT_APPLICABLE"
	case !anyPass || verdict.Baseline:
		runStatus, runResult = "SKIP", "NOT_APPLICABLE"
	}
	emit(time.Time{}, line{"testRunArtifact": line{"testRunEnd": line{"status": runStatus, "result": runResult}}})

	if firstErr != nil {
		return nil, firstErr
	}
	return []report.Output{{Filename: "ocp-diag.jsonl", Data: e.buf.Bytes()}}, nil
}

func runLog(sev, msg string) line {
	return line{"testRunArtifact": line{"log": line{"severity": sev, "message": msg}}}
}

func ts(t *time.Time) time.Time {
	if t == nil {
		return time.Time{}
	}
	return *t
}

func stepName(r contract.TestResult) string {
	n := r.Name
	if len(r.Nodes) > 0 {
		n += " @ "
		for i, node := range r.Nodes {
			if i > 0 {
				n += ","
			}
			n += node
		}
	}
	return n
}

// measurement emits a metric as a number when it parses as one, otherwise as
// the string the runner gave. Satisfied gates on the same metric ride along as
// validators; violated gates are diagnoses, not validators, so a measurement
// is never annotated with a bound it did not meet.
func measurement(r contract.TestResult, name string) line {
	raw := r.Metrics[name]
	m := line{"name": name}
	f, ok := number(raw)
	numeric := ok
	if numeric {
		m["value"] = f
	} else {
		m["value"] = raw
	}
	if len(r.Nodes) > 0 {
		m["metadata"] = line{"nodes": r.Nodes}
	}
	if numeric {
		var vs []line
		for _, g := range r.Applied {
			t := validatorType(g.Comparison)
			if g.Metric != name || t == "" {
				continue
			}
			gv, ok := number(g.Value)
			if !ok {
				continue
			}
			vs = append(vs, line{"type": t, "value": gv, "name": fmt.Sprintf("threshold-%d", g.Index)})
		}
		if len(vs) > 0 {
			m["validators"] = vs
		}
	}
	return m
}

// number parses a finite float. NaN and the infinities are not JSON numbers,
// so they are treated as text rather than allowed to break the document.
func number(s string) (float64, bool) {
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, false
	}
	return f, true
}

func validatorType(c string) string {
	switch contract.Comparison(c) {
	case contract.GTE:
		return "GREATER_THAN_OR_EQUAL"
	case contract.LTE:
		return "LESS_THAN_OR_EQUAL"
	case contract.EQ:
		return "EQUAL"
	case contract.NEQ:
		return "NOT_EQUAL"
	}
	return ""
}

// dutInfo describes the hardware under test from the supplied inventory, and
// only what was captured.
func dutInfo(v *contract.Envelope, nodes []report.NodeInfo) line {
	if len(nodes) == 0 {
		return nil
	}
	var hw []line
	var sw []line
	for _, n := range nodes {
		for _, g := range n.GPUs {
			h := line{
				"hardwareInfoId": fmt.Sprintf("%s/gpu%d", n.Name, g.Index),
				"name":           orStr(g.Model, fmt.Sprintf("gpu%d", g.Index)),
				"computerSystem": n.Name,
				"partType":       "GPU",
			}
			if g.Serial != "" {
				h["serialNumber"] = g.Serial
			}
			if g.PCIBusID != "" {
				h["location"] = g.PCIBusID
			}
			hw = append(hw, h)
			if g.DriverVer != "" {
				sw = append(sw, line{
					"softwareInfoId": fmt.Sprintf("%s/gpu%d/driver", n.Name, g.Index),
					"name":           "gpu-driver", "computerSystem": n.Name,
					"version": g.DriverVer, "softwareType": "FIRMWARE",
				})
			}
		}
		for _, nic := range n.NICs {
			h := line{
				"hardwareInfoId": n.Name + "/nic/" + nic.Name,
				"name":           orStr(nic.Model, nic.Name),
				"computerSystem": n.Name,
				"partType":       "NIC",
			}
			hw = append(hw, h)
		}
		if n.Kernel != "" {
			sw = append(sw, line{"softwareInfoId": n.Name + "/kernel", "name": "kernel",
				"computerSystem": n.Name, "version": n.Kernel, "softwareType": "SYSTEM"})
		}
	}
	d := line{"dutInfoId": v.Run.Namespace + "/" + v.Run.Name, "name": v.Run.Name}
	if len(hw) > 0 {
		d["hardwareInfos"] = hw
	}
	if len(sw) > 0 {
		d["softwareInfos"] = sw
	}
	return d
}

func orStr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func sortedKeys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
)

// The RVS JSON result document, as the project documents it
// (docs/schemas/<module>.schema at the pinned commit, and the writer in
// rvslib/src/rvsliblogger.cpp):
//
//	{
//	  "version": "1.0",
//	  "<module>": {
//	    "<action name>": [ { "gpu_id": "...", "gpu_index": "...", ..., "pass": "true" }, ... ]
//	  }
//	}
//
// Every leaf is a string. The reader below is a tolerant walker: it keys on
// the module name and the shape "object of arrays of objects", ignores every
// key it has no use for, and treats an unexpected shape as ABSENCE of a result
// rather than as a crash — so a point release that adds a field degrades
// nothing, and one that reshapes the document ends in an Error, never a pass.

// record is one result object, every value flattened to the string RVS writes.
type record map[string]string

// doc is a parsed result document: records grouped by module.
type doc struct {
	version string
	modules map[string][]record
}

// errNoDocument is returned for anything that is not a JSON object.
var errNoDocument = errors.New("not a JSON object")

// parseDoc reads a document whose top-level keys are module names. It is
// parseDocActions with no action map.
func parseDoc(raw []byte) (*doc, error) { return parseDocActions(raw, nil) }

// parseDocActions reads a result document as RVS rocm-7.2.4 really writes it,
// which is NOT the documented shape once a config has more than one action.
// Captured on a gfx1151 part (testdata/gfx1151/), and read from the writer
// (rvslib/src/rvsliblogger.cpp):
//
//   - JsonStartNodeCreate writes `{"version":"1.0","<module>":{` ONCE, keyed by
//     the FIRST action's module. Every later action is appended inside that
//     object as `"<action name>":[...]`, so a gpup+mem run puts the mem
//     records under "gpup".
//   - JsonEndNodeCreate (`}` `}`) runs once per action, so an N-action file is
//     one complete JSON object followed by N-1 surplus `}` pairs.
//
// So the first JSON value is decoded and the rest of the file must be only
// surplus closing braces: anything else after it is not a document. And each
// action's records are attributed through actions (action name -> module, from
// the config this run passed with -c); an action not in the map is attributed
// to the key it sits under, which is right for a one-action file. A record
// attributed to the wrong module leaves the right one with no records, which
// is an Error, never a pass.
func parseDocActions(raw []byte, actions map[string]string) (*doc, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return nil, errors.New("empty")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	var top map[string]json.RawMessage
	if err := dec.Decode(&top); err != nil {
		// RVS streams the file as it goes and closes the braces at the end, so
		// a run that was killed leaves invalid JSON. That is not a result.
		return nil, fmt.Errorf("%w: %v", errNoDocument, err)
	}
	if top == nil { // "null" unmarshals into a nil map without an error
		return nil, errNoDocument
	}
	rest := raw[dec.InputOffset():]
	if len(bytes.Trim(rest, "} \t\r\n")) != 0 {
		return nil, fmt.Errorf("%w: unexpected content after the document: %.40q", errNoDocument, rest)
	}
	d := &doc{modules: map[string][]record{}}
	for key, val := range top {
		if key == "version" {
			var v string
			if json.Unmarshal(val, &v) == nil {
				d.version = v
			}
			continue
		}
		var acts map[string]json.RawMessage
		if json.Unmarshal(val, &acts) != nil {
			continue // not a module object
		}
		for name, av := range acts {
			mod := strings.ToLower(key)
			if m, ok := actions[name]; ok {
				mod = m
			}
			d.modules[mod] = append(d.modules[mod], recordsOf(av)...)
		}
	}
	return d, nil
}

// recordsOf accepts the documented array of objects and, tolerantly, a single
// object.
func recordsOf(raw json.RawMessage) []record {
	var arr []map[string]any
	if json.Unmarshal(raw, &arr) != nil {
		var one map[string]any
		if json.Unmarshal(raw, &one) != nil {
			return nil
		}
		arr = []map[string]any{one}
	}
	out := make([]record, 0, len(arr))
	for _, o := range arr {
		r := record{}
		for k, v := range o {
			switch x := v.(type) {
			case string:
				r[k] = x
			case bool:
				r[k] = strconv.FormatBool(x)
			case float64:
				r[k] = strconv.FormatFloat(x, 'f', -1, 64)
			case map[string]any:
				r[k] = "{}" // present, structured (gpup "properties")
			}
		}
		out = append(out, r)
	}
	return out
}

// passOf reads a record's "pass". RVS writes the strings "true" and "false";
// a JSON boolean is accepted too. Anything else — absent, empty, "NA" — is
// reported as unjudged and NEVER defaulted: a record that does not say it
// passed has not passed.
func passOf(r record) (pass, ok bool) {
	switch strings.ToLower(strings.TrimSpace(r["pass"])) {
	case "true":
		return true, true
	case "false":
		return false, true
	}
	return false, false
}

// leadingFloat reads the number a throughput string starts with ("12.233",
// "12.233 GBps"). "NA" and anything else unparsable is not a measurement.
func leadingFloat(s string) (float64, bool) {
	f := strings.Fields(s)
	if len(f) == 0 {
		return 0, false
	}
	v, err := strconv.ParseFloat(f[0], 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
		return 0, false
	}
	return v, true
}

type status int

const (
	stPass status = iota
	stFail
	stError
)

func (s status) String() string {
	switch s {
	case stPass:
		return "pass"
	case stFail:
		return "fail"
	}
	return "error"
}

// modResult is one module's outcome.
type modResult struct {
	name    string
	status  status
	reason  string
	records int // result records the module produced; 0 means it never ran
	// memErrors is mem's summed error count; only meaningful when hasMemErrors.
	memErrors    int64
	hasMemErrors bool
}

// evaluation is every module's outcome plus the device roster.
type evaluation struct {
	results []modResult
	roster  []string
}

func (e evaluation) byName(m string) (modResult, bool) {
	for _, r := range e.results {
		if r.name == m {
			return r, true
		}
	}
	return modResult{}, false
}

// evaluate judges every module the plan asked for. A module is Pass only when
// it positively produced the evidence its class requires; everything short of
// that is Error, and an observed failure is Fail.
func evaluate(d *doc, p plan) evaluation {
	ev := evaluation{roster: rosterOf(d)}
	for _, m := range p.modules {
		recs := d.modules[m]
		r := modResult{name: m, records: len(recs)}
		switch {
		case len(recs) == 0:
			r.status = stError
			r.reason = "RVS wrote no result for this module (it did not run, or its output was not recorded)"
		case m == modGPUP:
			r = judgeRoster(r, recs)
		default:
			r = judgeModule(r, m, recs, ev.roster)
		}
		ev.results = append(ev.results, r)
	}
	return ev
}

func rosterOf(d *doc) []string {
	seen := map[string]bool{}
	var out []string
	for _, r := range d.modules[modGPUP] {
		if id := strings.TrimSpace(r["gpu_id"]); id != "" && !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	sort.Strings(out)
	return out
}

func judgeRoster(r modResult, recs []record) modResult {
	n := 0
	for _, rec := range recs {
		if strings.TrimSpace(rec["gpu_id"]) != "" && rec["properties"] != "" {
			n++
		}
	}
	if n == 0 {
		r.status = stError
		r.reason = "gpup listed no device with properties, so RVS saw no GPU to test"
		return r
	}
	r.status = stPass
	return r
}

// judgeModule applies the per-class rules. Failure outranks error within a
// module for the same reason it does across them: partial evidence does not
// erase a fault that was observed.
func judgeModule(r modResult, m string, recs []record, roster []string) modResult {
	spec := moduleSpecs[m]
	var failed, problems []string
	covered := map[string]bool{}
	measured := 0

	for _, rec := range recs {
		id := strings.TrimSpace(rec["gpu_id"])
		if msg := strings.TrimSpace(rec["err"]); msg != "" {
			problems = append(problems, fmt.Sprintf("%s reported an error: %s", who(id), msg))
			continue
		}
		switch spec.class {
		case classVerdict:
			pass, ok := passOf(rec)
			if !ok {
				problems = append(problems, fmt.Sprintf("%s has no readable pass value (%q)", who(id), rec["pass"]))
				continue
			}
			if m == modMem {
				n, err := strconv.ParseInt(strings.TrimSpace(rec["errors"]), 10, 64)
				if err != nil {
					problems = append(problems, fmt.Sprintf("%s has no readable error count (%q)", who(id), rec["errors"]))
					continue
				}
				r.memErrors += n
				r.hasMemErrors = true
				// RVS derives pass from errors == 0 (rvs_memworker.cpp), so a
				// record saying otherwise contradicts itself. A contradiction
				// is not evidence of health.
				if pass && n != 0 {
					problems = append(problems, fmt.Sprintf("%s reports pass with %d errors", who(id), n))
					continue
				}
			}
			if !pass {
				failed = append(failed, who(id))
			}
			if id != "" {
				covered[id] = true
			}
			measured++
		case classMeasure:
			if !hasMeasurement(rec) {
				problems = append(problems, fmt.Sprintf("%s has no measured throughput (%q)", who(id), rec["throughput"]))
				continue
			}
			if id != "" {
				covered[id] = true
			}
			measured++
		}
	}

	if spec.class == classMeasure && measured == 0 && len(problems) == 0 {
		problems = append(problems, "no record carries a measurement")
	}
	if spec.perDevice && len(roster) > 0 {
		var missing []string
		for _, id := range roster {
			if !covered[id] {
				missing = append(missing, id)
			}
		}
		if len(missing) > 0 {
			problems = append(problems, "no result for GPU "+strings.Join(missing, ", ")+" that gpup listed")
		}
	}

	switch {
	case len(failed) > 0:
		r.status = stFail
		r.reason = "failed on " + strings.Join(failed, ", ")
	case len(problems) > 0:
		r.status = stError
		r.reason = strings.Join(firstN(problems, 3), "; ")
	default:
		r.status = stPass
	}
	return r
}

func hasMeasurement(rec record) bool {
	_, ok := leadingFloat(rec["throughput"])
	return ok
}

func who(id string) string {
	if id == "" {
		return "a record with no gpu_id"
	}
	return "GPU " + id
}

func firstN(s []string, n int) []string {
	if len(s) <= n {
		return s
	}
	return append(append([]string(nil), s[:n]...), fmt.Sprintf("and %d more", len(s)-n))
}

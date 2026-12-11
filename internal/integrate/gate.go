// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package integrate

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
)

// SerialMetrics are the fingerprint-probe metrics whose values are SHA-256
// digests of hardware serials. Each is a label: one digest, or a comma-separated
// list, never the serial itself.
var SerialMetrics = map[string]string{
	"gpuSerialDigests":   "gpu",
	"systemSerialDigest": "system",
	"boardSerialDigest":  "board",
	"nvmeSerialDigests":  "nvme",
	"dimmSerialDigests":  "dimm",
}

// placeholderSerials are the strings firmware reports for a serial nobody
// programmed. The probe never digests one, so neither may a lookup: every such
// board would otherwise look like the same board.
var placeholderSerials = map[string]bool{
	"to be filled by o.e.m.": true, "default string": true, "not specified": true,
	"system serial number": true, "none": true, "0": true, "0123456789": true,
	"n/a": true, "na": true, "unknown": true, "not applicable": true,
}

// SerialDigest digests a serial exactly as the fingerprint probe does: trim,
// SHA-256, first 16 hex. It returns "" for an empty or placeholder serial.
func SerialDigest(serial string) string {
	serial = strings.TrimSpace(serial)
	if serial == "" || placeholderSerials[strings.ToLower(serial)] {
		return ""
	}
	sum := sha256.Sum256([]byte(serial))
	return hex.EncodeToString(sum[:])[:16]
}

// GateAnswer is what a serial gate says.
type GateAnswer string

const (
	GatePass    GateAnswer = "pass"
	GateFail    GateAnswer = "fail"
	GateUnknown GateAnswer = "unknown"
)

// GateResult explains an answer.
type GateResult struct {
	Answer GateAnswer
	Node   string
	// Kind is which serial matched (gpu, system, board, nvme, dimm).
	Kind    string
	Outcome Outcome
	RunUID  string
	At      time.Time
	Reason  string
}

// Gate answers pass, fail or unknown for a serial from stored envelopes.
//
// It adds no new store and no new envelope field. The mapping from serial to
// node is the digest the fingerprint probe already puts in its result metrics,
// and the verdict is Latest over the same envelopes:
//
//  1. Digest the serial the way the probe does.
//  2. Per node, take the most recent envelope whose result for that node carries
//     any serial digest. That sighting is the node's current inventory: a card
//     moved to another node is attributed to where it was last seen.
//  3. The serial must be in exactly one node's current inventory. None, or
//     several, is unknown.
//  4. The answer is that node's latest verdict: passed is pass, failed is fail,
//     and everything else (inconclusive, measured) is unknown, because the gate
//     answers pass only for hardware a run actually certified.
//
// scan calls fn for every stored envelope; history.Store.Scan has this shape.
func Gate(scan func(fn func(*contract.Envelope) error) error, serial string) (GateResult, error) {
	digest := SerialDigest(serial)
	if digest == "" {
		return GateResult{}, fmt.Errorf("the serial is empty or a firmware placeholder; it identifies no hardware")
	}

	type sighting struct {
		at      time.Time
		digests map[string]string // digest -> kind
	}
	current := map[string]sighting{}
	var terminal []*contract.Envelope
	seenAny := false
	err := scan(func(e *contract.Envelope) error {
		seenAny = true
		if IsTerminal(e) {
			terminal = append(terminal, e)
		}
		for _, r := range e.Results {
			ds := map[string]string{}
			for metric, kind := range SerialMetrics {
				for _, d := range strings.Split(r.Metrics[metric], ",") {
					if d = strings.TrimSpace(d); d != "" && d != "n/a" {
						ds[d] = kind
					}
				}
			}
			if len(ds) == 0 {
				continue
			}
			for _, n := range r.Nodes {
				if n != "" && !e.SentAt.Before(current[n].at) {
					current[n] = sighting{at: e.SentAt, digests: ds}
				}
			}
		}
		return nil
	})
	if err != nil {
		return GateResult{}, err
	}
	if !seenAny {
		return GateResult{Answer: GateUnknown, Reason: "the history holds no envelopes"}, nil
	}

	var nodes []string
	for n, s := range current {
		if _, ok := s.digests[digest]; ok {
			nodes = append(nodes, n)
		}
	}
	sort.Strings(nodes)
	switch len(nodes) {
	case 0:
		return GateResult{Answer: GateUnknown, Reason: "no node's recorded inventory carries this serial (the probe must have run and been ingested)"}, nil
	case 1:
	default:
		return GateResult{Answer: GateUnknown, Reason: fmt.Sprintf("the serial is in the current inventory of %d nodes (%s); refusing to pick one", len(nodes), strings.Join(nodes, ", "))}, nil
	}
	node := nodes[0]
	res := GateResult{Node: node, Kind: current[node].digests[digest]}

	verdicts, _ := Latest(terminal)
	v, ok := verdicts[node]
	if !ok {
		res.Answer, res.Reason = GateUnknown, "node "+node+" has no terminal verdict in the history"
		return res, nil
	}
	res.Outcome, res.RunUID, res.At = v.Outcome, v.RunUID, v.SentAt
	switch v.Outcome {
	case OutcomePassed:
		res.Answer = GatePass
	case OutcomeFailed:
		res.Answer = GateFail
	default:
		res.Answer, res.Reason = GateUnknown, "node "+node+"'s latest verdict is "+string(v.Outcome)
	}
	return res, nil
}

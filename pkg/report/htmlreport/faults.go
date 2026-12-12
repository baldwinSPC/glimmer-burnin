package htmlreport

import (
	"fmt"
	"math"
	"sort"
	"strconv"

	"github.com/baldwinSPC/glimmer-burnin/pkg/report"
)

// Fault timeline: when each fault counter first moved, per node.
//
// A counter that is non-zero in the verdict says the hardware misbehaved; it
// does not say when, and "during the first hour" and "in the last minute" send
// an engineer to different places. The checkpoints say. Resolution is one
// checkpoint: the row names the first delivery in which the counter was higher
// than in the one before it, which bounds the event, it does not time it.

// faultCounters are the registered counters that count something going wrong.
// Cumulative by construction (Sum, or a monotone lifetime counter), so a rise
// between checkpoints is a new event.
var faultCounters = []string{
	"eccErrors", "memoryErrors", "xidEvents", "remappedRows", "pcieReplayErrors",
	"ioErrors", "linkErrorEvents", "throttleEvents", "throttledSamples", "kernelFatalErrors",
}

type faultRow struct {
	Node, Test, Counter string
	Checkpoint          string
	At                  string
	From, To            string
	Note                string
}

func buildFaults(in report.Input) []faultRow {
	cps := in.Checkpoints()
	if len(cps) == 0 {
		return nil
	}
	type key struct{ node, test, counter string }
	last := map[key]float64{}
	seen := map[key]bool{}
	done := map[key]bool{}
	var rows []faultRow
	for _, cp := range cps {
		for _, r := range cp.Results {
			node := resultLabel(r)
			for _, c := range faultCounters {
				raw, ok := r.Metrics[c]
				if !ok {
					continue
				}
				v, err := strconv.ParseFloat(raw, 64)
				if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
					continue // "n/a" and the like: not a reading
				}
				k := key{node, r.Name, c}
				prev, had := last[k], seen[k]
				last[k], seen[k] = v, true
				if done[k] {
					continue
				}
				row := faultRow{Node: node, Test: r.Name, Counter: c,
					Checkpoint: fmt.Sprintf("%d", cp.CheckpointSequence),
					At:         cp.SentAt.UTC().Format(timeLayoutShort + ":05 UTC"), To: num(v)}
				switch {
				case !had && v > 0:
					// Nothing earlier to compare with: it moved before we looked.
					row.From, row.Note = "—", "already non-zero at the first checkpoint; it rose earlier"
				case had && v > prev:
					row.From = num(prev)
				default:
					continue
				}
				done[k] = true
				rows = append(rows, row)
			}
		}
	}
	sort.SliceStable(rows, func(i, j int) bool {
		if rows[i].Node != rows[j].Node {
			return rows[i].Node < rows[j].Node
		}
		return false // keep checkpoint order within a node
	})
	return rows
}

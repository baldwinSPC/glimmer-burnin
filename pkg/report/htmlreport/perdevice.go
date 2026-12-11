package htmlreport

import (
	"encoding/json"
	"fmt"
	"sort"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/report"
)

// Per-GPU breakdown.
//
// A Node verdict is gated on the WORST device and the envelope carries only
// that folded figure, so the envelope alone can say how many devices were
// measured, which one was worst in the last window, and how far apart they
// were (the spread metrics). The per-device readings themselves ride in the
// per-device.json artifact, whose payload the caller must supply in
// Input.Artifacts. When it did not, the table says the readings were not
// supplied; it never reconstructs them from the fold.

const perDeviceArtifact = report.PerDeviceArtifact

type deviceBlock struct {
	Node, Test string
	// Folded are the device-folded facts the envelope itself carries.
	Folded []kv
	// Tables are one per per-device.json supplied; a segmented soak has one
	// per window.
	Tables []deviceTable
	// Note says what is missing, when something is.
	Note string
}

type deviceTable struct {
	Title   string
	Columns []string
	Rows    []deviceRow
}

type deviceRow struct {
	Index string
	Bus   string
	Name  string
	Cells []string
	Worst bool
}

type deviceJSON struct {
	Index    int                 `json:"index"`
	PCIBusID string              `json:"pciBusId"`
	Name     string              `json:"name"`
	Values   map[string]*float64 `json:"values"`
}

func buildDevices(v report.View, artifacts []report.Artifact) []deviceBlock {
	var out []deviceBlock
	for _, n := range v.Nodes {
		for _, r := range n.Results {
			b, ok := deviceBlockOf(n.Name, r, artifacts)
			if ok {
				out = append(out, b)
			}
		}
	}
	return out
}

func deviceBlockOf(node string, r contract.TestResult, artifacts []report.Artifact) (deviceBlock, bool) {
	b := deviceBlock{Node: node, Test: r.Name}
	for _, k := range []string{"deviceCount", "worstDeviceIndex", "worstDevicePciBusId", "deviceHomogeneous"} {
		if val, ok := r.Metrics[k]; ok {
			b.Folded = append(b.Folded, kv{Key: k, Value: val})
		}
	}
	var spreads []string
	for k := range r.Metrics {
		if contract.IsSpreadMetric(k) {
			spreads = append(spreads, k)
		}
	}
	sort.Strings(spreads)
	for _, k := range spreads {
		b.Folded = append(b.Folded, kv{Key: k, Value: r.Metrics[k]})
	}

	referenced := false
	for _, a := range r.Artifacts {
		if a.Name == perDeviceArtifact && a.Dropped == "" {
			referenced = true
		}
	}
	var payloads []report.Artifact
	for _, a := range artifacts {
		if a.Name == perDeviceArtifact && a.Node == node && a.Test == r.Name {
			payloads = append(payloads, a)
		}
	}
	if len(b.Folded) == 0 && !referenced && len(payloads) == 0 {
		return b, false
	}

	worst := ""
	if w, ok := r.Metrics["worstDeviceIndex"]; ok {
		worst = w
	}
	for i, a := range payloads {
		title := "Per-device readings"
		if len(payloads) > 1 {
			title = fmt.Sprintf("Per-device readings, window %d of %d", i+1, len(payloads))
		}
		t, err := parseDeviceTable(a.Payload, title, worst, len(payloads) == 1)
		if err != nil {
			b.Note = "A per-device.json was supplied but could not be read: " + err.Error()
			continue
		}
		b.Tables = append(b.Tables, t)
	}
	if len(b.Tables) == 0 && b.Note == "" {
		if referenced {
			b.Note = "This test recorded a per-device table, but it was not supplied to the renderer, so only the folded figures above are shown."
		} else {
			b.Note = "No per-device table was recorded; only the folded figures above are available."
		}
	}
	return b, true
}

func parseDeviceTable(payload []byte, title, worst string, markWorst bool) (deviceTable, error) {
	var devs []deviceJSON
	if err := json.Unmarshal(payload, &devs); err != nil {
		return deviceTable{}, err
	}
	cols := map[string]bool{}
	for _, d := range devs {
		for k := range d.Values {
			cols[k] = true
		}
	}
	t := deviceTable{Title: title}
	for k := range cols {
		t.Columns = append(t.Columns, k)
	}
	sort.Strings(t.Columns)
	sort.SliceStable(devs, func(i, j int) bool { return devs[i].Index < devs[j].Index })
	for _, d := range devs {
		row := deviceRow{
			Index: fmt.Sprintf("%d", d.Index), Bus: d.PCIBusID, Name: d.Name,
			// worstDeviceIndex names the LAST window's device; with several
			// windows it is not this table's worst, so it is not marked.
			Worst: markWorst && worst != "" && worst == fmt.Sprintf("%d", d.Index),
		}
		for _, c := range t.Columns {
			p, ok := d.Values[c]
			switch {
			case !ok:
				row.Cells = append(row.Cells, "—")
			case p == nil:
				row.Cells = append(row.Cells, "no reading")
			default:
				row.Cells = append(row.Cells, num(*p))
			}
		}
		t.Rows = append(t.Rows, row)
	}
	return t, nil
}

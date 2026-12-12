package main

import (
	"encoding/json"
	"fmt"
	"io"
)

// Power-shelf readings, timed, for the rack alignment of a Group pulse run
// (#686). A shelf sees the SUM of every tray's load step, which no node can;
// the operator lines these readings up with the pulse window the ranks report
// (pkg/rackpulse). This runner only reads and reports them: it decides nothing,
// as for every other class.
//
// Two outputs:
//
//   - powerShelfPowerPeakW, the highest total over the shelves in any one
//     sample, as evidence;
//   - the power-shelf.jsonl artifact, one line per shelf per sample:
//     {"t": <unix ms on this pod's clock>, "shelf": "<host><@odata.id>", "w": <watts>}.
//     The host is part of the shelf's name so two rack managers that both
//     call their shelf PowerShelves/1 stay two shelves, and two pods reading
//     the same rack manager name the same shelf once.
//
// Redfish is polled every few seconds at best, so a reading says what the
// shelf drew around that moment, never the shape of a millisecond edge.

const (
	shelfArtifact  = "power-shelf.jsonl"
	shelfMediaType = "application/x-ndjson"
	// maxShelfLines keeps the artifact under the operator's 256 KiB
	// per-artifact cap with room to spare (a line is under 100 bytes). A
	// window long enough to exceed it keeps its first readings and says so.
	maxShelfLines = 2000
)

type shelfReading struct {
	shelf string
	watts float64
}

type shelfLine struct {
	T     int64   `json:"t"`
	Shelf string  `json:"shelf"`
	W     float64 `json:"w"`
}

// emitShelfPower prints powerShelfPowerPeakW and fences the timed readings.
// hasShelves says whether the service has power shelves at all.
func emitShelfPower(w io.Writer, host string, hasShelves bool, samples []sample) {
	foldFloat(w, samples, hasShelves, "powerShelfPowerPeakW", func(s sample) (float64, bool) {
		if len(s.shelfPower) == 0 {
			return 0, false
		}
		total := 0.0
		for _, r := range s.shelfPower {
			total += r.watts
		}
		return total, true
	}, false)

	var lines [][]byte
	dropped := 0
	for _, s := range samples {
		for _, r := range s.shelfPower {
			if len(lines) >= maxShelfLines {
				dropped++
				continue
			}
			b, err := json.Marshal(shelfLine{T: s.at.UnixMilli(), Shelf: host + r.shelf, W: r.watts})
			if err != nil {
				continue // a NaN reading; number() never yields one, but never fence invalid JSON
			}
			lines = append(lines, b)
		}
	}
	if len(lines) == 0 {
		return
	}
	if dropped > 0 {
		logf("%s: kept the first %d readings and dropped %d; poll less often for a window this long",
			shelfArtifact, maxShelfLines, dropped)
	}
	fmt.Fprintf(w, "-----BEGIN BURNIN ARTIFACT %s %s-----\n", shelfArtifact, shelfMediaType)
	for _, b := range lines {
		_, _ = w.Write(b)
		_, _ = io.WriteString(w, "\n")
	}
	fmt.Fprintln(w, "-----END BURNIN ARTIFACT-----")
}

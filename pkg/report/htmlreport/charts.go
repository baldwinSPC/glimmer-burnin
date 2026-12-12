package htmlreport

import (
	"fmt"
	stdhtml "html"
	"html/template"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/report"
)

// Series charts: how a metric moved across a run's checkpoints.
//
// What these are, and are not. A checkpoint carries each result's metrics
// folded over everything measured so far, so a "temperature" series is the
// running peak at each checkpoint, not a raw sample stream. The chart says so
// in its own description, because a reader who took it for telemetry would read
// a plateau as a stable device. Nothing is interpolated or smoothed: a point is
// a delivery, and a delivery that did not carry the metric is a gap.
//
// The charts are inline SVG: no script, no font, no request. Identity is never
// carried by colour alone — every series has its own marker shape as well, and
// the same facts are in a data table under each chart.

// chartCategories are the families worth drawing, in document order. A metric
// joins one by the unit its name declares, which is the project's convention
// for naming measurements.
var chartCategories = []string{"Temperature", "Power", "Clock", "Throughput"}

func categoryOf(metric string) string {
	u := contract.UnitOf(metric)
	switch {
	case u == contract.UnitCelsius:
		return "Temperature"
	case u == contract.UnitWatts:
		return "Power"
	case u == contract.UnitMegahertz || strings.Contains(strings.ToLower(metric), "clock"):
		return "Clock"
	}
	switch u {
	case contract.UnitTeraflops, contract.UnitGigaflops, contract.UnitGigabytesPerSecond,
		contract.UnitMegabytesPerSecond, contract.UnitGigabitsPerSecond:
		return "Throughput"
	}
	return ""
}

// seriesColours are the categorical slots of the validated reference palette,
// in fixed order; the dark values live in the template's CSS.
const seriesSlots = 8

var markerNames = []string{"circle", "square", "triangle", "diamond", "cross"}

type chartBlock struct {
	Category string
	Title    string
	Desc     string
	TitleID  string
	DescID   string
	SVG      template.HTML
	Legend   []legendItem
	Columns  []string // series labels
	Rows     []chartRow
	Stats    []chartStat
}

// chartStat is a series in words: what the chart shows, for a reader with no
// graphics.
type chartStat struct {
	Label                 string
	Points                int
	Min, Max, First, Last string
}

type legendItem struct {
	Label  string
	Swatch template.HTML
}

type chartRow struct {
	Label string
	Cells []string
}

type point struct {
	t   time.Time
	seq int
	v   float64
}

type seriesKey struct{ test, metric string }

// buildCharts draws every charted metric that has at least two checkpoints.
func buildCharts(in report.Input) []chartBlock {
	cps := in.Checkpoints()
	if len(cps) < 2 {
		return nil
	}
	data := map[seriesKey]map[string][]point{}
	for _, cp := range cps {
		for _, r := range cp.Results {
			label := resultLabel(r)
			for m, raw := range r.Metrics {
				if categoryOf(m) == "" {
					continue
				}
				f, err := strconv.ParseFloat(raw, 64)
				if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
					continue
				}
				k := seriesKey{r.Name, m}
				if data[k] == nil {
					data[k] = map[string][]point{}
				}
				data[k][label] = append(data[k][label], point{t: cp.SentAt.UTC(), seq: cp.CheckpointSequence, v: f})
			}
		}
	}

	keys := make([]seriesKey, 0, len(data))
	for k, bySeries := range data {
		for _, pts := range bySeries {
			if len(pts) >= 2 {
				keys = append(keys, k)
				break
			}
		}
	}
	sort.Slice(keys, func(i, j int) bool {
		ci, cj := catRank(categoryOf(keys[i].metric)), catRank(categoryOf(keys[j].metric))
		if ci != cj {
			return ci < cj
		}
		if keys[i].test != keys[j].test {
			return keys[i].test < keys[j].test
		}
		return keys[i].metric < keys[j].metric
	})

	var out []chartBlock
	for n, k := range keys {
		out = append(out, drawChart(n, k, data[k]))
	}
	return out
}

func catRank(c string) int {
	for i, n := range chartCategories {
		if n == c {
			return i
		}
	}
	return len(chartCategories)
}

// resultLabel names what a series is about: the node, or the link's endpoints.
func resultLabel(r contract.TestResult) string {
	switch len(r.Nodes) {
	case 0:
		return "(no node)"
	case 1:
		return r.Nodes[0]
	default:
		return strings.Join(r.Nodes, " + ")
	}
}

const (
	cw, ch                 = 640.0, 260.0
	padL, padR, padT, padB = 62.0, 18.0, 14.0, 40.0
	plotW, plotH           = cw - padL - padR, ch - padT - padB
)

func drawChart(n int, k seriesKey, bySeries map[string][]point) chartBlock {
	labels := make([]string, 0, len(bySeries))
	for l := range bySeries {
		labels = append(labels, l)
	}
	sort.Strings(labels)

	var tMin, tMax time.Time
	vMin, vMax := math.Inf(1), math.Inf(-1)
	seqs := map[int]time.Time{}
	for _, l := range labels {
		for _, p := range bySeries[l] {
			if tMin.IsZero() || p.t.Before(tMin) {
				tMin = p.t
			}
			if p.t.After(tMax) {
				tMax = p.t
			}
			vMin, vMax = math.Min(vMin, p.v), math.Max(vMax, p.v)
			seqs[p.seq] = p.t
		}
	}
	if vMin == vMax { // a flat line still needs a plot area
		vMin, vMax = vMin-1, vMax+1
	}
	pad := (vMax - vMin) * 0.08
	lo, hi := vMin-pad, vMax+pad

	x := func(t time.Time) float64 {
		if !tMax.After(tMin) {
			return padL + plotW/2
		}
		return padL + plotW*float64(t.Sub(tMin))/float64(tMax.Sub(tMin))
	}
	y := func(v float64) float64 { return padT + plotH*(1-(v-lo)/(hi-lo)) }

	cat := categoryOf(k.metric)
	unit := string(contract.UnitOf(k.metric))
	b := chartBlock{
		Category: cat,
		Title:    fmt.Sprintf("%s: %s (%s)", cat, k.metric, k.test),
		TitleID:  fmt.Sprintf("chart%d-t", n),
		DescID:   fmt.Sprintf("chart%d-d", n),
		Columns:  labels,
	}

	var d strings.Builder
	fmt.Fprintf(&d, "%s per checkpoint, from %s to %s, for %d series. Each value is the metric folded over everything measured up to that checkpoint, not a raw sample.",
		k.metric, tMin.Format(timeLayoutShort), tMax.Format(timeLayoutShort), len(labels))
	for _, l := range labels {
		pts := bySeries[l]
		first, last := pts[0], pts[len(pts)-1]
		mn, mx := first.v, first.v
		for _, p := range pts {
			mn, mx = math.Min(mn, p.v), math.Max(mx, p.v)
		}
		b.Stats = append(b.Stats, chartStat{Label: l, Points: len(pts), Min: num(mn), Max: num(mx), First: num(first.v), Last: num(last.v)})
		fmt.Fprintf(&d, " %s: %d points, first %s, last %s, range %s to %s.",
			l, len(pts), num(first.v), num(last.v), num(mn), num(mx))
	}
	b.Desc = d.String()

	var s strings.Builder
	fmt.Fprintf(&s, `<svg class="chart" viewBox="0 0 %g %g" role="img" aria-labelledby="%s %s" xmlns="http://www.w3.org/2000/svg">`,
		cw, ch, b.TitleID, b.DescID)
	fmt.Fprintf(&s, `<title id="%s">%s</title><desc id="%s">%s</desc>`,
		b.TitleID, stdhtml.EscapeString(b.Title), b.DescID, stdhtml.EscapeString(b.Desc))

	// Grid and y axis: three ticks, recessive.
	for i := 0; i <= 2; i++ {
		v := lo + (hi-lo)*float64(i)/2
		yy := y(v)
		fmt.Fprintf(&s, `<line class="grid" x1="%.1f" y1="%.1f" x2="%.1f" y2="%.1f"/>`, padL, yy, padL+plotW, yy)
		fmt.Fprintf(&s, `<text class="tick" x="%.1f" y="%.1f" text-anchor="end">%s</text>`, padL-6, yy+4, stdhtml.EscapeString(num(v)))
	}
	fmt.Fprintf(&s, `<line class="axis" x1="%.1f" y1="%.1f" x2="%.1f" y2="%.1f"/>`, padL, padT+plotH, padL+plotW, padT+plotH)
	fmt.Fprintf(&s, `<text class="tick" x="%.1f" y="%.1f" text-anchor="start">%s</text>`, padL, ch-22, tMin.Format(timeLayoutShort))
	if tMax.After(tMin) {
		fmt.Fprintf(&s, `<text class="tick" x="%.1f" y="%.1f" text-anchor="end">%s</text>`, padL+plotW, ch-22, tMax.Format(timeLayoutShort))
	}
	axis := k.metric
	if unit != "" {
		axis += " (" + unit + ")"
	}
	fmt.Fprintf(&s, `<text class="tick" x="%.1f" y="%.1f" text-anchor="middle">%s over time (UTC)</text>`, padL+plotW/2, ch-6, stdhtml.EscapeString(axis))

	for i, l := range labels {
		pts := bySeries[l]
		cls := fmt.Sprintf("s%d", i%seriesSlots)
		var pp []string
		for _, p := range pts {
			pp = append(pp, fmt.Sprintf("%.1f,%.1f", x(p.t), y(p.v)))
		}
		fmt.Fprintf(&s, `<polyline class="line %s" points="%s"/>`, cls, strings.Join(pp, " "))
		for _, p := range pts {
			s.WriteString(marker(markerNames[i%len(markerNames)], cls, x(p.t), y(p.v), 4.5))
		}
		b.Legend = append(b.Legend, legendItem{
			Label: l,
			// Built only from a fixed class name and the marker's numbers.
			//nolint:gosec // G203: no caller-supplied text reaches this markup
			Swatch: template.HTML(fmt.Sprintf(`<svg class="sw" width="22" height="12" viewBox="0 0 22 12" aria-hidden="true"><line class="line %s" x1="0" y1="6" x2="22" y2="6"/>%s</svg>`,
				cls, marker(markerNames[i%len(markerNames)], cls, 11, 6, 4.5))),
		})
	}
	s.WriteString(`</svg>`)
	// Every text node above went through EscapeString or is a number or a
	// formatted time; the rest is fixed markup.
	b.SVG = template.HTML(s.String()) //nolint:gosec // G203: escaped above

	// The same data as a table, ordered by checkpoint sequence.
	var order []int
	for q := range seqs {
		order = append(order, q)
	}
	sort.Ints(order)
	for _, q := range order {
		row := chartRow{Label: fmt.Sprintf("#%d · %s", q, seqs[q].Format(timeLayoutShort))}
		for _, l := range labels {
			cell := "—" // no delivery carried it: a gap, not a zero
			for _, p := range bySeries[l] {
				if p.seq == q {
					cell = num(p.v)
				}
			}
			row.Cells = append(row.Cells, cell)
		}
		b.Rows = append(b.Rows, row)
	}
	return b
}

const timeLayoutShort = "2006-01-02 15:04"

// marker draws one data-point shape. Shape plus colour is the identity.
func marker(shape, cls string, cx, cy, r float64) string {
	switch shape {
	case "square":
		return fmt.Sprintf(`<rect class="pt %s" x="%.1f" y="%.1f" width="%.1f" height="%.1f"/>`, cls, cx-r, cy-r, 2*r, 2*r)
	case "triangle":
		return fmt.Sprintf(`<polygon class="pt %s" points="%.1f,%.1f %.1f,%.1f %.1f,%.1f"/>`, cls, cx, cy-r-1, cx-r-1, cy+r, cx+r+1, cy+r)
	case "diamond":
		return fmt.Sprintf(`<polygon class="pt %s" points="%.1f,%.1f %.1f,%.1f %.1f,%.1f %.1f,%.1f"/>`, cls, cx, cy-r-1.5, cx+r+1.5, cy, cx, cy+r+1.5, cx-r-1.5, cy)
	case "cross":
		return fmt.Sprintf(`<path class="pt x %s" d="M%.1f %.1fL%.1f %.1fM%.1f %.1fL%.1f %.1f"/>`, cls, cx-r, cy-r, cx+r, cy+r, cx-r, cy+r, cx+r, cy-r)
	default:
		return fmt.Sprintf(`<circle class="pt %s" cx="%.1f" cy="%.1f" r="%.1f"/>`, cls, cx, cy, r)
	}
}

// num prints a value to at most three decimals, without trailing zeros.
func num(v float64) string {
	s := strconv.FormatFloat(v, 'f', 3, 64)
	s = strings.TrimRight(strings.TrimRight(s, "0"), ".")
	if s == "-0" {
		return "0"
	}
	return s
}

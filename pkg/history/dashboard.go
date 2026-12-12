package history

import (
	"fmt"
	"html/template"
	"io"
	"math"
	"sort"
	"strings"
	"time"
)

// Dashboard writes a self-contained HTML page for a fleet: no scripts, no
// external assets, charts as inline SVG. It can be mailed, attached to a ticket
// or served from any static host.
//
// The chart code is a small local copy rather than shared with the time-aware
// run report (htmlreport), because that has not landed on main; fold the two
// together once it has.
func Dashboard(w io.Writer, f Fleet, generated time.Time) error {
	return dashTmpl.Execute(w, dashView{Fleet: f, Generated: generated.UTC().Format(time.RFC3339), Chart: rateChart(f)})
}

type dashView struct {
	Fleet
	Generated string
	Chart     template.HTML
}

var palette = []string{"#2a6fdb", "#d9822b", "#2f9e6e", "#9b59b6", "#c0392b", "#7f8c8d"}

// rateChart draws pass rate by month, one line per model. Months with no
// judged runs leave a gap in the line rather than a zero.
func rateChart(f Fleet) template.HTML {
	if len(f.Monthly) == 0 {
		return ""
	}
	var months []time.Time
	seen := map[time.Time]bool{}
	for _, rs := range f.Monthly {
		for _, r := range rs {
			if !seen[r.Month] {
				seen[r.Month] = true
				months = append(months, r.Month)
			}
		}
	}
	sort.Slice(months, func(i, j int) bool { return months[i].Before(months[j]) })
	const W, H, l, r, t, b = 640.0, 220.0, 44.0, 12.0, 12.0, 28.0
	x := func(i int) float64 {
		if len(months) == 1 {
			return l + (W-l-r)/2
		}
		return l + float64(i)*(W-l-r)/float64(len(months)-1)
	}
	y := func(rate float64) float64 { return t + (1-rate)*(H-t-b) }

	var s strings.Builder
	fmt.Fprintf(&s, `<svg viewBox="0 0 %.0f %.0f" role="img" aria-label="Pass rate by month and model" width="100%%">`, W, H)
	for _, g := range []float64{0, 0.5, 1} {
		fmt.Fprintf(&s, `<line x1="%.0f" x2="%.0f" y1="%.1f" y2="%.1f" stroke="#ccc"/><text x="%.0f" y="%.1f" font-size="11" text-anchor="end" fill="#555">%.0f%%</text>`,
			l, W-r, y(g), y(g), l-6, y(g)+4, g*100)
	}
	for i, m := range months {
		fmt.Fprintf(&s, `<text x="%.1f" y="%.0f" font-size="11" text-anchor="middle" fill="#555">%s</text>`, x(i), H-8, m.Format("2006-01"))
	}
	names := modelNames(f)
	for ci, ms := range names {
		col := palette[ci%len(palette)]
		var path strings.Builder
		pen := false
		for i, m := range months {
			var mr *MonthRate
			for k := range f.Monthly[ms] {
				if f.Monthly[ms][k].Month.Equal(m) {
					mr = &f.Monthly[ms][k]
				}
			}
			if mr == nil {
				pen = false
				continue
			}
			rate := float64(mr.Passed) / float64(mr.Passed+mr.Failed)
			cmd := "L"
			if !pen {
				cmd, pen = "M", true
			}
			fmt.Fprintf(&path, "%s%.1f %.1f ", cmd, x(i), y(rate))
			fmt.Fprintf(&s, `<circle cx="%.1f" cy="%.1f" r="3.5" fill="%s"><title>%s %s: %d passed, %d failed</title></circle>`,
				x(i), y(rate), col, template.HTMLEscapeString(ms), m.Format("2006-01"), mr.Passed, mr.Failed)
		}
		fmt.Fprintf(&s, `<path d="%s" fill="none" stroke="%s" stroke-width="2"/>`, path.String(), col)
	}
	s.WriteString(`</svg><p class="legend">`)
	for ci, ms := range names {
		fmt.Fprintf(&s, `<span><i style="background:%s"></i>%s</span> `, palette[ci%len(palette)], template.HTMLEscapeString(ms))
	}
	s.WriteString(`</p>`)
	// The only text in this markup is model names, each through
	// HTMLEscapeString above; the rest is numbers, fixed colours and formatted
	// months. TestDashboardIsSelfContainedAndEscapes feeds a <script> model.
	return template.HTML(s.String()) //nolint:gosec // G203: built from escaped names and numbers only, see above
}

func modelNames(f Fleet) []string {
	var out []string
	for _, m := range f.Models {
		if len(f.Monthly[m.Model]) > 0 {
			out = append(out, m.Model)
		}
	}
	return out
}

var dashFuncs = template.FuncMap{
	"rate": func(r float64) string {
		if r < 0 {
			return "n/a"
		}
		return fmt.Sprintf("%.1f%%", r*100)
	},
	"dur": func(sec float64) string {
		if sec < 0 {
			return "n/a"
		}
		return (time.Duration(sec) * time.Second).Round(time.Minute).String()
	},
	"day":  func(t time.Time) string { return t.Format("2006-01-02") },
	"join": func(s []string) string { return strings.Join(s, ", ") },
	"num":  func(v float64) string { return fmt.Sprintf("%.4g", v) },
	"z":    func(v float64) string { return fmt.Sprintf("%+.1f", v) },
	"bar": func(r float64) template.HTML {
		if r < 0 || math.IsNaN(r) {
			return ""
		}
		//nolint:gosec // G203: two formatted numbers in fixed markup, no text from any input
		return template.HTML(fmt.Sprintf(`<svg width="120" height="10" role="img" aria-label="%.0f%% pass"><rect width="120" height="10" fill="#e3e3e3"/><rect width="%.0f" height="10" fill="#2f9e6e"/></svg>`, r*100, r*120))
	},
}

var dashTmpl = template.Must(template.New("dash").Funcs(dashFuncs).Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><title>Fleet acceptance</title>
<style>
body{font:14px/1.45 system-ui,sans-serif;max-width:960px;margin:2em auto;padding:0 1em;color:#222}
table{border-collapse:collapse;width:100%;margin:.5em 0 1.5em}th,td{text-align:left;padding:4px 10px;border-bottom:1px solid #ddd}
th{font-weight:600;background:#f5f5f5}td.n{text-align:right;font-variant-numeric:tabular-nums}
.legend span{margin-right:1em}.legend i{display:inline-block;width:10px;height:10px;margin-right:4px}
.note{color:#555}
</style></head><body>
<h1>Fleet acceptance</h1>
<p class="note">{{.Nodes}} nodes, runs {{if not .From.IsZero}}{{day .From}} to {{day .To}}{{else}}none{{end}}. Generated {{.Generated}}.
Pass rate is passed / (passed + failed); errored and unjudged runs measured nothing and are listed beside it.
{{if .BaselineRuns}}{{.BaselineRuns}} baseline run(s) gated nothing and are excluded.{{end}}</p>

<h2>Pass rate by model</h2>
<table><tr><th>Model</th><th>Nodes</th><th>Passed</th><th>Failed</th><th>Errored</th><th>Unjudged</th><th>Pass rate</th><th></th><th>Median time to accept</th></tr>
{{range .Models}}<tr><td>{{.Model}}</td><td class="n">{{.Nodes}}</td><td class="n">{{.Passed}}</td><td class="n">{{.Failed}}</td><td class="n">{{.Errored}}</td><td class="n">{{.Unjudged}}</td><td class="n">{{rate .PassRate}}</td><td>{{bar .PassRate}}</td><td>{{dur .MedianAcceptSeconds}}</td></tr>
{{else}}<tr><td colspan="9">No finished runs in the store.</td></tr>{{end}}</table>
{{if .Chart}}<h2>Pass rate by month</h2>{{.Chart}}{{end}}

<h2>Repeat offenders</h2>
<p class="note">Nodes with at least two failed runs.</p>
<table><tr><th>Node</th><th>Model</th><th>Failed runs</th><th>Last failed</th><th>Violated metrics</th></tr>
{{range .Offenders}}<tr><td>{{.Node}}</td><td>{{.Model}}</td><td class="n">{{.Failures}}</td><td>{{day .LastFailed}}</td><td>{{join .Metrics}}</td></tr>
{{else}}<tr><td colspan="5">None.</td></tr>{{end}}</table>

<h2>Outliers</h2>
<p class="note">Latest reading per node, against its model's median (modified z-score above 3.5; at least 4 nodes). Direction is not judged: a high reading is flagged as readily as a low one.</p>
<table><tr><th>Model</th><th>Metric</th><th>Node</th><th>Value</th><th>Model median</th><th>Score</th></tr>
{{range .Outliers}}<tr><td>{{.Model}}</td><td>{{.Metric}}</td><td>{{.Node}}</td><td class="n">{{num .Value}} {{.Unit}}</td><td class="n">{{num .Median}}</td><td class="n">{{z .Score}}</td></tr>
{{else}}<tr><td colspan="6">None.</td></tr>{{end}}</table>
</body></html>
`))

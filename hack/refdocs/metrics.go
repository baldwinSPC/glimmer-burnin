// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
)

// emitters maps each registered name (fixed or family template) to the runner
// directories that print it, and to "the operator" where nothing does.
func emitters(scans map[string]runnerScan) map[string][]string {
	out := map[string][]string{}
	for dir, s := range scans {
		for n := range s.metrics {
			out[n] = append(out[n], dir)
		}
		for n := range s.families {
			out[n] = append(out[n], dir)
		}
		for _, n := range runners[dir].Composes {
			out[n] = append(out[n], dir)
		}
	}
	for _, v := range out {
		sort.Strings(v)
	}
	return out
}

func unitText(u contract.Unit) string {
	if u == contract.UnitNone {
		return "none"
	}
	return codeSpan(string(u))
}

func useText(m contract.Metric) string {
	switch m.ThresholdUse {
	case contract.ThresholdUseAcceptance:
		return "Acceptance"
	case contract.ThresholdUseEvidence:
		return "Evidence (a threshold on it is refused)"
	}
	return "Unclassified (a threshold on it is refused)"
}

func combinationText(c contract.Combination) string {
	if c == contract.CombineUnclassified {
		return "not merged (a Group threshold fails closed)"
	}
	return string(c)
}

// metricSlug is the slug GitHub makes of a "### `name`" heading.
func metricSlug(name string) string {
	return strings.ToLower(strings.NewReplacer("<", "", ">", "").Replace(name))
}

// metricAnchor is the anchor of a metric's heading in metrics.md. Two names
// that differ only in case (p2pWindowS, p2pWindows) share a slug, and GitHub
// then suffixes the later heading -1, -2, ... in document order, so the table
// below walks the headings in the order renderMetrics writes them.
func metricAnchor(name string) string {
	if a, ok := metricAnchors()[name]; ok {
		return a
	}
	return metricSlug(name)
}

var metricAnchors = sync.OnceValue(func() map[string]string {
	out := map[string]string{}
	used := map[string]int{}
	add := func(n string) {
		slug := metricSlug(n)
		a := slug
		if k := used[slug]; k > 0 {
			a = fmt.Sprintf("%s-%d", slug, k)
		}
		used[slug]++
		out[n] = a
	}
	for _, n := range contract.Registered() {
		add(n)
	}
	for _, f := range contract.Families() {
		add(f.Template.Name)
	}
	return out
})

func renderMetrics(scans map[string]runnerScan) ([]byte, error) {
	by := emitters(scans)
	var b strings.Builder
	b.WriteString(header("Metric reference", "the registry in [`pkg/contract/metrics.go`](../../pkg/contract/metrics.go) "+
		"and [`sweep.go`](../../pkg/contract/sweep.go), and the runner sources that print each name"))
	fixed := contract.Registered()
	fams := contract.Families()
	fmt.Fprintf(&b, "Every metric name this project owns: %d fixed names and %d message-size families. A runner may "+
		"report names that are not here (the registry is an open world, see "+
		"[`runner-contract.md`](../runner-contract.md#3-metric-names)); these are the ones whose meaning is fixed.\n\n", len(fixed), len(fams))
	b.WriteString("How to read an entry:\n\n" +
		"- **Unit** is carried by the name's suffix; `none` is a dimensionless count or a label.\n" +
		"- **Use** says whether a threshold may decide acceptance on it. The authoring-time linter refuses a threshold on " +
		"an Evidence or Unclassified metric, because the number is context, not a property of the hardware.\n" +
		"- **Across windows** is how a segmented soak folds the metric's windows into one value; **across ranks** is how a " +
		"Group folds its ranks' reports.\n" +
		"- **Emitted by** names the runner directories whose source prints the name ([runner reference](runners.md)). " +
		"It is read from string literals in each runner's code, so it lists what a runner can print, not what every run prints.\n\n")

	b.WriteString("## Fixed names\n\n")
	for _, n := range fixed {
		m, _ := contract.Lookup(n)
		writeMetric(&b, n, m, by[n])
	}
	b.WriteString("## Message-size families\n\n" +
		"Each family is one registered name per message size of a sweep: `<size>` is a size token such as `8B`, `64KiB` " +
		"or `256MiB` (`contract.MessageSizeToken`). Every member shares the entry below.\n\n")
	for _, f := range fams {
		writeMetric(&b, f.Template.Name, f.Template, by[f.Template.Name])
	}
	return []byte(strings.TrimRight(b.String(), "\n") + "\n"), nil
}

func writeMetric(b *strings.Builder, name string, m contract.Metric, dirs []string) {
	fmt.Fprintf(b, "### `%s`\n\n", name)
	if m.Description != "" {
		b.WriteString(mdText(m.Description) + "\n\n")
	}
	facts := []string{
		"**Unit** " + unitText(m.Unit),
		"**Use** " + useText(m),
		"**Across windows** " + string(m.Aggregation),
		"**Across ranks** " + combinationText(m.Combination),
	}
	b.WriteString(strings.Join(facts, " · ") + "\n\n")
	var notes []string
	if m.MayBeUnmeasurable {
		notes = append(notes, "`n/a` on every single-device node: gate it `RequiredIfMeasurable`.")
	}
	if m.FaultCounter {
		notes = append(notes, "A fault counter: healthy is zero, and a comparison treats any rise over a zero baseline as a regression.")
	}
	if contract.IsSpreadMetric(name) {
		notes = append(notes, "A cross-device spread, (best − worst) / best × 100.")
	}
	for _, k := range contract.BuiltInKinds {
		if s, ok := contract.AttributionSubject(k); ok && s == name {
			notes = append(notes, fmt.Sprintf("`worstDeviceIndex` and `worstDevicePciBusId` name the device behind this figure on `%s`.", k))
		}
		if repl, ok := contract.ReplacementFor(k, name); ok {
			notes = append(notes, fmt.Sprintf("Retired on `%s`, which reports this measurand as [`%s`](#%s).", k, repl, metricAnchor(repl)))
		}
	}
	for _, n := range notes {
		b.WriteString("- " + n + "\n")
	}
	if len(notes) > 0 {
		b.WriteString("\n")
	}
	switch {
	case len(dirs) > 0:
		var links []string
		for _, d := range dirs {
			links = append(links, fmt.Sprintf("[%s](runners.md#%s)", d, d))
		}
		b.WriteString("Emitted by: " + strings.Join(links, ", ") + "\n\n")
	case operatorDerived[name] != "":
		b.WriteString("Emitted by: the operator, " + operatorDerived[name] + ", not a runner.\n\n")
	case retired[name] != "":
		b.WriteString("Emitted by: no runner in this repository; retired, and printed only by " + retired[name] + ".\n\n")
	default:
		b.WriteString("Emitted by: no runner source in this repository names it.\n\n")
	}
}

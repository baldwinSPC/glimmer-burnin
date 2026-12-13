// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"fmt"
	"sort"
	"strings"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
	"github.com/baldwinSPC/glimmer-burnin/pkg/runnerimages"
)

func renderRunners(dirs []string, scans map[string]runnerScan) ([]byte, error) {
	var b strings.Builder
	b.WriteString(header("Runner reference", "each runner's source under [`runners/`](../../runners/), "+
		"[`pkg/runnerimages`](../../pkg/runnerimages/), [`pkg/runner`](../../pkg/runner/), [`pkg/contract`](../../pkg/contract/) "+
		"and the per-runner verdict table in [`hack/refdocs/runnermeta.go`](../../hack/refdocs/runnermeta.go)"))
	b.WriteString("One section per runner directory. Every runner speaks the same contract — an exit code plus `key=value` " +
		"lines on stdout, [`runner-contract.md`](../runner-contract.md) — so each section says only what this runner adds: " +
		"when it decides a verdict itself, what it reads and what it prints. Exit 0 means the runner measured and is content; " +
		"the profile's thresholds then decide acceptance.\n\n")
	b.WriteString("| Runner | Kind | Vendor | Summary |\n|---|---|---|---|\n")
	for _, d := range dirs {
		k, vendor := splitVariant(d)
		if vendor == "" {
			vendor, _ = runnerimages.VendorOf(k)
		}
		fmt.Fprintf(&b, "| [%s](#%s) | `%s` | %s | %s |\n", d, d, k, vendorText(vendor), cellText(mdText(runners[d].Summary)))
	}
	b.WriteString("\n")
	for _, d := range dirs {
		writeRunner(&b, d, scans[d])
	}
	return []byte(strings.TrimRight(b.String(), "\n") + "\n"), nil
}

func vendorText(v string) string {
	switch v {
	case "":
		return "—"
	case runnerimages.VendorAny:
		return "any"
	}
	return v
}

func writeRunner(b *strings.Builder, dir string, s runnerScan) {
	meta := runners[dir]
	kind, variant := splitVariant(dir)
	fmt.Fprintf(b, "## %s\n\n", dir)
	b.WriteString(mdText(strings.TrimSuffix(meta.Summary, ".")) + ". [README](../../runners/" + dir + "/README.md)\n\n")

	b.WriteString("| | |\n|---|---|\n")
	kindCell := codeSpan(string(kind))
	if variant != "" {
		kindCell += fmt.Sprintf(" — the `%s` image of this kind, selected with `spec.runner.imagesByVendor`", variant)
	}
	fmt.Fprintf(b, "| Kind | %s |\n", kindCell)
	fmt.Fprintf(b, "| Image | %s |\n", imageText(dir, kind, variant))
	fmt.Fprintf(b, "| Duration | %s |\n", durationText(kind))
	fmt.Fprintf(b, "| Confinement | %s |\n", postureText(kind))
	if markers := runner.SkipMarkers[kind]; markers != nil {
		cell := "none: every exit 2 is an Error"
		if len(markers) > 0 {
			var ms []string
			for _, m := range markers {
				ms = append(ms, codeSpan(m))
			}
			cell = strings.Join(ms, ", ") + " (any of the kind's markers)"
		}
		fmt.Fprintf(b, "| Skip markers | %s |\n", cell)
	}
	if subj, ok := contract.AttributionSubject(kind); ok {
		fmt.Fprintf(b, "| Worst device | `worstDeviceIndex` names the device behind [`%s`](metrics.md#%s) |\n", subj, metricAnchor(subj))
	}
	b.WriteString("\n")

	b.WriteString("### Verdicts it decides itself\n\n")
	writeConditions(b, "Fail (exit 1)", meta.Fails, "never: a completed measurement exits 0 and the profile's thresholds decide")
	writeConditions(b, "Skip (exit 2)", meta.Skips, "never")
	writeConditions(b, "Error (exit 3)", meta.Errors, "never")

	b.WriteString("### Environment\n\n")
	env := sortedKeys(s.env)
	if len(env) == 0 {
		b.WriteString("Its source names no environment variable.\n\n")
	} else {
		b.WriteString("Variables its source names. The operator sets the reserved ones; the rest are tuning a profile may set " +
			"through `spec.runner.env` (the runner's README says what each does).\n\n| Variable | Set by |\n|---|---|\n")
		for _, e := range env {
			fmt.Fprintf(b, "| `%s` | %s |\n", e, envSource(e))
		}
		b.WriteString("\n")
	}

	b.WriteString("### Metrics\n\n")
	names := sortedKeys(s.metrics)
	names = append(names, meta.Composes...)
	names = append(names, sortedKeys(s.families)...)
	sort.Strings(names)
	if len(names) == 0 {
		b.WriteString("Its source prints no registered metric name.\n\n")
	} else {
		var links []string
		for _, n := range names {
			links = append(links, fmt.Sprintf("[`%s`](metrics.md#%s)", n, metricAnchor(n)))
		}
		b.WriteString("Registered names its source can print: " + strings.Join(links, ", ") + ".\n\n")
	}
	if al := runner.Aliases(string(kind)); len(al) > 0 {
		b.WriteString("The kind's parser renames these keys (`pkg/runner`):\n\n| Runner key | Recorded as |\n|---|---|\n")
		keys := make([]string, 0, len(al))
		for k := range al {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			fmt.Fprintf(b, "| `%s` | [`%s`](metrics.md#%s) |\n", k, al[k], metricAnchor(al[k]))
		}
		b.WriteString("\n")
	}
}

func writeConditions(b *strings.Builder, label string, items []string, none string) {
	if len(items) == 0 {
		fmt.Fprintf(b, "**%s:** %s.\n\n", label, none)
		return
	}
	fmt.Fprintf(b, "**%s** when:\n\n", label)
	for _, it := range items {
		b.WriteString("- " + mdText(it) + "\n")
	}
	b.WriteString("\n")
}

func imageText(dir string, kind contract.TestKind, variant string) string {
	repo := "`ghcr.io/<owner>/glimmer-burnin-" + dir + "`"
	if variant != "" {
		return "published as " + repo + "; no default, so a profile names it in `spec.runner.imagesByVendor`"
	}
	if ref, ok := runnerimages.Default(kind); ok {
		return "default " + codeSpan(ref)
	}
	return "published as " + repo + "; no default image yet, so a profile must set `spec.runner.image`"
}

func durationText(k contract.TestKind) string {
	switch {
	case k.BurstOnly():
		return "burst: ignores `BURNIN_DURATION_SECONDS`, which only bounds the pod"
	case k.DrivesSustainedLoad() && k.CanSoak():
		return "holds a load for `BURNIN_DURATION_SECONDS`; may be split into a segmented soak"
	case k.DrivesSustainedLoad():
		return "holds a load for `BURNIN_DURATION_SECONDS`"
	case k.CanSoak():
		return "runs for `BURNIN_DURATION_SECONDS`; may be split into a segmented soak"
	}
	return "runs for `BURNIN_DURATION_SECONDS`"
}

func postureText(k contract.TestKind) string {
	p := runnerimages.PostureFor(k)
	var parts []string
	if p.NonRoot {
		parts = append(parts, fmt.Sprintf("non-root (uid %d)", runnerimages.NonRootUID))
	}
	if p.ReadOnlyRoot {
		parts = append(parts, "read-only root filesystem, writable `"+runnerimages.ScratchPath+"`")
	} else if p.Why != "" {
		parts = append(parts, "writable root filesystem: "+p.Why)
	}
	if p.SharedMemory {
		parts = append(parts, fmt.Sprintf("`%s` of %d GiB unless `spec.runner.sharedMemorySize` says otherwise",
			runnerimages.SharedMemoryPath, runnerimages.DefaultSharedMemorySize>>30))
	}
	if len(parts) == 0 {
		return "not declared"
	}
	return strings.Join(parts, "; ")
}

func envSource(name string) string {
	if _, ok := contract.ReservedEnv[name]; ok {
		return "the operator (reserved)"
	}
	switch {
	case strings.HasPrefix(name, "BURNIN_VARIANT_"):
		return "the operator, from the test's variant axes"
	case name == contract.EnvAcceleratorModes:
		return "the operator, from the profile's accelerator-mode policy"
	}
	return "`spec.runner.env`"
}

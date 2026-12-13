// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package nodetelemetry

import (
	"context"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"

	"github.com/baldwinSPC/glimmer-burnin/pkg/kernsig"
)

// Host machine checks from the kernel log (#951), classified by
// pkg/kernsig.MachineChecks: corrected (Warn rows) and uncorrected (Fatal rows).
// The counts are running totals from the moment the collector first read
// /dev/kmsg, positioned at its tail, so only the increase inside a window
// means anything, as for EDAC's ce_count.
//
// Unreadable, never zero, when any of these fails: /dev/kmsg cannot be opened
// (the sampler's pod needs it mounted, uid 0 and CAP_SYSLOG); the kernel has
// no machine-check reporting path to log through (x86
// /sys/devices/system/machinecheck, arm64 the ACPI HEST table that GHES reads),
// so a quiet log proves nothing; or records were dropped, after which every
// later count is a floor and stays unreadable.
func init() {
	RegisterField(Field{Name: "mce.correctedErrors", Source: "mce", Kind: Counter,
		Fold: FoldIncrease, Metric: "nodeMceCorrectedErrors",
		Help: "kernel log lines reporting a corrected hardware error (x86 machine-check bank records and events logged, GHES corrected, EDAC CE), classified by pkg/kernsig"})
	RegisterField(Field{Name: "mce.uncorrectedErrors", Source: "mce", Kind: Counter,
		Fold: FoldIncrease, Metric: "nodeMceUncorrectedErrors",
		Help: "kernel log lines reporting an uncorrected hardware error (x86 machine-check exceptions and UC bank records, GHES recoverable or fatal, EDAC UE, memory_failure), classified by pkg/kernsig"})
	RegisterCollector(&mceCollector{arch: runtime.GOARCH, open: openKmsg})
}

// kmsgReader drains whatever records have arrived since the last call.
type kmsgReader interface {
	// Drain calls visit with each record's message text. dropped reports that
	// the kernel overwrote records before they were read.
	Drain(visit func(string)) (dropped bool, err error)
	Close() error
}

type mceCollector struct {
	arch string
	open func(path string) (kmsgReader, error)

	mu                     sync.Mutex
	r                      kmsgReader
	corrected, uncorrected float64
	broken                 string // a reason that holds for the rest of the process
}

func (*mceCollector) Name() string { return "mce" }

func (c *mceCollector) Collect(_ context.Context, env Env, s *Sample) {
	c.mu.Lock()
	defer c.mu.Unlock()
	unread := func(r string) {
		s.Unread("mce.correctedErrors", "", r)
		s.Unread("mce.uncorrectedErrors", "", r)
	}
	if c.broken != "" {
		unread(c.broken)
		return
	}
	if r := mceReportingPath(env.Sysfs(), c.arch); r != "" {
		// This kernel does not report machine checks: absent by design.
		s.Absent("mce.correctedErrors", "", r)
		s.Absent("mce.uncorrectedErrors", "", r)
		return
	}
	if c.r == nil {
		r, err := c.open(filepath.Join(env.Dev(), "kmsg"))
		if err != nil {
			unread(why(filepath.Join(env.Dev(), "kmsg"), err))
			return
		}
		c.r = r
	}
	dropped, err := c.r.Drain(func(line string) {
		switch sev, ok := classifyMachineCheck(line); {
		case !ok:
		case sev == kernsig.Fatal:
			c.uncorrected++
		default:
			c.corrected++
		}
	})
	if dropped || err != nil {
		c.broken = "kernel log records were dropped or the read failed; every later count would be a floor"
		if err != nil {
			c.broken += ": " + err.Error()
		}
		_ = c.r.Close()
		unread(c.broken)
		return
	}
	s.Set("mce.correctedErrors", "", c.corrected)
	s.Set("mce.uncorrectedErrors", "", c.uncorrected)
}

// mceReportingPath returns "" when this kernel reports machine checks, else
// the reason a quiet log would prove nothing.
func mceReportingPath(sys, arch string) string {
	var p string
	switch arch {
	case "amd64", "386":
		p = filepath.Join(sys, "devices", "system", "machinecheck")
	case "arm64":
		p = filepath.Join(sys, "firmware", "acpi", "tables", "HEST")
	default:
		return "no machine-check reporting path known for " + arch
	}
	if _, err := statPath(p); err != nil {
		return why(p, err) + " (this kernel reports no machine checks, so a quiet log proves nothing)"
	}
	return ""
}

var (
	mceOnce sync.Once
	mceRes  []*regexp.Regexp
)

// classifyMachineCheck walks pkg/kernsig.MachineChecks, first match winning.
func classifyMachineCheck(line string) (kernsig.Severity, bool) {
	mceOnce.Do(func() {
		for _, r := range kernsig.MachineChecks {
			mceRes = append(mceRes, regexp.MustCompile(r.Pattern))
		}
	})
	for i, r := range kernsig.MachineChecks {
		if r.Requires != "" && !strings.Contains(line, r.Requires) {
			continue
		}
		if mceRes[i].MatchString(line) {
			return r.Severity, true
		}
	}
	return 0, false
}

// kmsgMessage is the text of one /dev/kmsg record,
// "<prio>,<seq>,<usec>,<flags>[,...];<message>". A line with no ';' is
// returned whole, so a fixture of plain lines still classifies.
func kmsgMessage(rec string) string {
	if i := strings.IndexByte(rec, ';'); i >= 0 {
		return rec[i+1:]
	}
	return rec
}

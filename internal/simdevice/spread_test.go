//go:build unix

package simdevice

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
	"github.com/baldwinSPC/glimmer-burnin/pkg/verdict"
)

var (
	spreadBlock = regexp.MustCompile(`SpreadSpec> spreads = \{([^;]*)\};`)
	spreadEntry = regexp.MustCompile(`\{"([A-Za-z0-9_]+)",\s*"([a-z0-9_]+)",\s*/\*absoluteFigure=\*/(true|false)\}`)
)

// readRunnerSource reads file from the runner's directory, or from
// runners/common where the runner COPYs it from there (#693).
func readRunnerSource(t *testing.T, dir, file string) string {
	t.Helper()
	src, err := os.ReadFile(filepath.Join("..", "..", "runners", dir, file)) //nolint:gosec // a path under runners/
	if os.IsNotExist(err) {
		src, err = os.ReadFile(filepath.Join("..", "..", "runners", "common", file)) //nolint:gosec // a path under runners/
	}
	if err != nil {
		t.Fatal(err)
	}
	return string(src)
}

func (r *Runner) spreadSource() string {
	if r.SpreadSource != "" {
		return r.SpreadSource
	}
	return r.Source
}

// Spreads is the runner's devices::SpreadSpec table, entry for entry and in
// order, plus the spreads it prints itself; a spread the table names but the
// runner can never print is declared, with why, and the test checks the why.
func TestSpreadTablesMatchTheRunnersSource(t *testing.T) {
	named := map[string]bool{}
	for _, k := range DeviceKinds {
		for _, r := range k.Runners() {
			file := r.spreadSource()
			if file == "" {
				if len(r.Spreads) > 0 {
					t.Errorf("%s: simulates spreads but names no source", r.Dir)
				}
				continue
			}
			named[file] = true
			body := readRunnerSource(t, r.Dir, file)
			var want, got []string
			for _, b := range spreadBlock.FindAllStringSubmatch(body, -1) {
				for _, m := range spreadEntry.FindAllStringSubmatch(b[1], -1) {
					want = append(want, m[1]+"/"+m[2]+"/"+m[3])
				}
			}
			for _, s := range r.Spreads {
				if s.Literal {
					if !strings.Contains(body, `"`+s.Key+`=`) {
						t.Errorf("%s: %s does not print %s", r.Dir, file, s.Key)
					}
					continue
				}
				got = append(got, s.Key+"/"+s.Of+"/"+strconv.FormatBool(s.Absolute))
				if s.Unreported != "" && strings.Contains(body, `values["`+s.Of+`"]`) {
					t.Errorf("%s: %s is declared unreported (%s), but %s now records %s per device; drop Unreported",
						r.Dir, s.Key, s.Unreported, file, s.Of)
				}
			}
			if strings.Join(want, ",") != strings.Join(got, ",") {
				t.Errorf("%s: simulated spreads %v, %s's SpreadSpec table %v", r.Dir, got, file, want)
			}
		}
	}
	// Every runner source with a SpreadSpec table is simulated.
	for _, glob := range []string{"*/*.cu", "*/*.cc", "*/*.h", "*/*.cuh"} {
		paths, err := filepath.Glob(filepath.Join("..", "..", "runners", glob))
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range paths {
			b, err := os.ReadFile(p) //nolint:gosec // a path under runners/
			if err != nil {
				t.Fatal(err)
			}
			if spreadBlock.Match(b) && !named[filepath.Base(p)] {
				t.Errorf("%s prints peer spreads and no simulated runner names it", p)
			}
		}
	}
}

// A straggler's figure is the one the runner's fold prints only because every
// figure a spread is taken of is folded to its worst device, the minimum.
func TestSpreadBaseFiguresFoldToTheirMinimum(t *testing.T) {
	for _, k := range DeviceKinds {
		for _, r := range k.Runners() {
			for _, s := range r.Spreads {
				if s.Of == "" || s.Unreported != "" {
					continue
				}
				name := CanonicalName(string(k.Kind), s.Of)
				m, ok := contract.Lookup(name)
				if !ok || m.Aggregation != contract.AggMin {
					t.Errorf("%s: %s (%s) aggregates %q, want Min", r.Dir, s.Of, name, m.Aggregation)
				}
			}
		}
	}
}

// On one device a spread is n/a (or, from p2p_soak.h, not printed); across
// identical healthy devices it is 0.00; a straggler's is over the baseline-free
// ceiling, so a generated profile's spread gate fails the node. A runner that
// judges its own clock floor fails a straggler itself, since its worst device
// is the straggler.
func TestSimulatedSpreads(t *testing.T) {
	ceiling, err := strconv.ParseFloat(verdict.PeerSpreadCeilingPct, 64)
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range DeviceKinds {
		kind := string(k.Kind)
		for _, p := range Parts {
			r := k.RunnerFor(p)
			if r == nil || len(r.Spreads) == 0 {
				continue
			}
			if _, _, runs := r.gate(p); !runs {
				continue
			}
			for _, straggle := range []bool{false, true} {
				var faults []Fault
				if straggle {
					faults = []Fault{Straggler}
				}
				n := build(t, p, faults...)
				stdout, code, err := n.Stdout(kind)
				if err != nil {
					t.Fatal(err)
				}
				if k.PeersOnly && p.GPUs < 2 {
					if code != 2 {
						t.Errorf("%s on %s: exit %d, want the engine's Skip on one device", r.Dir, p.Name, code)
					}
					continue
				}
				res := runner.Parse(kind, stdout, code)
				clockStraggles := false
				for _, s := range r.Spreads {
					name := CanonicalName(kind, s.Key)
					v, printed := res.Metrics[name]
					na := res.Unmeasurable[name]
					switch {
					case s.Unreported != "":
						if printed || na {
							t.Errorf("%s on %s: %s printed although the runner never reports it", r.Dir, p.Name, name)
						}
					case p.GPUs < 2:
						if !na {
							t.Errorf("%s on %s: %s = %q, want n/a on one device", r.Dir, p.Name, name, v)
						}
					case !straggle || s.Of == "":
						if v != "0.00" {
							t.Errorf("%s on %s: %s = %q, want 0.00 across identical devices", r.Dir, p.Name, name, v)
						}
					default:
						f, err := strconv.ParseFloat(v, 64)
						if err != nil || f <= ceiling {
							t.Errorf("%s on %s [straggler]: %s = %q, want over the %v%% ceiling", r.Dir, p.Name, name, v, ceiling)
						}
						if got, want := res.Metrics[CanonicalName(kind, s.Of)], n.stragglerValue(kind, s.Of); slices.Contains(r.Fold, s.Of) && got != want {
							t.Errorf("%s on %s [straggler]: folded %s = %q, want the straggler's %q", r.Dir, p.Name, s.Of, got, want)
						}
						if s.Of == "sustained_clock_pct" {
							clockStraggles = true
						}
					}
				}
				wantCode := 0
				if r.FailsOnThrottle && clockStraggles {
					wantCode = 1
				}
				if code != wantCode {
					t.Errorf("%s on %s straggler=%v: exit %d, want %d:\n%s", r.Dir, p.Name, straggle, code, wantCode, stdout)
				}
				// The baseline-free gates a generated profile carries.
				gates := verdict.BaselineFreeGates(k.Kind)
				if len(gates) == 0 || code != 0 {
					continue
				}
				o := verdict.Evaluate(res.Metrics, res.Unmeasurable, gates)
				wantPass := !(straggle && p.GPUs >= 2)
				if k.Kind == contract.KindClockProbe {
					// fmaThroughputSpreadPct is never printed (clockprobe.cu's
					// Unreported; clockprobe-rocm has no such spread), so its
					// RequiredIfMeasurable gate holds both images back on every
					// node: fail-closed, not a pass.
					wantPass = false
				}
				if o.Passed != wantPass {
					t.Errorf("%s on %s straggler=%v: baseline-free gates passed=%v, want %v: %s",
						r.Dir, p.Name, straggle, o.Passed, wantPass, o.Message)
				}
			}
		}
	}
}

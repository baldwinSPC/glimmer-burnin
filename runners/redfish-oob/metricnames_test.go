package main

import (
	"strings"
	"testing"
	"time"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
)

// Every key this runner prints, run through the real parser, must be a legal
// canonical name AND a registered one: the kind is built in, so an
// unregistered name would be a gate nothing could satisfy. The imports are
// test-only; the image build deletes *_test.go.
func TestEmittedMetricNamesAreRegistered(t *testing.T) {
	for _, mockup := range []string{"public-liquid-cooled-server", "public-cooling-unit", "public-power-shelf"} {
		t.Run(mockup, func(t *testing.T) {
			m := newMockBMC(t, mockup)
			r := runCfg(t, m.cfg(60*time.Second, 30*time.Second))
			res := runner.Parse(string(contract.KindRedfishOOB), r.out, r.code)
			if res.Verdict != runner.VerdictPass {
				t.Fatalf("verdict %v for exit %d\n%s", res.Verdict, r.code, r.out)
			}
			if len(res.InvalidNames) != 0 {
				t.Errorf("keys fail the metric grammar: %v", res.InvalidNames)
			}
			names := map[string]bool{}
			for n := range res.Metrics {
				names[n] = true
			}
			for n := range res.Unmeasurable {
				names[n] = true
			}
			if len(names) != len(r.metrics) {
				t.Errorf("%d printed keys parsed into %d names — two keys collide", len(r.metrics), len(names))
			}
			for n := range names {
				if _, ok := contract.Lookup(n); !ok {
					t.Errorf("%q is emitted but not registered in pkg/contract", n)
				}
			}
			if !strings.HasPrefix(res.Message, "REDFISH_OOB_OK") {
				t.Errorf("message = %q, want the OK line", res.Message)
			}
		})
	}
}

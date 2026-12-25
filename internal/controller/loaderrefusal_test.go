package controller

import (
	"strings"
	"testing"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

const loaderLine = "/usr/local/tool/bin/tool: /lib/x86_64-linux-gnu/libc.so.6: version `GLIBC_2.42' not found " +
	"(required by /usr/local/tool/bin/tool)"

// TestRun_ALoaderRefusalIsAnErrorNotAFail is #1284 on the operator's path: a
// program the dynamic loader refuses exits 1 before it runs, and the pod log
// holds the loader's line and nothing else. Exit 1 is a hardware verdict the
// operator never retries; this one is about the image, so it is an Error.
func TestRun_ALoaderRefusalIsAnErrorNotAFail(t *testing.T) {
	cases := []struct {
		name string
		exit int
		log  string
		want burninv1alpha1.RunPhase
		has  string
	}{
		{name: "loader line, exit 1, no marker", exit: 1, log: loaderLine + "\n",
			want: burninv1alpha1.RunError, has: loaderLine},
		{name: "the same words in a FAIL message", exit: 1, log: "TOOL_FAIL: " + loaderLine + "\n",
			want: burninv1alpha1.RunFailed},
		{name: "a library missing altogether, exit 127", exit: 127,
			log: "/usr/local/tool/bin/tool: error while loading shared libraries: libfoo.so.1: " +
				"cannot open shared object file: No such file or directory\n",
			want: burninv1alpha1.RunError, has: "libfoo.so.1"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := newHarness(t,
				gb10Node("spark-a"),
				smokeTest("fp4", burninv1alpha1.Threshold{Metric: "nonfiniteCount", Comparison: burninv1alpha1.EQ, Value: "0"}),
				profile("acceptance", nil, false, testRef("fp4")),
				newRun("run1", "acceptance", "spark-a"),
			)
			h.reconcile("run1")
			h.reconcile("run1")
			h.finishPod(h.pods("run1")["spark-a"], c.exit, c.log, "Error")
			h.reconcileUntilSettled("run1")

			res := h.run("run1").Status.Results[0]
			if res.Phase != c.want {
				t.Fatalf("phase = %q, want %q: %s", res.Phase, c.want, res.Message)
			}
			if c.has != "" && !strings.Contains(res.Message, c.has) {
				t.Errorf("message = %q, want it to carry %q", res.Message, c.has)
			}
		})
	}
}

package runner

import (
	"os"
	"strings"
	"testing"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
)

// FuzzSkipMarkers holds the skip-marker scan to what the verdict rests on,
// whatever a runner prints: DeclaresSkip agrees with the markers the closed-set
// check reads; every marker found is an upper-case _SKIP token at the start of
// one of the runner's own lines; a marker inside a fenced artifact declares
// nothing; and Parse never reports Skip for a built-in kind unless one of that
// kind's registered markers was declared.
//
// Run it with: go test ./pkg/runner -run '^$' -fuzz '^FuzzSkipMarkers$' -fuzztime 60s
func FuzzSkipMarkers(f *testing.F) {
	f.Add("nccl", "NCCL_SKIP: no peer\n")
	f.Add("nccl", "NCCL_PAIR_SKIP\r\nbusBandwidthGBs=1\n")
	f.Add("gpu-burn", "FP4_GEMM_SKIP: wrong kind's marker\n")
	f.Add("host-health", "HOST_HEALTH_SKIP\n")
	f.Add("custom", "ANYTHING_SKIP\n")
	f.Add("dcgm-diag", "  DCGM_DIAG_SKIP indented\nDCGM_DIAG_SKIPPED\n")
	f.Add("dcgm-diag", "-----BEGIN BURNIN ARTIFACT log.txt text/plain-----\nDCGM_DIAG_SKIP\n-----END BURNIN ARTIFACT-----\n")
	f.Add("dcgm-diag", "-----BEGIN BURNIN ARTIFACT log.txt text/plain-----\nDCGM_DIAG_SKIP\n")
	f.Add("thermal-soak", "panic: runtime error\n\ngoroutine 1 [running]:\nmain.main()\n\t/src/main.go:132 +0x1d\n")
	if b, err := os.ReadFile("testdata/thermal-soak-gb10-telemetry.txt"); err == nil {
		f.Add("thermal-soak", string(b))
	}

	f.Fuzz(func(t *testing.T, kind, stdout string) {
		_, lines := extractArtifacts(stdout)
		markers := declaredSkipMarkers(lines)
		if got := DeclaresSkip(stdout); got != (len(markers) > 0) {
			t.Fatalf("DeclaresSkip=%v but the closed-set scan found %q", got, markers)
		}
		for _, m := range markers {
			if !strings.HasSuffix(m, "_SKIP") || m[0] < 'A' || m[0] > 'Z' {
				t.Fatalf("marker %q is not an upper-case _SKIP token", m)
			}
			found := false
			for _, l := range lines {
				if strings.HasPrefix(l, m) {
					found = true
					break
				}
			}
			if !found {
				t.Fatalf("marker %q starts none of the runner's own lines", m)
			}
		}

		// The same text fenced as an artifact payload is evidence, not a
		// statement: it must declare nothing. The payload is the fuzzed text
		// with every line that could close or open a fence dropped.
		var payload []string
		for _, l := range strings.Split(stdout, "\n") {
			if !strings.HasPrefix(strings.TrimSpace(l), "-----") {
				payload = append(payload, l)
			}
		}
		fenced := "-----BEGIN BURNIN ARTIFACT fuzz.txt text/plain-----\n" +
			strings.Join(payload, "\n") + "\n-----END BURNIN ARTIFACT-----\n"
		if DeclaresSkip(fenced) {
			t.Fatalf("a marker inside an artifact fence declared a skip:\n%s", fenced)
		}

		res := Parse(kind, stdout, 2)
		if res.Verdict != VerdictSkip {
			return
		}
		if len(markers) == 0 {
			t.Fatalf("Parse returned Skip with no declared marker")
		}
		if set, builtIn := SkipMarkers[contract.TestKind(kind)]; builtIn {
			ok := false
			for _, m := range markers {
				for _, s := range set {
					ok = ok || m == s
				}
			}
			if !ok {
				t.Fatalf("Parse returned Skip for built-in kind %q on markers %q outside its set %q", kind, markers, set)
			}
		}
	})
}

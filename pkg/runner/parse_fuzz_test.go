package runner

import "testing"

// FuzzParse holds Parse to the properties a runner's stdout must never be able
// to break, whatever it prints: Parse does not panic, the verdict is a function
// of the exit code alone (stdout can never promote a failure), and the result's
// maps are always usable.
//
// Run it with: go test ./pkg/runner -run '^$' -fuzz '^FuzzParse$' -fuzztime 60s
func FuzzParse(f *testing.F) {
	f.Add("nccl", "busBandwidthGBs=123.4\nminBusBandwidthGBs=100\n", 0)
	f.Add("custom", "a=1\nb = 2\n#skip\n", 2)
	f.Add("gpu-stress", "miscompares=0\nBURNIN SKIP: no device\n", 2)
	f.Add("", "\x00\xff=\n=\n==\n", 1)
	f.Add("nccl", "key=NaN\nkey=+Inf\nkey=-0\nkey=1e999\n", 0)
	f.Add("memory-retention", "bitFlips=3\r\nbitFlips=4\r\n", 1)
	f.Add("custom", "-----BEGIN BURNIN ARTIFACT a.json application/json-----\n{}\n-----END BURNIN ARTIFACT-----\n", 0)

	f.Fuzz(func(t *testing.T, kind, stdout string, exitCode int) {
		res := Parse(kind, stdout, exitCode)
		if res.Verdict != VerdictFor(exitCode) && !(exitCode == 2 && res.Verdict == VerdictError) {
			// Exit 2 without a declared skip is reclassified as an Error; every
			// other exit code must map exactly as VerdictFor says.
			t.Fatalf("stdout changed the verdict: exit %d -> %q (VerdictFor says %q)",
				exitCode, res.Verdict, VerdictFor(exitCode))
		}
		if res.Metrics == nil || res.Unmeasurable == nil {
			t.Fatalf("Parse returned a nil map: metrics=%v unmeasurable=%v", res.Metrics == nil, res.Unmeasurable == nil)
		}
	})
}

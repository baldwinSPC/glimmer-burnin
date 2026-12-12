package compare

import (
	"math"
	"os"
	"strings"
	"testing"
)

// FuzzTelemetrySeries holds the telemetry.jsonl reader to the rule its doc
// states: a series with silently missing or non-finite points would bias the
// drift slope it is read for, so whatever a soak runner's artifact or log holds,
// the reader either returns an error or returns only non-empty series of finite
// window means, keyed under the name it was given. It never panics.
//
// Run it with: go test ./pkg/compare -run '^$' -fuzz '^FuzzTelemetrySeries$' -fuzztime 60s
func FuzzTelemetrySeries(f *testing.F) {
	f.Add(`{"schema":"telemetry/v1"}
{"device":0,"t":0.5,"warmup":true,"smMHz":2000}
{"device":0,"t":1.0,"smMHz":2400}
{"device":0,"t":1.5,"smMHz":2390}
{"device":1,"t":1.0,"bandwidthGbps":195.5}
`)
	f.Add("log prose\n" + telemetryBegin + " application/x-ndjson-----\n" +
		`{"device":0,"t":1,"smMHz":1e308}` + "\n" + artifactEnd + "\ntrailing\n")
	f.Add(telemetryBegin + " application/x-ndjson-----\n{\"device\":0,\"t\":1,\"smMHz\":1}\n")
	f.Add(`{"device":0,"t":1,"smMHz":NaN}`)
	f.Add(`{"device":0,"t":1}`)
	f.Add(`{"device":-1,"t":-1,"smMHz":-5}` + "\n" + `{"device":0,"t":1,"smMHz":1}{"extra":true}`)
	f.Add("[]\n\"string\"\nnull\n")
	// Every point finite, but more points than DriftWindows near MaxFloat64:
	// a window's mean overflowed to +Inf and reached Drift as a value.
	f.Add(strings.Repeat(`{"device":0,"t":1,"smMHz":1.7e308}`+"\n", 2*DriftWindows))
	for _, p := range []string{
		"../runner/testdata/thermal-soak-gb10-telemetry.txt",
		"../runner/testdata/clockprobe-gb10-telemetry.txt",
	} {
		if b, err := os.ReadFile(p); err == nil {
			f.Add(string(b))
		}
	}

	f.Fuzz(func(t *testing.T, in string) {
		series, err := TelemetrySeries("fuzz", strings.NewReader(in))
		if err != nil {
			return
		}
		if len(series) == 0 {
			t.Fatalf("no error and no series")
		}
		for _, s := range series {
			if !strings.HasPrefix(s.Key, "fuzz/") {
				t.Fatalf("series key %q is not under the given name", s.Key)
			}
			if len(s.Values) == 0 {
				t.Fatalf("series %q has no values", s.Key)
			}
			for i, v := range s.Values {
				if math.IsNaN(v) || math.IsInf(v, 0) {
					t.Fatalf("series %q window %d is %v", s.Key, i, v)
				}
			}
		}
	})
}

package report

import "testing"

// FuzzDecodeEnvelopes feeds arbitrary bytes to the envelope decoder and, when
// they decode, on to Assemble. A results directory is untrusted input to the
// CLI; the only acceptable outcomes are an Input or an error, never a panic and
// never a nil envelope handed on.
//
// Run it with: go test ./pkg/report -run '^$' -fuzz '^FuzzDecodeEnvelopes$' -fuzztime 60s
func FuzzDecodeEnvelopes(f *testing.F) {
	f.Add([]byte(`{"version":"burnin.glimmer.ai/v1alpha1","deliveryId":"d","reason":"RunPhaseChanged","run":{"uid":"u"},"sentAt":"2026-01-01T00:00:00Z"}`))
	f.Add([]byte(`[{}]`))
	f.Add([]byte(`[null]`))
	f.Add([]byte(`  [ {"unknown": 1} ]`))
	f.Add([]byte(`{"results":[{"metrics":{"a b":"1"}}],"progress":{"plannedExecutions":0}}`))
	f.Add([]byte(``))
	f.Add([]byte("\x00\xff{"))

	f.Fuzz(func(t *testing.T, data []byte) {
		envelopes, err := decodeEnvelopes(data)
		if err != nil {
			return
		}
		for i, e := range envelopes {
			if e == nil {
				t.Fatalf("decodeEnvelopes returned a nil envelope at %d", i)
			}
			_ = e.Validate()
		}
		_, _ = Assemble(envelopes)
	})
}

package sanitize

import (
	"encoding/json"
	"strings"
	"testing"
)

// The first bare-metal run on a 4-GPU node could not be sanitised at all:
// per-device.json's "values" keys and the journal's "Metrics" keys were masked
// as secrets until two collided, raw stdout lost its metric names silently,
// and the residual scan refused the sanitiser's own "root=UUID=<pseudonym>".
// These tests hold both directions: names stay, secrets still go.

const token = "Zx9Qm2Lk8Pw3Rt7Yv1Bn6Hc4Jd0Fs5Ge"

func TestRegisteredMetricNamesAreNeverRedacted(t *testing.T) {
	s := mustNew(t, Options{})
	stdout := "mem_app_clock_default_pct=100\n" +
		"memAppClockDefaultPct=100\n" +
		"hostToDeviceBandwidthGBs=43.14\n" +
		"peer_read_bandwidth_gbs=53.40\n" +
		"deviceToDeviceBandwidthGBs=730.75\n" +
		"CLOCKPROBE_PASS\n"
	out, err := s.Text(stdout)
	if err != nil {
		t.Fatal(err)
	}
	if out != stdout {
		t.Errorf("raw stdout changed:\n%s", out)
	}
	if r := s.Redactions(); len(r) != 0 {
		t.Errorf("redactions over metric names: %+v", r)
	}

	perDevice := `[{"index":0,"values":{"mem_app_clock_default_pct":100,"sm_app_clock_default_pct":100,"sustained_clock_pct":96.02}},` +
		`{"index":1,"values":{"mem_app_clock_default_pct":100,"sm_app_clock_default_pct":100,"sustained_clock_pct":93.75}}]`
	got, err := s.JSON([]byte(perDevice))
	if err != nil {
		t.Fatalf("per-device.json: %v", err)
	}
	if strings.Contains(string(got), maskSecret) || !strings.Contains(string(got), `"mem_app_clock_default_pct": 100`) {
		t.Errorf("per-device values keys were rewritten:\n%s", got)
	}

	journal := `{"settled":[{"Metrics":{"deviceToDeviceBandwidthMaxGBs":"730.75","hostToDeviceBandwidthMaxGBs":"43.14",` +
		`"someVendorsUnregisteredLongMetricName":"1"}}]}`
	got, err = s.JSON([]byte(journal))
	if err != nil {
		t.Fatalf("journal Metrics: %v", err)
	}
	if strings.Contains(string(got), maskSecret) {
		t.Errorf("journal Metrics keys were masked:\n%s", got)
	}
	if res, _ := s.ResidualJSON(got); len(res) != 0 {
		t.Errorf("residual: %v", res)
	}
}

func TestSecretsAreStillMaskedNextToMetricNames(t *testing.T) {
	for _, in := range []string{
		"sustainedClockPct=" + token,        // a token after a claimed name
		token,                               // a bare token line
		"x " + token + "-sustainedClockPct", // a name glued to a token
		token[:12] + "-sustainedClockPct-" + token[12:],
		"<" + token + ">",              // tag-shaped, never closed
		"QWxhZGRpbjpvcGVuIHNlc2FtZQ==", // base64, padded
	} {
		s := mustNew(t, Options{})
		out, err := s.Text(in)
		if err != nil {
			t.Fatal(err)
		}
		for _, part := range []string{token[:12], token[12:], "QWxhZGRpbjpvcGVu"} {
			if strings.Contains(out, part) {
				t.Errorf("%q: secret survived as %q", in, out)
			}
		}
		if len(s.Redactions()) == 0 {
			t.Errorf("%q: masked without a redaction record", in)
		}
	}
}

func TestKeyTriggeredRulesApplyToKeyValueLines(t *testing.T) {
	s := mustNew(t, Options{})
	out, err := s.Text("nvmeSerialDigests=2accc315dc920987\napi_token=abc123\nnvmeCount=1\n")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "2accc315dc920987") || !strings.Contains(out, "nvmeSerialDigests=serial-") {
		t.Errorf("a serial digest under a claimed metric name leaked:\n%s", out)
	}
	if strings.Contains(out, "abc123") || !strings.Contains(out, "api_token="+maskSecret) {
		t.Errorf("a token= value leaked:\n%s", out)
	}
	if !strings.Contains(out, "nvmeCount=1") {
		t.Errorf("a count was touched:\n%s", out)
	}
	if res := s.Residual(out); len(res) != 0 {
		t.Errorf("residual refused the sanitiser's own output: %v", res)
	}
}

func TestPseudonymsRoundTripThroughTheResidualScan(t *testing.T) {
	s := mustNew(t, Options{Hosts: []string{"gpu-node-7"}})
	in := "BOOT_IMAGE=/vmlinuz root=UUID=1bfefdfb-34c9-46c7-854f-399d0a1dea04 ro quiet\n" +
		"node burnin-gpu-node-7-2 mac=5c:bb:f6:12:34:56\n"
	out, err := s.Text(in)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "root=UUID=uuid-") {
		t.Fatalf("UUID not pseudonymised: %q", out)
	}
	if res := s.Residual(out); len(res) != 0 {
		t.Errorf("residual refused the sanitiser's own pseudonyms: %v\n%s", res, out)
	}
	// The round-trip exemption covers the pseudonym and nothing glued to it.
	if res := s.Residual("root=UUID=uuid-0123456789ab=" + token); len(res) == 0 {
		t.Error("a token written after a pseudonym passed the residual scan")
	}
}

func TestPairedMarkupNamesAreKept(t *testing.T) {
	s := mustNew(t, Options{})
	in := "<clocks_event_reasons_counters_sw_power_cap>0 us</clocks_event_reasons_counters_sw_power_cap>\n" +
		"<supported_graphics_clock>885 MHz</supported_graphics_clock>\n"
	out, err := s.Text(in)
	if err != nil {
		t.Fatal(err)
	}
	if out != in {
		t.Errorf("markup names were rewritten:\n%s", out)
	}
	out, _ = s.Text("<a_b>" + token + "</a_b>")
	if strings.Contains(out, token) {
		t.Errorf("a token inside paired markup survived: %q", out)
	}
}

func TestEveryReplacementIsRecordedWithWhereItWas(t *testing.T) {
	s := mustNew(t, Options{})
	s.SetFile("raw/x/attempt-1.stdout")
	if _, err := s.Text("ok\nsecret_ish " + token + "\npeer 10.1.2.3\n"); err != nil {
		t.Fatal(err)
	}
	s.SetFile("envelopes/001.json")
	if _, err := s.JSON([]byte(`{"message":"` + token + `","token":"abc"}`)); err != nil {
		t.Fatal(err)
	}
	reds := s.Redactions()
	total := 0
	for _, n := range s.Counts() {
		total += n
	}
	if len(reds) != total {
		t.Fatalf("%d redactions recorded for %d replacements: %+v", len(reds), total, reds)
	}
	want := map[string]bool{
		"raw/x/attempt-1.stdout||2|secret":       false,
		"raw/x/attempt-1.stdout||3|ipv4_private": false,
		"envelopes/001.json|message|1|secret":    false,
		"envelopes/001.json|token|0|secret":      false,
	}
	for _, r := range reds {
		b, _ := json.Marshal(r)
		if strings.Contains(string(b), token) {
			t.Errorf("a redaction record carries the value: %s", b)
		}
		key := r.File + "|" + r.Field + "|" + itoa(r.Line) + "|" + string(r.Category)
		if _, ok := want[key]; ok {
			want[key] = true
		}
	}
	for k, seen := range want {
		if !seen {
			t.Errorf("no redaction %s in %+v", k, reds)
		}
	}
}

func itoa(i int) string {
	b, _ := json.Marshal(i)
	return string(b)
}

// node-telemetry.jsonl's field names are dotted ("amdras.athubCe"), which row
// 18 read as hostnames: every name in a sanitised record became host-<hex>.
func TestTelemetryFieldNamesAreNeverRedacted(t *testing.T) {
	s := mustNew(t, Options{Hosts: []string{"gpu"}}) // an inventory name inside a field name
	jsonl := `{"schema":"node-telemetry","fields":[{"name":"amdras.athubCe","kind":"counter"},{"name":"gpu.powerW"},{"name":"cpu.packageTempC"}]}` + "\n" +
		`{"seq":1,"v":{"amdras.athubCe[device=0000:c1:00.0]":0,"gpu.powerW[device=0000:c1:00.0]":412.5,"cpu.packageTempC[package=0]":61}}` + "\n"
	out, err := s.Text(jsonl)
	if err != nil {
		t.Fatal(err)
	}
	if out != jsonl {
		t.Errorf("telemetry field names were rewritten:\n%s", out)
	}
	if r := s.Redactions(); len(r) != 0 {
		t.Errorf("redactions over telemetry field names: %+v", r)
	}
	got, err := s.JSON([]byte(`{"v":{"amdras.athubCe[device=0000:c1:00.0]":0},"field":"amdras.umcUe"}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(got), `"amdras.athubCe[device=0000:c1:00.0]"`) || !strings.Contains(string(got), `"amdras.umcUe"`) {
		t.Errorf("telemetry names rewritten in JSON:\n%s", got)
	}
	if res, _ := s.ResidualJSON(got); len(res) != 0 {
		t.Errorf("residual refused telemetry names: %v", res)
	}
	if res := s.Residual(out); len(res) != 0 {
		t.Errorf("residual refused telemetry names: %v", res)
	}

	// Only a registered name, standing alone, is kept: a hostname that
	// contains one, or an unregistered dotted name, is still a hostname.
	for _, in := range []string{"cpu.packageTempC.example.net", "build.example.net", "x-amdras.athubCe", "amdras.notAField"} {
		s := mustNew(t, Options{})
		out, err := s.Text("peer " + in + "\n")
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(out, in) || !strings.Contains(out, "host-") {
			t.Errorf("%q kept: %q", in, out)
		}
	}
}

// gpuUuidDigests is a stable per-card digest that no content rule recognises,
// so it reached shared results verbatim and linked them to physical GPUs.
func TestGPUUUIDDigestsArePseudonymisedPerDevice(t *testing.T) {
	const a, b, c = "2accc315dc920987", "9f1e0b7c33aa4d21", "51d0c0ffee5e1234"
	s := mustNew(t, Options{})
	env, err := s.JSON([]byte(`{"metrics":{"gpuUuidDigests":"` + a + `,` + b + `","gpuCount":"2"}}`))
	if err != nil {
		t.Fatal(err)
	}
	journal, err := s.JSON([]byte(`{"settled":[{"Metrics":{"gpuUuidDigests":"` + b + `,` + c + `"}}],"inventory":{"gpuUuidDigests":["` + a + `"]}}`))
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := s.Text("gpuCount=2\ngpuUuidDigests=" + a + ", " + b + "\n")
	if err != nil {
		t.Fatal(err)
	}
	all := string(env) + string(journal) + stdout
	for _, raw := range []string{a, b, c} {
		if strings.Contains(all, raw) {
			t.Errorf("digest %s survived:\n%s", raw, all)
		}
	}
	pa, pb, pc := s.pseudonym(CatUUID, a), s.pseudonym(CatUUID, b), s.pseudonym(CatUUID, c)
	if pa == pb || pb == pc {
		t.Fatalf("two GPUs share a pseudonym: %s %s %s", pa, pb, pc)
	}
	for _, want := range []string{
		`"gpuUuidDigests": "` + pa + `,` + pb + `"`, // envelope metrics
		`"gpuUuidDigests": "` + pb + `,` + pc + `"`, // journal Metrics
		`"` + pa + `"`, // a list as an array
		"gpuUuidDigests=" + pa + ", " + pb + "\n", // runner output, spacing kept
		`"gpuCount": "2"`, "gpuCount=2\n",
	} {
		if !strings.Contains(all, want) {
			t.Errorf("missing %q: the same GPU must read as the same pseudonym in every file:\n%s", want, all)
		}
	}
	for _, doc := range [][]byte{env, journal} {
		if res, err := s.ResidualJSON(doc); err != nil || len(res) != 0 {
			t.Errorf("residual refused the sanitised digests: %v %v", res, err)
		}
	}
	if res := s.Residual(stdout); len(res) != 0 {
		t.Errorf("residual refused the sanitised digests: %v", res)
	}
	// Fail-closed: a digest the sanitiser did not replace is refused.
	if res, _ := s.ResidualJSON([]byte(`{"metrics":{"gpuUuidDigests":"` + pa + `,` + c + `"}}`)); len(res) != 1 {
		t.Errorf("a raw digest passed the residual scan: %v", res)
	}
	// Another output does not share the pseudonyms.
	other := mustNew(t, Options{Salt: []byte(strings.Repeat("x", 32))})
	if other.pseudonym(CatUUID, a) == pa {
		t.Error("pseudonyms are linkable across salts")
	}
}

package sanitize

import (
	"strings"
	"testing"
)

// The RTX PRO 6000 fixtures showed the secret and hostname rules masking
// words: about 28 values a run as secrets (a test name, raw key=value lines,
// a media type) and about 105 dotted words as hostnames (artifact file names,
// a telemetry schema, a field path in a runner's message). Every "kept" row
// below is text from those runs or from testdata/hardware/rtx-pro-6000 on
// main; every "masked" row is an identifier the rules exist for.

func TestWordsAreNotSecretsOrHostnames(t *testing.T) {
	for _, in := range []string{
		// Test names: the JSON "test" and "name" members, and raw/ dirs.
		`{"test":"predicted-10de-2bb5-memory-bw","attempt":1}`,
		"predicted-10de-2bb5-memory-bw",
		// memory-bw raw stdout: unregistered camelCase keys glued to a number
		// were one entropy run ("<REDACTED-SECRET>.24").
		"hostToDeviceBandwidthMaxGBs=43.24",
		"deviceToHostBandwidthMaxGBs=48.11",
		"deviceToDeviceBandwidthMaxGBs=730.87",
		"nvbandwidth_ref=v0.10.0",
		"transfer_size_bytes=536870912",
		// Artifact fences and index entries.
		"-----BEGIN BURNIN ARTIFACT per-device.json application/json-----",
		"-----BEGIN BURNIN ARTIFACT telemetry.jsonl application/x-ndjson-----",
		`{"file":"per-device.json","mediaType":"application/x-ndjson","name":"telemetry.jsonl"}`,
		"records/00001-started.json",
		"session.json",
		// The node-telemetry schema and the kmsg message every runner prints.
		`{"schema":"glimmer.node-telemetry","version":1}`,
		"/dev/kmsg: not present in this container (mount it with spec.runner.hostPaths)",
		// A profile path from the journal's args.
		"testdata/hardware/rtx-pro-6000/r9-calibrate/rtx-pro-6000-calibrated.yaml",
		// testdata/hardware/rtx-pro-6000 on main.
		"cpuBenchThreads=32",
		"cpuBenchIsa=avx512",
		"p2p_link_count=12",
		"duration_requested_s=1800",
		"gpu_name=NVIDIA RTX PRO 6000 Blackwell Server Edition",
		"index, name, pci.bus_id, pci.device_id, driver_version",
		"kernel=6.8.0-151-generic os=Ubuntu 24.04.5 LTS arch=amd64 accelerator=nvidia:0x2bb5",
	} {
		s := mustNew(t, Options{})
		out, err := s.Text(in)
		if err != nil {
			t.Fatal(err)
		}
		if out != in {
			t.Errorf("rewritten:\n in: %s\nout: %s", in, out)
		}
		if res := s.Residual(out); len(res) != 0 {
			t.Errorf("residual refused %q: %v", in, res)
		}
	}
}

func TestIdentifiersAndTokensAreStillMasked(t *testing.T) {
	for _, c := range []struct {
		in, gone, want string
	}{
		// Hostnames, internal suffixes included, and ones that look like files
		// only to a careless eye.
		{"peer node-b.lab.internal up", "node-b.lab.internal", "host-"},
		{"ssh gpu01.cluster.local", "gpu01.cluster.local", "host-"},
		{"from spark-043a.lan", "spark-043a.lan", "host-"},
		{"via dgx-07.corp", "dgx-07.corp", "host-"},
		{"build.example.net", "build.example.net", "host-"},
		{"site.example.md", "site.example.md", "host-"},
		{"telemetry.json.example.com", "telemetry.json.example.com", "host-"},
		{"spec.corp.example.com", "spec.corp.example.com", "host-"},
		{"amdras.notAField", "amdras.notAField", "host-"},
		// Serials, UUIDs, MACs, IPs, usernames and home paths.
		{"uuid 6f0e6c62-0e6e-4d9a-9a5b-2c1f9a6d1a77", "6f0e6c62-0e6e", "uuid-"},
		{"mac 5c:bb:f6:12:34:56", "5c:bb:f6:12:34:56", "mac-"},
		{"peer 10.252.161.209", "10.252.161.209", "192.0.2."},
		{"gid fe80::5ebb:f6ff:fe12:3456", "fe80::5ebb", "2001:db8::"},
		{"/home/alice/results", "alice", "user-"},
		{"/Users/alice/results", "alice", "user-"},
		{"serial=1652322017403", "1652322017403", "serial-"},
		// Tokens and digests: random mixed case, letters with digits, hex.
		{"ghp_R8fK2mQ9xZ4pL7vN3wT6yB1cH5jD0sG2aE8u", "R8fK2mQ9xZ4pL7vN3wT6yB1cH5jD0sG2aE8u", maskSecret},
		{"key wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY", "wJalrXUtnFEMI", maskSecret},
		{"bearer eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9", "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9", maskSecret},
		{"license ab12-cd34-ef56-gh78-ij90-kl12", "ab12-cd34-ef56", maskSecret},
		// A container name: "burnin-" and a random base32 nonce. Unique to a
		// run, so it would link two shares of it.
		{`{"container":"burnin-k3jx7qm4n6p2rtv6wy4z3abc5d"}`, "k3jx7qm4n6p2rtv6wy4z3abc5d", maskSecret},
		// SHA256SUMS of the unsanitised files, and a calibration's inputs
		// digest (main's catalog diff): hashes of identifying content.
		{"0b5f2c8a9d1e3f4a6b7c8d9e0f1a2b3c4d5e6f7a8b9c0d1e2f3a4b5c6d7e8f9a  records/00001-started.json", "0b5f2c8a9d1e", maskSecret},
		{"inputs sha256:561476d8bc74ddfa5295ea9aa8fe0ce31e323af402cd1edf2761613cb4376af1", "561476d8bc74", maskSecret},
	} {
		s := mustNew(t, Options{})
		out, err := s.Text(c.in)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(out, c.gone) || !strings.Contains(out, c.want) {
			t.Errorf("%q -> %q: want %q gone and %q present", c.in, out, c.gone, c.want)
		}
	}
	// Key-triggered rules are untouched by the precision rules.
	s := mustNew(t, Options{})
	out, err := s.JSON([]byte(`{"hostname":"per-device.json","password":"predicted-memory-bw","serial":"1652322017403"}`))
	if err != nil {
		t.Fatal(err)
	}
	for _, leak := range []string{"per-device.json", "predicted-memory-bw", "1652322017403"} {
		if strings.Contains(string(out), leak) {
			t.Errorf("keyed value %q kept:\n%s", leak, out)
		}
	}
}
